package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The late proof that a leg was NOT placed (protocol 12, bot: src/bankroll/late.ts; owner 2026-12-06 after order
// c55ebaf6; taken only from protocol 13, lateProofProto). A live order that ended outcome_unknown because one leg saw no confirmation, every other leg confirmed:
// the agent reads that leg's window history three times over 6 min (each read with its list, logged in, reaching past
// the press, nothing listed that could be the leg) and posts `not_placed_late` with the final legs (that leg placed
// false). The order stays outcome_unknown (the other bet stands alone: the bankroll's one-sided pending), its reason
// becomes "Not placed late · <agent's reason>", that leg's ledger row not_placed (result source bot), its "Outcome
// unknown" alert resolved into a "One leg placed" one. The agent then tries the placed leg's cashout for 15 min on that
// leg's window, asking GET /api/me/bot/orders/{id}/late-cashout?leg=n before it starts and right before the press:
//   - `cashed_out_late`: cashed out (its amount comes as the leg's result, POST /api/me/bot/results): the order becomes
//     cashed_out and checked, its open attention alerts resolved, a "Cashed out" alert raised;
//   - `cashout_open`: none taken (none offered in time, a bookmaker without a cashout, the pause): the reason gets the
//     agent's, a "Bet left open" alert is raised;
//   - `cashout_unknown`: the cashout was pressed and not confirmed (or failed after the press): the bet may be cashed out
//     or still open. The reason gets the agent's, a "Cashout outcome unknown" alert is raised; the order stays
//     outcome_unknown.
// Never for a dry run or a prematch order, never while the user's Dry run is on, never once the owner checked the order
// or set a leg by hand (the "One leg placed" alert says so: hintLateCashout), never once the late proofs disagree (the
// reason's " · Late proofs disagree", bot_late.go: cashout_open refused, a pressed cashed_out_late recorded but the order
// left outcome_unknown and unchecked). The bots' pause is left on.
//
// Nothing placed (protocol 17, lateAloneProto; owner 2026-12-18 after order 0154f503): `not_placed_late` whose legs leave
// no played leg placed: the one leg the order's final event reported placed (pressed, unconfirmed) is proven not placed,
// and every other played leg was already reported not placed by that final event (never pressed). The order ends
// stopped ("Not placed late · …", counted stake 0) and checked, every played leg's ledger row not_placed (bot), its
// "Outcome unknown" alert resolved, a "Stopped" info alert raised, and the auto pause this order alone raised (its
// "Outcome unknown" or "Stuck order" trigger, no other order joined: autoUnpauseOwnLocked) lifted. The bots' own pause
// (Pause on outcome unknown) stays for the owner's Resume: it names no orders, so another order's doubt may hold it.
// The same agent's lone pressed leg found instead is `confirmed_late` (bot_late.go): one leg placed alone, whose
// standalone cashout this file's check allows as after not_placed_late.
//
// One late proof per order (review of f2e7a04): an order whose reason already carries a late proof ("Not placed late ·
// …" or "Confirmed late · …", lateAloneReason; the cashout events only append to it) takes no other one: not_placed_late
// and confirmed_late on it are refused 404 unknown_order, as on an order already ended otherwise; only the same proof
// posted again is a 204 no-op (not_placed_late: the same placed / not placed legs as stored; confirmed_late: any, as
// before). A leg the proof would write not placed whose ledger row already has a ticket id or a result other than open
// (the bot read it settled) is refused 404 as well: the ledger knows better than the proof.

const (
	eventNotPlacedLate = "not_placed_late"
	eventCashedOutLate = "cashed_out_late"
	eventCashoutOpen   = "cashout_open"
	// eventCashoutUnknown: the standalone cashout was pressed and not confirmed.
	eventCashoutUnknown = "cashout_unknown"
	// reasonNotPlacedLate prefixes the reason of an order whose unconfirmed leg was proven not placed.
	reasonNotPlacedLate = "Not placed late"
	// lateProofProto is the lowest agent protocol whose late proof and standalone cashout the gateway takes
	// (not_placed_late, cashed_out_late, cashout_open, cashout_unknown, the late-cashout check). 13, not 12: the first
	// protocol-12 build (bot a6d7d2c) has known holes in its proof (combination rows dropped, a 2-min upper bound, the
	// history's order assumed) and reports the same protocol and version as later 12s, so a gateway taking 12 could arm
	// it. Protocol 13 is the hardened proof (owner review 2026-12-06).
	lateProofProto = 13
	// lateAloneProto is the lowest agent protocol whose late events about a lone pressed leg (every other leg never
	// pressed) the gateway takes: confirmed_late with legs left not placed (one leg placed alone) and not_placed_late
	// with no leg placed (nothing placed). Older agents never watch such an order; from them both stay refused (400).
	lateAloneProto = 17
	// lateReasonMax caps the agent's part of a late reason (characters).
	lateReasonMax = 300
)

var (
	errOldAgent    = errors.New("old_agent")
	errNotOneSided = errors.New("not_one_sided")
	errNotLive     = errors.New("not_live")
)

// capLate is the agent's reason trimmed and capped at lateReasonMax characters.
func capLate(agent string) string {
	agent = strings.TrimSpace(agent)
	if runeLen(agent) > lateReasonMax {
		agent = string([]rune(agent)[:lateReasonMax-1]) + "…"
	}
	return agent
}

// withPart is reason + " · " + part (part capped); reason alone when part is empty.
func withPart(reason, part string) string {
	part = capLate(part)
	if part == "" {
		return reason
	}
	if reason == "" {
		return part
	}
	return reason + " · " + part
}

// lateOrderOf rebuilds a stored order (outcome_unknown) as the hub's botOrder, for its effects (relay, alerts).
func lateOrderOf(userID int64, row accounts.BotOrderRow, state string) *botOrder {
	info, legs := orderInfoOf(row)
	return &botOrder{id: row.ID, userID: userID, codeID: row.CodeID, arbKey: row.ArbKey, state: state, stake: row.Stake, info: info,
		legs: legs, flow: row.FlowJSON, source: rowSource(row.Source), eventID: row.EventID, accepted: true,
		created: time.UnixMilli(row.CreatedAt), sent: time.UnixMilli(row.SentAt)}
}

// manualLegLocked: a leg of the order has a result the owner set (manual, not open). b.dbMu must be held.
func (b *botHub) manualLegLocked(userID int64, orderID string, n int) (bool, error) {
	for i := 0; i < n; i++ {
		cur, ok, err := b.acc.BotLedgerLegOf(userID, orderID, i)
		if err != nil {
			return false, err
		}
		if ok && cur.ResultSource == "manual" && cur.Result != "open" {
			return true, nil
		}
	}
	return false, nil
}

// lateProofAgentLocked: codeID's agent speaks lateProofProto or later. b.mu must be held.
func (b *botHub) lateProofAgentLocked(userID, codeID int64) bool {
	p := b.presenceLocked(userID, codeID)
	return p != nil && p.proto >= lateProofProto
}

// lateAloneAgentLocked: codeID's agent speaks lateAloneProto or later. b.mu must be held.
func (b *botHub) lateAloneAgentLocked(userID, codeID int64) bool {
	p := b.presenceLocked(userID, codeID)
	return p != nil && p.proto >= lateAloneProto
}

// samePlaced: a and b report the same placed / not placed / not reported for every leg.
func samePlaced(a, b []storedLeg) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i].Placed, b[i].Placed
		if (x == nil) != (y == nil) || (x != nil && *x != *y) {
			return false
		}
	}
	return true
}

// notPlacedLateLegsOf sorts a not_placed_late's legs (final, after applyFinalLegs) against the order's stored ones: the
// one-sided proof (protocol 12/13: exactly one played leg proven not placed, every other played leg placed) or, when
// alone (the agent speaks lateAloneProto), nothing placed (exactly one played leg proven not placed, every other played
// leg never pressed). Returns the legs to write not_placed (the proven one first) and whether nothing is left placed;
// errNotOneSided otherwise (fewer than two played legs, two or more legs proven, a mix of placed and never pressed).
func notPlacedLateLegsOf(stored, final []storedLeg, alone bool) ([]int, bool, error) {
	never, proven := lateLegsOf(stored, final)
	played := 0
	for _, l := range final {
		if !l.Released {
			played++
		}
	}
	switch {
	case played < 2 || len(proven) != 1:
		return nil, false, errNotOneSided
	case len(never) == 0: // one leg proven not placed, the others placed (protocol 12/13)
		return proven, false, nil
	case alone && len(never)+1 == played: // nothing placed (protocol 17)
		return append(proven, never...), true, nil
	}
	return nil, false, errNotOneSided
}

// ledgerKnowsLocked: a leg of legs already has a ledger row with a ticket id or a result other than open (the bot
// read it settled, or a late proof wrote it): a late proof never writes such a leg not placed. b.dbMu must be held.
func (b *botHub) ledgerKnowsLocked(userID int64, orderID string, legs []int) (bool, error) {
	for _, i := range legs {
		cur, ok, err := b.acc.BotLedgerLegOf(userID, orderID, i)
		if err != nil {
			return false, err
		}
		if ok && (cur.TicketID != "" || cur.Result != "open") {
			return true, nil
		}
	}
	return false, nil
}

// lateLegsOf sorts the played legs a late event reports not placed (final, after applyFinalLegs) by what the order's
// final event had reported for them (stored): never pressed (reported not placed then: no late proof made it so), or
// proven (reported placed then, or not reported). Rule 5's released leg is neither.
func lateLegsOf(stored, final []storedLeg) (never, proven []int) {
	for i, l := range final {
		if l.Released || (l.Placed != nil && *l.Placed) {
			continue
		}
		if i < len(stored) && stored[i].Placed != nil && !*stored[i].Placed {
			never = append(never, i)
		} else {
			proven = append(proven, i)
		}
	}
	return never, proven
}

// lateAloneLegsLocked checks a confirmed_late's legs (final) against the order's stored ones: the played legs it leaves
// not placed must all have been reported not placed by the order's final event (never pressed); then (protocol 17) the
// agent must speak lateAloneProto, at least one played leg must be placed and no leg may have been set by hand. Returns
// those never-pressed legs (nil: every played leg placed, the protocol-9 confirmation). errNotAllPlaced, errUnknownOrder
// (a leg the owner set). b.mu and b.dbMu must be held.
func (b *botHub) lateAloneLegsLocked(userID, codeID int64, row accounts.BotOrderRow, stored, final []storedLeg) ([]int, error) {
	never, proven := lateLegsOf(stored, final)
	if len(proven) > 0 {
		return nil, errNotAllPlaced
	}
	if len(never) == 0 {
		return nil, nil
	}
	placed := 0
	for _, l := range final {
		if !l.Released && l.Placed != nil && *l.Placed {
			placed++
		}
	}
	if !b.lateAloneAgentLocked(userID, codeID) || placed == 0 {
		return nil, errNotAllPlaced
	}
	if manual, err := b.manualLegLocked(userID, row.ID, len(final)); err != nil {
		return nil, err
	} else if manual {
		return nil, errUnknownOrder // the owner set a leg: never overridden
	}
	if knows, err := b.ledgerKnowsLocked(userID, row.ID, never); err != nil {
		return nil, err
	} else if knows {
		return nil, errUnknownOrder
	}
	return never, nil
}

// oneLegPlacedLocked tells of o (row), left one-sided by a late event (o.reason its new reason; notPlacedLegs the legs
// it wrote not_placed in the ledger): the app gets botEvent outcome_unknown with it and {"type":"bot"}, the auto day the
// change, its "Outcome unknown" (and stuck) alerts are resolved and a "One leg placed" attention alert raised (with
// hintLateCashout on a live order: the agent then tries the placed leg's cashout). b.mu must be held; it is released.
func (b *botHub) oneLegPlacedLocked(o *botOrder, row accounts.BotOrderRow, bookmaker string, notPlacedLegs []int, fx *effects) {
	userID := o.userID
	b.relayLocked(fx, o, botEventMsg{Event: "outcome_unknown", Bookmaker: bookmaker, Reason: o.reason})
	fx.notify(userID)
	b.trackLateLocked(row, o, "outcome_unknown", notPlacedLegs)
	b.release(fx)
	b.resolveOrderAlerts(userID, row.ID) // its "Outcome unknown" (and stuck) alerts: the outcome is known now
	b.mu.Lock()
	fx = &effects{}
	if b.alerts != nil {
		detail := joinDetail("Order "+shortID(row.ID), o.info.Match, b.orderWhereLocked(o), o.reason)
		if o.info.IsLive || o.info.Live {
			detail = joinDetail(detail, hintLateCashout)
		}
		b.raiseLocked(userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: row.CodeID, OrderID: row.ID,
			Title: titleOneLegPlaced, Detail: detail}, nil, fx)
	}
	b.release(fx)
}

// notPlacedLate applies codeID's not_placed_late for in.OrderID (see the top of the file). nil also when applied before
// (a repeated post). errOldAgent: the agent is older than lateProofProto (13); errNotLive: a prematch order; errNotOneSided:
// the legs do not leave exactly one played leg not placed; errUnknownOrder: unknown, another user's or agent's, still
// running, a dry run, not outcome_unknown, checked, already proven late otherwise, a leg set by hand, or a leg to write
// not placed that the ledger already knows (a ticket id, a result).
func (b *botHub) notPlacedLate(userID, codeID int64, in botEventIn) error {
	if b.acc == nil {
		return errUnknownOrder
	}
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	if !b.lateProofAgentLocked(userID, codeID) {
		b.release(fx)
		return errOldAgent
	}
	if b.orders[in.OrderID] != nil {
		b.release(fx)
		return errUnknownOrder
	}
	b.dbMu.Lock()
	o, row, written, err := b.notPlacedLateDBLocked(userID, codeID, in)
	b.dbMu.Unlock()
	if err != nil || o == nil {
		b.release(fx)
		return err
	}
	if o.state == "stopped" { // nothing placed
		b.relayLocked(fx, o, botEventMsg{Event: "stopped", Bookmaker: in.Bookmaker, Reason: o.reason})
		fx.notify(userID)
		b.trackLateLocked(row, o, "stopped", written)            // its loaded ledger results too: the match is no longer blocked
		b.alertOrderEndLocked(o, "stopped", o.reason, false, fx) // the "Stopped" info alert
		b.sendRoutineLocked(userID, row.CodeID)                  // checked: the agent clears the windows' needs-check flag
		b.autoUnpauseOwnLocked(o, []string{unknownPauseReason(o.id), stuckPauseReason(o.id)}, "the order was proven nothing placed", fx)
		b.release(fx)
		b.resolveOrderAlerts(userID, row.ID) // its "Outcome unknown" alert: nothing is left open
		log.Info().Int64("user", userID).Str("order_id", row.ID).Str("reason", o.reason).Msg("bot order: proven nothing placed late")
		return nil
	}
	b.oneLegPlacedLocked(o, row, in.Bookmaker, written, fx)
	log.Info().Int64("user", userID).Str("order_id", row.ID).Str("reason", o.reason).Msg("bot order: a leg proven not placed late")
	return nil
}

// notPlacedLateDBLocked checks the order and writes the proof (see notPlacedLate). A nil order with a nil error:
// applied before. The order returned carries the new reason in its reason field; the legs returned are the ones written
// not_placed. b.mu and b.dbMu must be held.
func (b *botHub) notPlacedLateDBLocked(userID, codeID int64, in botEventIn) (*botOrder, accounts.BotOrderRow, []int, error) {
	row, found, err := b.acc.BotOrderByID(userID, in.OrderID)
	switch {
	case err != nil:
		return nil, row, nil, err
	case !found || row.CodeID != codeID || row.DryRun:
		return nil, row, nil, errUnknownOrder
	}
	o := lateOrderOf(userID, row, "outcome_unknown")
	stored := append([]storedLeg(nil), o.legs...)
	o.applyFinalLegs(in.Event, in.Legs)
	switch {
	case (row.State == "outcome_unknown" || row.State == "stopped") && strings.HasPrefix(row.Reason, reasonNotPlacedLate) && samePlaced(stored, o.legs):
		return nil, row, nil, nil // posted again: the same proof
	case row.State != "outcome_unknown" || row.CheckedAt != 0:
		return nil, row, nil, errUnknownOrder
	case lateAloneReason(row.Reason):
		// Already proven late (one-sided, a lone leg found, its cashout): never a second proof. A lone leg confirmed late
		// is never flipped to not placed, an order proven one-sided never ends "nothing placed" (review of f2e7a04).
		return nil, row, nil, errUnknownOrder
	}
	if !o.info.IsLive && !o.info.Live {
		return nil, row, nil, errNotLive
	}
	written, nothing, err := notPlacedLateLegsOf(stored, o.legs, b.lateAloneAgentLocked(userID, codeID))
	if err != nil {
		return nil, row, nil, err
	}
	if manual, err := b.manualLegLocked(userID, row.ID, len(o.legs)); err != nil {
		return nil, row, nil, err
	} else if manual {
		return nil, row, nil, errUnknownOrder // the owner set a leg: never overridden
	}
	if knows, err := b.ledgerKnowsLocked(userID, row.ID, written); err != nil {
		return nil, row, nil, err
	} else if knows {
		return nil, row, nil, errUnknownOrder // a ticket id or a settled result: the proof never overrides it
	}
	o.reason = withPart(reasonNotPlacedLate, in.Reason)
	now := b.now().UnixMilli()
	if nothing {
		var legs []accounts.BotLedgerLeg
		for _, i := range written {
			l := ledgerLeg(row.ID, userID, row.CodeID, row.Source, o.info, i, stored[i], orderPlacedAt(row))
			l.UpdatedAt = now
			legs = append(legs, l)
		}
		o.state = "stopped"
		ok, err := b.acc.EndBotOrderNothingPlacedLate(userID, row.ID, o.reason, o.legsJSON(), now, legs)
		switch {
		case err != nil:
			return nil, row, nil, err
		case !ok:
			return nil, row, nil, errUnknownOrder
		}
		return o, row, written, nil
	}
	notLeg := written[0]
	leg := ledgerLeg(row.ID, userID, row.CodeID, row.Source, o.info, notLeg, stored[notLeg], orderPlacedAt(row))
	leg.UpdatedAt = now
	ok, err := b.acc.MarkBotOrderNotPlacedLate(userID, row.ID, o.reason, o.legsJSON(), now, leg)
	switch {
	case err != nil:
		return nil, row, nil, err
	case !ok:
		return nil, row, nil, errUnknownOrder
	}
	return o, row, written, nil
}

// trackLateLocked copies a late change of row (o, now in state) into its user's auto day, with notPlacedLegs (the legs
// the late event wrote not_placed in the ledger) as their ledger results: a day loaded after the order ended holds
// their old ones (open), which would keep the match blocked (mayHavePlaced). b.mu must be held.
func (b *botHub) trackLateLocked(row accounts.BotOrderRow, o *botOrder, state string, notPlacedLegs []int) {
	d := b.auto.days[o.userID]
	if d == nil {
		return
	}
	r := row
	r.State, r.Reason, r.LegsJSON, r.Stake = state, o.reason, o.legsJSON(), o.countedStake(state)
	rec := recOfRow(r)
	d.replaceRec(row.CreatedAt, rec) // not_placed_late's leg is stored placed:false as well
	if len(notPlacedLegs) > 0 {
		ledger := make(map[int]string, len(rec.ledger)+len(notPlacedLegs))
		for i, res := range rec.ledger {
			ledger[i] = res
		}
		for _, i := range notPlacedLegs {
			ledger[i] = notPlaced
		}
		rec.ledger = ledger
	}
}

// rowIsLive: row is a live order (the standalone cashout and not_placed_late are for live orders only).
func rowIsLive(row accounts.BotOrderRow) bool {
	info, _ := orderInfoOf(row)
	return info.IsLive || info.Live
}

// lateAloneReason: an order's reason after a late event left one bet alone: "Not placed late · …" (the other leg proven
// not placed, protocol 12) or "Confirmed late · …" on an order still outcome_unknown (a lone pressed leg found while
// every other leg was never pressed, protocol 17; a full confirmation makes it placed).
func lateAloneReason(reason string) bool {
	return strings.HasPrefix(reason, reasonNotPlacedLate) || strings.HasPrefix(reason, reasonConfirmedLate)
}

// lateCashoutRowLocked reads userID's order for the standalone cashout of codeID's agent: its row and why it may not be
// cashed out ("" = it may). errUnknownOrder: no such order of that agent, or a dry run. b.dbMu must be held.
func (b *botHub) lateCashoutRowLocked(userID, codeID int64, orderID string) (accounts.BotOrderRow, string, error) {
	row, found, err := b.acc.BotOrderByID(userID, orderID)
	switch {
	case err != nil:
		return row, "", err
	case !found || row.CodeID != codeID || row.DryRun:
		return row, "", errUnknownOrder
	case row.State != "outcome_unknown" || !lateAloneReason(row.Reason):
		return row, "the order is " + strings.ReplaceAll(row.State, "_", " ") + ", not a leg proven not placed", nil
	case row.CheckedAt != 0:
		return row, "the order was checked", nil
	}
	return row, "", nil
}

// lateCashoutEnd applies codeID's cashed_out_late or cashout_open for in.OrderID (see the top of the file). nil also
// when applied before. errOldAgent, errUnknownOrder (as notPlacedLate; also an order not proven one-sided, or checked).
func (b *botHub) lateCashoutEnd(userID, codeID int64, in botEventIn) error {
	if b.acc == nil {
		return errUnknownOrder
	}
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	if !b.lateProofAgentLocked(userID, codeID) {
		b.release(fx)
		return errOldAgent
	}
	b.dbMu.Lock()
	row, why, err := b.lateCashoutRowLocked(userID, codeID, in.OrderID)
	var o *botOrder
	if err == nil {
		o, err = b.lateCashoutWriteLocked(userID, row, why, in)
	}
	b.dbMu.Unlock()
	if err != nil || o == nil {
		b.release(fx)
		return err
	}
	b.trackLateLocked(row, o, o.state, nil)
	b.relayLocked(fx, o, botEventMsg{Event: o.state, Bookmaker: in.Bookmaker, Reason: o.reason})
	fx.notify(userID)
	checked := in.Event == eventCashedOutLate && o.state == "cashed_out" // not after late proofs that disagree
	if in.Event == eventCashedOutLate {
		b.alertOrderEndLocked(o, "cashed_out", o.reason, false, fx) // the "Cashed out" info alert
		if checked {
			b.sendRoutineLocked(userID, row.CodeID) // checked: the agent clears the windows' needs-check flag
		}
	} else if b.alerts != nil {
		title := titleBetLeftOpen
		if in.Event == eventCashoutUnknown {
			title = titleCashoutUnknown
		}
		b.raiseLocked(userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: row.CodeID, OrderID: row.ID,
			Title: title, Detail: joinDetail("Order "+shortID(row.ID), o.info.Match, b.orderWhereLocked(o), capLate(in.Reason))}, nil, fx)
	}
	b.release(fx)
	if checked {
		b.resolveOrderAlerts(userID, row.ID) // its "One leg placed" alert: nothing is left open
	}
	log.Info().Int64("user", userID).Str("order_id", row.ID).Str("event", in.Event).Str("reason", o.reason).Msg("bot order: late cashout")
	return nil
}

// lateCashoutWriteLocked writes the standalone cashout's end on row (why: lateCashoutRowLocked's). A nil order with a
// nil error: applied before. errUnknownOrder: why is not "", a prematch order (never cashed out by the agent: the
// late-cashout check refuses it), or cashout_open after late proofs that disagree (a cashed_out_late then keeps the order
// outcome_unknown, unchecked). b.mu and b.dbMu must be held.
func (b *botHub) lateCashoutWriteLocked(userID int64, row accounts.BotOrderRow, why string, in botEventIn) (*botOrder, error) {
	part := capLate(in.Reason)
	disagreed := lateProofsDisagreed(row.Reason)
	switch {
	case why != "" && in.Event == eventCashedOutLate && row.State == "cashed_out" && lateAloneReason(row.Reason):
		return nil, nil // posted again
	case why != "":
		return nil, errUnknownOrder
	case (in.Event == eventCashoutOpen || in.Event == eventCashoutUnknown || (disagreed && in.Event == eventCashedOutLate)) &&
		part != "" && strings.HasSuffix(row.Reason, " · "+part):
		return nil, nil // posted again
	case !rowIsLive(row):
		return nil, errUnknownOrder // a lone leg confirmed late on a prematch order: the owner decides (as lateCashoutCheck)
	case disagreed && in.Event == eventCashoutOpen:
		// The late proofs disagree (bot_late.go): nothing was pressed, the owner checks; no "Bet left open".
		return nil, errUnknownOrder
	}
	state := "outcome_unknown"
	if in.Event == eventCashedOutLate && !disagreed { // disagreed: recorded, the order stays the owner's to check
		state = "cashed_out"
	}
	o := lateOrderOf(userID, row, state)
	o.reason = withPart(row.Reason, part)
	ok, err := b.acc.EndBotOrderLate(userID, row.ID, state, o.reason, o.countedStake(state), state == "cashed_out", b.now().UnixMilli())
	switch {
	case err != nil:
		return nil, err
	case !ok:
		return nil, errUnknownOrder
	}
	return o, nil
}

// handleLateProofEvent is POST /api/me/bot/events with event not_placed_late, cashed_out_late, cashout_open or
// cashout_unknown (protocol 13): 204 when applied (or applied before); 400 bad_event for a malformed body, legs that do
// not leave exactly one leg not placed, a prematch order, or an agent older than protocol 13 (lateProofProto); 404 unknown_order; 500 when the write failed (the
// agent posts it again). The agent drops the event on 400 and 404.
func (b *botHub) handleLateProofEvent(w http.ResponseWriter, r *http.Request, in botEventIn) {
	if strings.TrimSpace(in.OrderID) == "" || runeLen(in.Bookmaker) > 40 ||
		(in.Event == eventNotPlacedLate && (len(in.Legs) == 0 || !validFinalLegs(in.Legs))) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
		return
	}
	p := principalOf(r)
	var err error
	if in.Event == eventNotPlacedLate {
		err = b.notPlacedLate(p.UserID, p.CodeID, in)
	} else {
		err = b.lateCashoutEnd(p.UserID, p.CodeID, in)
	}
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errOldAgent), errors.Is(err, errNotOneSided), errors.Is(err, errNotLive):
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
	case errors.Is(err, errUnknownOrder):
		accounts.WriteError(w, http.StatusNotFound, "unknown_order")
	default:
		log.Error().Err(err).Str("event", in.Event).Msg("bot late proof event failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
	}
}

// lateCashoutView is the GET /api/me/bot/orders/{id}/late-cashout answer.
type lateCashoutView struct {
	OK  bool   `json:"ok"`
	Why string `json:"why,omitempty"`
}

// lateCashoutCheck says whether codeID's agent may cash out leg n of userID's order now: the agent speaks protocol 13
// (lateProofProto) or later, the order live and left with one bet alone (proven one-sided by not_placed_late, or a lone
// leg found by confirmed_late: still outcome_unknown, "Confirmed late · …", protocol 17), not checked, leg n's ledger
// row open and never set by hand, every other leg's not_placed by the agent. errUnknownOrder: no such order of that
// agent, or a dry run.
func (b *botHub) lateCashoutCheck(userID, codeID int64, orderID string, n int) (lateCashoutView, error) {
	// The user's Dry run (the app's switch, as for every order): nothing is cashed out while it is on. b.mu before b.dbMu.
	if err := b.loadSettings(userID); err != nil {
		return lateCashoutView{}, err
	}
	b.mu.Lock()
	dry := b.settingsLocked(userID).DryRun
	newEnough := b.lateProofAgentLocked(userID, codeID)
	b.mu.Unlock()
	b.dbMu.Lock()
	defer b.dbMu.Unlock()
	row, why, err := b.lateCashoutRowLocked(userID, codeID, orderID)
	if err != nil || why != "" {
		return lateCashoutView{Why: why}, err
	}
	if lateProofsDisagreed(row.Reason) {
		// Both bets may be on (bot_late.go, markLateProofsDisagree): the owner checks the bet history.
		return lateCashoutView{Why: whyLateProofsDisagree}, nil
	}
	if !newEnough {
		// An older agent (the first protocol-12 build's proof has holes) never cashes out on its own.
		return lateCashoutView{Why: "the agent is older than protocol " + strconv.Itoa(lateProofProto)}, nil
	}
	if dry {
		return lateCashoutView{Why: "the bots are in dry run"}, nil
	}
	_, legs := orderInfoOf(row)
	if n >= len(legs) {
		return lateCashoutView{Why: "no such leg"}, nil
	}
	if !rowIsLive(row) {
		return lateCashoutView{Why: "a prematch order"}, nil // a lone leg confirmed late on a prematch order: the owner decides
	}
	ledger := make([]*accounts.BotLedgerLeg, len(legs))
	for i := range legs {
		l, ok, err := b.acc.BotLedgerLegOf(userID, row.ID, i)
		if err != nil {
			return lateCashoutView{}, err
		}
		if ok {
			if l.ResultSource == "manual" && l.Result != "open" {
				return lateCashoutView{Why: "a leg was set by hand"}, nil
			}
			ledger[i] = &l
		}
	}
	switch {
	case ledger[n] == nil:
		return lateCashoutView{Why: "the leg has no ledger row"}, nil
	case ledger[n].Result != "open":
		return lateCashoutView{Why: "the leg is " + strings.ReplaceAll(ledger[n].Result, "_", " ")}, nil
	}
	for i, l := range ledger {
		if i != n && l != nil && !(l.Result == notPlaced && l.ResultSource == "bot") {
			return lateCashoutView{Why: "the other leg is not proven not placed"}, nil
		}
	}
	return lateCashoutView{OK: true}, nil
}

// handleLateCashout is GET /api/me/bot/orders/{id}/late-cashout?leg=n (bot code, protocol 13): asked by the agent before
// the standalone cashout starts and right before its press. 200 {"ok": true} or {"ok": false, "why": "…"} (also "the
// agent is older than protocol 13" for an older or offline agent, after the order checks); 404
// unknown_order (not this agent's order, a dry run, a bad leg).
func (b *botHub) handleLateCashout(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r)
	orderID := r.PathValue("id")
	n, err := strconv.Atoi(r.URL.Query().Get("leg"))
	if err != nil || n < 0 || n > 1 || runeLen(orderID) > 64 || b.acc == nil {
		accounts.WriteError(w, http.StatusNotFound, "unknown_order")
		return
	}
	v, err := b.lateCashoutCheck(p.UserID, p.CodeID, orderID, n)
	switch {
	case errors.Is(err, errUnknownOrder):
		accounts.WriteError(w, http.StatusNotFound, "unknown_order")
		return
	case err != nil:
		log.Error().Err(err).Msg("bot late cashout check failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

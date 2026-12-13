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
// or set a leg by hand (the "One leg placed" alert says so: hintLateCashout). The bots' pause is left on.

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

// notPlacedLate applies codeID's not_placed_late for in.OrderID (see the top of the file). nil also when applied before
// (a repeated post). errOldAgent: the agent is older than lateProofProto (13); errNotLive: a prematch order; errNotOneSided:
// the legs do not leave exactly one played leg not placed; errUnknownOrder: unknown, another user's or agent's, still
// running, a dry run, not outcome_unknown, checked, or a leg set by hand.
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
	o, row, err := b.notPlacedLateDBLocked(userID, codeID, in)
	b.dbMu.Unlock()
	if err != nil || o == nil {
		b.release(fx)
		return err
	}
	b.relayLocked(fx, o, botEventMsg{Event: "outcome_unknown", Bookmaker: in.Bookmaker, Reason: o.reason})
	fx.notify(userID)
	b.trackLateLocked(row, o, "outcome_unknown")
	b.release(fx)
	b.resolveOrderAlerts(userID, row.ID) // its "Outcome unknown" (and stuck) alerts: the outcome is known now
	b.mu.Lock()
	fx = &effects{}
	if b.alerts != nil {
		b.raiseLocked(userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: row.CodeID, OrderID: row.ID,
			Title: titleOneLegPlaced, Detail: joinDetail("Order "+shortID(row.ID), o.info.Match, b.orderWhereLocked(o), o.reason, hintLateCashout)}, nil, fx)
	}
	b.release(fx)
	log.Info().Int64("user", userID).Str("order_id", row.ID).Str("reason", o.reason).Msg("bot order: a leg proven not placed late")
	return nil
}

// notPlacedLateDBLocked checks the order and writes the proof (see notPlacedLate). A nil order with a nil error:
// applied before. The order returned carries the new reason in its reason field. b.mu and b.dbMu must be held.
func (b *botHub) notPlacedLateDBLocked(userID, codeID int64, in botEventIn) (*botOrder, accounts.BotOrderRow, error) {
	row, found, err := b.acc.BotOrderByID(userID, in.OrderID)
	switch {
	case err != nil:
		return nil, row, err
	case !found || row.CodeID != codeID || row.DryRun:
		return nil, row, errUnknownOrder
	case row.State == "outcome_unknown" && strings.HasPrefix(row.Reason, reasonNotPlacedLate):
		return nil, row, nil // posted again
	case row.State != "outcome_unknown" || row.CheckedAt != 0:
		return nil, row, errUnknownOrder
	}
	o := lateOrderOf(userID, row, "outcome_unknown")
	if !o.info.IsLive && !o.info.Live {
		return nil, row, errNotLive
	}
	stored := append([]storedLeg(nil), o.legs...)
	o.applyFinalLegs(in.Event, in.Legs)
	notLeg, played := -1, 0
	for i, l := range o.legs {
		if l.Released {
			continue
		}
		played++
		if l.Placed == nil || !*l.Placed {
			if notLeg >= 0 {
				return nil, row, errNotOneSided
			}
			notLeg = i
		}
	}
	if notLeg < 0 || played < 2 {
		return nil, row, errNotOneSided
	}
	if manual, err := b.manualLegLocked(userID, row.ID, len(o.legs)); err != nil {
		return nil, row, err
	} else if manual {
		return nil, row, errUnknownOrder // the owner set a leg: never overridden
	}
	o.reason = withPart(reasonNotPlacedLate, in.Reason)
	now := b.now().UnixMilli()
	leg := ledgerLeg(row.ID, userID, row.CodeID, row.Source, o.info, notLeg, stored[notLeg], orderPlacedAt(row))
	leg.UpdatedAt = now
	ok, err := b.acc.MarkBotOrderNotPlacedLate(userID, row.ID, o.reason, o.legsJSON(), now, leg)
	switch {
	case err != nil:
		return nil, row, err
	case !ok:
		return nil, row, errUnknownOrder
	}
	return o, row, nil
}

// trackLateLocked copies a late change of row (o, now in state) into its user's auto day. b.mu must be held.
func (b *botHub) trackLateLocked(row accounts.BotOrderRow, o *botOrder, state string) {
	d := b.auto.days[o.userID]
	if d == nil {
		return
	}
	r := row
	r.State, r.Reason, r.LegsJSON, r.Stake = state, o.reason, o.legsJSON(), o.countedStake(state)
	d.replaceRec(row.CreatedAt, recOfRow(r)) // not_placed_late's leg is stored placed:false as well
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
	case row.State != "outcome_unknown" || !strings.HasPrefix(row.Reason, reasonNotPlacedLate):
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
	b.trackLateLocked(row, o, o.state)
	b.relayLocked(fx, o, botEventMsg{Event: o.state, Bookmaker: in.Bookmaker, Reason: o.reason})
	fx.notify(userID)
	if in.Event == eventCashedOutLate {
		b.alertOrderEndLocked(o, "cashed_out", o.reason, false, fx) // the "Cashed out" info alert
		b.sendRoutineLocked(userID, row.CodeID)                     // checked: the agent clears the windows' needs-check flag
	} else if b.alerts != nil {
		title := titleBetLeftOpen
		if in.Event == eventCashoutUnknown {
			title = titleCashoutUnknown
		}
		b.raiseLocked(userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: row.CodeID, OrderID: row.ID,
			Title: title, Detail: joinDetail("Order "+shortID(row.ID), o.info.Match, b.orderWhereLocked(o), capLate(in.Reason))}, nil, fx)
	}
	b.release(fx)
	if in.Event == eventCashedOutLate {
		b.resolveOrderAlerts(userID, row.ID) // its "One leg placed" alert: nothing is left open
	}
	log.Info().Int64("user", userID).Str("order_id", row.ID).Str("event", in.Event).Str("reason", o.reason).Msg("bot order: late cashout")
	return nil
}

// lateCashoutWriteLocked writes the standalone cashout's end on row (why: lateCashoutRowLocked's). A nil order with a
// nil error: applied before. b.mu and b.dbMu must be held.
func (b *botHub) lateCashoutWriteLocked(userID int64, row accounts.BotOrderRow, why string, in botEventIn) (*botOrder, error) {
	part := capLate(in.Reason)
	switch {
	case why != "" && in.Event == eventCashedOutLate && row.State == "cashed_out" && strings.HasPrefix(row.Reason, reasonNotPlacedLate):
		return nil, nil // posted again
	case why != "":
		return nil, errUnknownOrder
	case (in.Event == eventCashoutOpen || in.Event == eventCashoutUnknown) && part != "" && strings.HasSuffix(row.Reason, " · "+part):
		return nil, nil // posted again
	}
	state := "outcome_unknown"
	if in.Event == eventCashedOutLate {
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
// (lateProofProto) or later, the order proven one-sided (not_placed_late applied), not checked, leg n's ledger row open
// and never set by hand, every other leg's not_placed by the agent. errUnknownOrder: no such order of that agent, or a
// dry run.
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

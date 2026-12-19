package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The late confirmation (protocol 9, bot 0.13.0): an order that ended outcome_unknown because a leg pressed Place and
// saw no confirmation in time. The agent then reads the window's bet history (read-only, as its results checks do) and,
// when the leg's ticket is there and every other leg was placed, posts `confirmed_late` with the final legs (the
// ticket's odds, a ticket id when it showed one). The order becomes placed (checked: its needs-check windows clear),
// its ledger legs placed (the booking applies once both are), its "Outcome unknown" alert resolved, and the app told
// (botEvent "placed" with the reason, then {"type":"bot"}). The bots' pause is left on: the owner resumes.
//
// A lone pressed leg (protocol 17, lateAloneProto; owner 2026-12-18 after order 0154f503): the leg's ticket found while
// every other leg the agent played was never pressed (reported not placed in the order's final event, and again in the
// late event's legs). The found bet stands alone: the order stays outcome_unknown, its reason "Confirmed late · …", the
// found leg's ledger row open (the ticket's odds and id), every never-pressed leg's not_placed (result source bot), its
// "Outcome unknown" alert resolved into a "One leg placed" one; the agent then runs the found leg's standalone cashout
// as after not_placed_late (bot_late_proof.go: lateCashoutRowLocked takes both reasons). Not checked, the pauses left on.

// eventConfirmedLate is the agent's late confirmation event (not in botEvents: the order has left memory).
const eventConfirmedLate = "confirmed_late"

// reasonConfirmedLate prefixes the reason of an order confirmed late ("Confirmed late · <the agent's reason>").
const reasonConfirmedLate = "Confirmed late"

var (
	errNotAllPlaced = errors.New("not_all_placed")
	errTicketTaken  = errors.New("ticket_taken")
	// errLateProofsDisagree: a confirmed_late reports placed a leg an earlier not_placed_late proved not placed. Refused
	// as errUnknownOrder (404); confirmLate raises titleLateProofsDisagree first.
	errLateProofsDisagree = errors.New("late_proofs_disagree")
)

// Late proofs that disagree (follow-up to dcbe65b): a confirmed_late on an order whose reason starts "Not placed late"
// (one-sided, or nothing placed) that reports placed a leg the earlier proof wrote not placed is still refused 404
// unknown_order (the proof and its not_placed ledger rows stand), but no longer silently: a warn line, and an attention
// alert titleLateProofsDisagree about the order naming the leg's bookmaker, at most one open per order (a repeat while it
// is open in the app updates its detail and time, no second Telegram message; one dismissed, or never stored with "In the
// app" off, is raised anew), on the attention kind's switches.
//
// The late cashout blocked (owner 2026-12-19): after such a disagreement both bets may really be on (a normal arb), and
// cashing out the leg that looked alone would lose money. While the order still waits for its check (outcome_unknown,
// not checked) its reason gets the marker " · Late proofs disagree" (markLateProofsDisagree, written once, under mu +
// dbMu before any message, relayed as outcome_unknown with the new reason): stored with the order, so it outlives a
// restart, and shown in the app (an alert can be dismissed, pruned, or never stored with "In the app" off: not a block).
// lateProofsDisagreed reads it: the late-cashout check answers {"ok":false,"why":whyLateProofsDisagree}, cashout_open
// is refused 404 (nothing was pressed, so nothing about money is lost; "Bet left open" would push a cashout of a bet
// that may be half of an arb). A cashout the agent pressed before the disagreement reached it (it asks right before
// the press) is the truth about money and is still taken: cashout_unknown as before; cashed_out_late with its reason
// part and the "Cashed out" alert (the amount reaches the ledger over POST /api/me/bot/results either way), but the
// order stays outcome_unknown and unchecked, its alerts open: the owner checks the other leg in the bet history, sets
// it by hand (the bankroll leg PUT) and marks the order Checked. A stopped (nothing placed) or checked order gets no
// marker: no cashout is allowed on it anyway.
const (
	titleLateProofsDisagree  = "Late proofs disagree"
	detailLateProofsDisagree = "Not placed late earlier, confirmed late now"
	hintCheckBetHistory      = "check the bet history"
	// markLateProofsDisagree is the reason part that blocks the order's late cashout (lateProofsDisagreed).
	markLateProofsDisagree = titleLateProofsDisagree
	// detailLateCashoutBlocked: the alert's part while the marker blocks the late cashout.
	detailLateCashoutBlocked = "late cashout blocked"
	// whyLateProofsDisagree is the late-cashout check's refusal on a marked order.
	whyLateProofsDisagree = "the late proofs disagree"
)

// The Czech texts of the alert (telegram_cs.go keeps the map literals; these are this file's own). The marker is also
// a detail part: an order's reason goes into its alerts' details.
func init() {
	alertTitlesCS[titleLateProofsDisagree] = "Dodatečná ověření si odporují"
	detailPartsCS[markLateProofsDisagree] = "dodatečná ověření si odporují"
	detailPartsCS[detailLateProofsDisagree] = "dříve dodatečně ověřeno jako nevsazené, nyní dodatečně potvrzeno"
	detailPartsCS[detailLateCashoutBlocked] = "dodatečný cashout zablokován"
	detailPartsCS[hintCheckBetHistory] = "zkontroluj historii sázek"
}

// lateProofsDisagreed: reason carries the marker of late proofs that disagree (a part of its own: " · " before it,
// the end or " · " after it). An agent's reason part that happens to read the same only blocks, never allows.
func lateProofsDisagreed(reason string) bool {
	for _, p := range strings.Split(reason, " · ") {
		if p == markLateProofsDisagree {
			return true
		}
	}
	return false
}

// lateReason is the stored reason of an order confirmed late: "Confirmed late · <agent's reason>" (the agent's capped at
// 300 characters).
func lateReason(agent string) string {
	agent = strings.TrimSpace(agent)
	if runeLen(agent) > 300 {
		agent = string([]rune(agent)[:299]) + "…"
	}
	if agent == "" {
		return reasonConfirmedLate
	}
	return reasonConfirmedLate + " · " + agent
}

// confirmLate applies codeID's confirmed_late for in.OrderID: userID's live order sent to codeID that ended
// outcome_unknown. Its stored legs take the reported ones (applyFinalLegs); every leg the agent played must then be
// placed (errNotAllPlaced otherwise), and a reported ticket id another ledger leg of the user holds refuses it
// (errTicketTaken). The owner's own decision wins: an order already marked Checked, or with a ledger leg the owner set
// (manual, not open), is errUnknownOrder. Then, in one transaction under dbMu (ConfirmBotOrderLate), the row becomes
// placed and checked and each placed leg gets its ledger row (an open one takes the reported stake, odds and ticket
// id); only once that is written: the order's attention alerts are resolved, a "Placed" alert raised, the app gets
// botEvent "placed" and {"type":"bot"}, the agent {"type":"routine"} (it re-reads its checked orders). An order already
// confirmed late is nil (a repeated post). errUnknownOrder: unknown, another user's or agent's, still running, a dry
// run, or not outcome_unknown. The pause is never lifted.
func (b *botHub) confirmLate(userID, codeID int64, in botEventIn) error {
	if b.acc == nil {
		return errUnknownOrder
	}
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	if b.orders[in.OrderID] != nil { // still running here: its final event decides
		b.release(fx)
		return errUnknownOrder
	}
	b.dbMu.Lock() // every queued write of an earlier change is done: the reads are current, the write is in order
	o, row, reason, never, err := b.confirmLateDBLocked(userID, codeID, in)
	var open *accounts.BotAlertRow
	var marked *botOrder
	var markErr error
	if errors.Is(err, errLateProofsDisagree) {
		marked, markErr = b.markLateProofsDisagreeLocked(userID, &row)
		var oerr error
		if open, oerr = b.openOrderAlertLocked(userID, row.ID, titleLateProofsDisagree); oerr != nil {
			log.Error().Err(oerr).Str("order_id", row.ID).Msg("bot alerts: reading the open late proofs alert failed")
		}
	}
	b.dbMu.Unlock()
	if errors.Is(err, errLateProofsDisagree) {
		if marked != nil { // the late cashout is blocked from now on: the app shows the new reason
			b.relayLocked(fx, marked, botEventMsg{Event: marked.state, Bookmaker: in.Bookmaker, Reason: marked.reason})
			fx.notify(userID)
		}
		b.lateProofsDisagreeLocked(userID, codeID, row, in, open, fx)
		b.release(fx)
		if markErr != nil {
			return markErr // 500: the agent posts it again, the marker is written then
		}
		return errUnknownOrder
	}
	if err != nil || o == nil {
		b.release(fx)
		return err
	}
	if o.state == "outcome_unknown" { // a lone pressed leg: the found bet stands alone
		b.oneLegPlacedLocked(o, row, in.Bookmaker, never, fx)
		log.Info().Int64("user", userID).Str("order_id", row.ID).Str("reason", reason).Msg("bot order confirmed late: one leg placed alone")
		return nil
	}
	b.relayLocked(fx, o, botEventMsg{Event: "placed", Bookmaker: in.Bookmaker, Reason: reason})
	fx.notify(userID)
	b.alertOrderEndLocked(o, "placed", reason, false, fx) // the "Placed" info alert
	b.sendRoutineLocked(userID, row.CodeID)               // checked: the agent clears the windows' needs-check flag
	if d := b.auto.days[userID]; d != nil {
		r := row
		r.State, r.Reason, r.LegsJSON, r.Stake = "placed", reason, o.legsJSON(), o.countedStake("placed")
		d.replaceRec(row.CreatedAt, recOfRow(r))
	}
	b.release(fx)
	b.resolveOrderAlerts(userID, row.ID)
	log.Info().Int64("user", userID).Str("order_id", row.ID).Str("reason", reason).Msg("bot order confirmed late: placed")
	return nil
}

// confirmLateDBLocked reads and checks the order and writes the late confirmation (see confirmLate). A nil order with
// a nil error: confirmed late before (nothing to do). Also returns the never-pressed legs written not_placed (a lone
// leg). b.mu and b.dbMu must be held.
func (b *botHub) confirmLateDBLocked(userID, codeID int64, in botEventIn) (*botOrder, accounts.BotOrderRow, string, []int, error) {
	row, found, err := b.acc.BotOrderByID(userID, in.OrderID)
	switch {
	case err != nil:
		return nil, row, "", nil, err
	case !found || row.CodeID != codeID || row.DryRun:
		return nil, row, "", nil, errUnknownOrder
	case (row.State == "placed" || row.State == "outcome_unknown") && strings.HasPrefix(row.Reason, reasonConfirmedLate):
		if stored, final := lateLegsAgainst(userID, row, in); !samePlaced(stored, final) {
			log.Warn().Int64("user", userID).Int64("agent", codeID).Str("order_id", row.ID).Interface("legs", in.Legs).
				Str("stored", row.LegsJSON).Msg("bot order confirmed late again with other placed legs: ignored")
		}
		return nil, row, "", nil, nil // posted again (the agent's queue after a lost answer)
	case strings.HasPrefix(row.Reason, reasonNotPlacedLate) && len(disagreeingLegs(userID, row, in)) > 0:
		// A leg proven not placed now reported found: refused like the case below, but raised (confirmLate).
		return nil, row, "", nil, errLateProofsDisagree
	case row.State != "outcome_unknown" || row.CheckedAt != 0: // the owner checked it: their decision stands
		return nil, row, "", nil, errUnknownOrder
	case lateAloneReason(row.Reason):
		// A leg already proven not placed (protocol 12/13, "Not placed late · …"): never rewritten into a lone or a full
		// confirmation (a full one would make the order placed over the proven leg's not_placed ledger row).
		return nil, row, "", nil, errUnknownOrder
	}
	info, legs := orderInfoOf(row)
	o := &botOrder{id: row.ID, userID: userID, codeID: row.CodeID, arbKey: row.ArbKey, state: "placed", stake: row.Stake, info: info,
		legs: legs, flow: row.FlowJSON, source: rowSource(row.Source), eventID: row.EventID, accepted: true,
		created: time.UnixMilli(row.CreatedAt), sent: time.UnixMilli(row.SentAt)}
	stored := append([]storedLeg(nil), o.legs...)
	o.applyFinalLegs(in.Event, in.Legs)
	never, err := b.lateAloneLegsLocked(userID, codeID, row, stored, o.legs)
	if err != nil {
		return nil, row, "", nil, err
	}
	for i, l := range o.legs {
		if l.Released || slices.Contains(never, i) {
			continue
		}
		if l.Placed == nil || !*l.Placed {
			return nil, row, "", nil, errNotAllPlaced
		}
		if cur, ok, err := b.acc.BotLedgerLegOf(userID, row.ID, i); err != nil {
			return nil, row, "", nil, err
		} else if ok && cur.ResultSource == "manual" && cur.Result != "open" {
			return nil, row, "", nil, errUnknownOrder // the owner set this leg (e.g. not placed): never overridden
		}
		if l.TicketID != "" {
			if taken, err := b.acc.BotLedgerTicketElsewhere(userID, l.TicketID, row.ID, i); err != nil {
				return nil, row, "", nil, err
			} else if taken {
				return nil, row, "", nil, errTicketTaken
			}
		}
	}
	reason := lateReason(in.Reason)
	ledger := placedLedgerLegs(row.ID, userID, row.CodeID, row.Source, info, o.legs, orderPlacedAt(row)) // placed at the order's end
	if len(never) > 0 {
		o.state, o.reason = "outcome_unknown", reason
		var notPlacedLegs []accounts.BotLedgerLeg
		for _, i := range never {
			notPlacedLegs = append(notPlacedLegs, ledgerLeg(row.ID, userID, row.CodeID, row.Source, info, i, o.legs[i], orderPlacedAt(row)))
		}
		ok, err := b.acc.ConfirmBotOrderLateAlone(userID, row.ID, reason, o.legsJSON(), b.now().UnixMilli(), ledger, notPlacedLegs)
		switch {
		case err != nil:
			return nil, row, "", nil, err
		case !ok:
			return nil, row, "", nil, errUnknownOrder
		}
		return o, row, reason, never, nil
	}
	ok, err := b.acc.ConfirmBotOrderLate(userID, row.ID, reason, o.legsJSON(), o.countedStake("placed"), b.now().UnixMilli(), ledger)
	switch {
	case err != nil:
		return nil, row, "", nil, err
	case !ok:
		return nil, row, "", nil, errUnknownOrder
	}
	return o, row, reason, nil, nil
}

// handleConfirmedLate is POST /api/me/bot/events with event confirmed_late (protocol 9): 204 when applied (or applied
// before); 400 bad_event without legs, with bad legs, when a played leg would still not be placed, or a ticket id
// another leg holds; 404 unknown_order (see confirmLate); 500 when the write failed (the agent posts it again). The
// agent drops the event on 400 and 404.
func (b *botHub) handleConfirmedLate(w http.ResponseWriter, r *http.Request, in botEventIn) {
	if strings.TrimSpace(in.OrderID) == "" || len(in.Legs) == 0 || !validFinalLegs(in.Legs) || runeLen(in.Bookmaker) > 40 {
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
		return
	}
	p := principalOf(r)
	switch err := b.confirmLate(p.UserID, p.CodeID, in); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errNotAllPlaced), errors.Is(err, errTicketTaken):
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
	case errors.Is(err, errUnknownOrder):
		accounts.WriteError(w, http.StatusNotFound, "unknown_order")
	default:
		log.Error().Err(err).Msg("bot late confirmation failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
	}
}

// lateLegsAgainst returns row's stored legs and the same legs with in's final legs applied (applyFinalLegs).
func lateLegsAgainst(userID int64, row accounts.BotOrderRow, in botEventIn) (stored, final []storedLeg) {
	o := lateOrderOf(userID, row, row.State)
	stored = append([]storedLeg(nil), o.legs...)
	o.applyFinalLegs(in.Event, in.Legs)
	return stored, o.legs
}

// disagreeingLegs: the legs of row stored not placed (a late proof wrote them so) that in reports placed.
func disagreeingLegs(userID int64, row accounts.BotOrderRow, in botEventIn) []int {
	stored, final := lateLegsAgainst(userID, row, in)
	var out []int
	for i := range stored {
		if i < len(final) && !stored[i].Released && stored[i].Placed != nil && !*stored[i].Placed && final[i].Placed != nil && *final[i].Placed {
			out = append(out, i)
		}
	}
	return out
}

// markLateProofsDisagreeLocked writes the marker that blocks the late cashout into row's reason (see
// markLateProofsDisagree) while the order waits for its check (outcome_unknown, not checked) and does not carry it yet;
// row takes the new reason. The order as rebuilt for the relay, or nil when nothing was written. b.mu and b.dbMu must
// be held.
func (b *botHub) markLateProofsDisagreeLocked(userID int64, row *accounts.BotOrderRow) (*botOrder, error) {
	if row.State != "outcome_unknown" || row.CheckedAt != 0 || lateProofsDisagreed(row.Reason) {
		return nil, nil
	}
	reason := withPart(row.Reason, markLateProofsDisagree)
	ok, err := b.acc.EndBotOrderLate(userID, row.ID, row.State, reason, row.Stake, false, b.now().UnixMilli())
	if err != nil || !ok {
		return nil, err
	}
	row.Reason = reason
	o := lateOrderOf(userID, *row, row.State)
	o.reason = reason
	return o, nil
}

// openOrderAlertLocked returns userID's alert titled title about orderID that is open in the app (stored, neither
// resolved nor dismissed), or nil. b.dbMu must be held (every earlier alert write is done).
func (b *botHub) openOrderAlertLocked(userID int64, orderID, title string) (*accounts.BotAlertRow, error) {
	if b.acc == nil {
		return nil, nil
	}
	rows, err := b.acc.ListBotAlerts(userID, 1000) // the open ones first
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].ResolvedAt != 0 {
			break
		}
		if rows[i].OrderID == orderID && rows[i].Title == title {
			return &rows[i], nil
		}
	}
	return nil, nil
}

// lateProofsDisagreeLocked logs and alerts a confirmed_late that contradicts the order's not_placed_late (see
// titleLateProofsDisagree): open, the order's open alert (openOrderAlertLocked), is updated in place; else a new one is
// raised on the attention kind's switches. b.mu must be held.
func (b *botHub) lateProofsDisagreeLocked(userID, codeID int64, row accounts.BotOrderRow, in botEventIn, open *accounts.BotAlertRow, fx *effects) {
	o := lateOrderOf(userID, row, row.State)
	var books []string
	for _, i := range disagreeingLegs(userID, row, in) {
		books = append(books, bookLabel(o.legs[i].Bookmaker))
	}
	log.Warn().Int64("user", userID).Int64("agent", codeID).Str("order_id", row.ID).Str("state", row.State).Str("reason", row.Reason).
		Interface("legs", in.Legs).Msg("bot order: late proofs disagree (not placed late earlier, confirmed late now): refused")
	if b.alerts == nil {
		return
	}
	blocked := ""
	if lateProofsDisagreed(row.Reason) {
		blocked = detailLateCashoutBlocked
	}
	detail := joinDetail("Order "+shortID(row.ID), o.info.Match, strings.Join(books, ", "), detailLateProofsDisagree, blocked, hintCheckBetHistory)
	if open != nil {
		a := alertOfRow(*open)
		a.Detail, a.CreatedAt = detail, b.now().UnixMilli()
		if b.acc != nil {
			id, at := a.ID, a.CreatedAt
			fx.write(func() error { return b.acc.UpdateBotAlertDetail(id, row.ID, detail, at) })
		}
		fx.events = append(fx.events, userMsg{userID: userID, payload: alertMessage(a)})
		return
	}
	b.raiseLocked(userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: row.CodeID, OrderID: row.ID,
		Title: titleLateProofsDisagree, Detail: detail}, nil, fx)
}

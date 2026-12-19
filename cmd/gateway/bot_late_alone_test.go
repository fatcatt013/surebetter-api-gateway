package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// A lone pressed leg (protocol 17, owner 2026-12-18 after order 0154f503): Fortuna first, pressed and never confirmed,
// Tipsport held at Ready and never pressed. The order's final event reports Fortuna placed (pressed) and Tipsport not.

// loneEnv is a live app order Fortuna 390 @ 1.54 / Tipsport 210 @ 2.95, auto mode on (dry), the controller live and
// Pause on outcome unknown off, ended outcome_unknown with Fortuna pressed (placed: true) and Tipsport never pressed.
func loneEnv(t *testing.T, live bool) (*autoEnv, string) {
	t.Helper()
	return loneEnvWith(t, live, false, false)
}

// loneEnvWith is loneEnv with Pause on outcome unknown (pauseOnUnknown) and the order's flow gone stuck before its end
// (stuck: the auto pause is then its "Stuck order" trigger, the outcome_unknown end joins it).
func loneEnvWith(t *testing.T, live, pauseOnUnknown, stuck bool) (*autoEnv, string) {
	t.Helper()
	e := newAutoEnv(t, "B")
	e.bots.alerts = newAlertEngine(e.clk.now())
	e.agent(win("tipsport", 1, "idle"), win("fortuna", 1, "idle"), win("tipsport", 2, "idle"), win("fortuna", 2, "idle"))
	e.controller(func(st *accounts.BotSettings) {
		st.OrdersAtOnce, st.PauseOnUnknown, st.DryRun = 3, pauseOnUnknown, false
	})
	e.setAuto("dry", "", "", `{"atOnce":3,"perDay":20,"stakePerDay":0,"gapSec":0,"books":[],"perBook":{}}`)
	liveJSON := `,"live":true,"is_live":true`
	if !live {
		liveJSON = `,"live":false,"is_live":false`
	}
	body := strings.TrimSuffix(orderJSON("esports-live:tyloo:W:1", legJSON("fortuna", "s1", 1.54, 390), legJSON("tipsport", "s2", 2.95, 210)), "}") +
		`,"match":"TYLOO – Rare Atom","market":"Winner"` + liveJSON + `}`
	id := postOrderOK(t, e.srv, e.token, body).OrderID
	if stuck {
		e.event(`{"order_id":"` + id + `","event":"flow",` + stuckFlowJSON + `}`)
	}
	e.event(`{"order_id":"` + id + `","event":"outcome_unknown","bookmaker":"fortuna","reason":"Fortuna placeBet: no confirmation seen within 10–60 s",` +
		`"legs":[{"bookmaker":"fortuna","stake":390,"odds":1.54,"placed":true},{"bookmaker":"tipsport","stake":210,"odds":2.95,"placed":false}]}`)
	return e, id
}

func (e *autoEnv) proto(n string) {
	e.t.Helper()
	body := strings.Replace(p2Status("", win("tipsport", 1, "idle"), win("fortuna", 1, "idle"), win("tipsport", 2, "idle"), win("fortuna", 2, "idle")),
		`"proto":2`, `"proto":`+n, 1)
	if s, b := postStatus(e.t, e.srv, e.code, body); s != 200 {
		e.t.Fatalf("status: %d %s", s, b)
	}
}

func (e *autoEnv) post(body string) (int, string) {
	e.t.Helper()
	return postEvent(e.t, e.srv, e.code, body)
}

const (
	loneNone  = `[{"bookmaker":"fortuna","stake":390,"odds":1.54,"placed":false},{"bookmaker":"tipsport","stake":210,"odds":2.95,"placed":false}]`
	loneFound = `[{"bookmaker":"fortuna","stake":390,"odds":1.6,"placed":true,"ticket_id":"F-1"},{"bookmaker":"tipsport","stake":210,"odds":2.95,"placed":false}]`
)

func loneNotPlaced(id string) string {
	return `{"order_id":"` + id + `","event":"not_placed_late","bookmaker":"fortuna",` +
		`"reason":"Fortuna: not in the bet history (3 reads over 6 min, the history reaches past the press) · Tipsport never pressed: nothing placed","legs":` + loneNone + `}`
}

func loneConfirmed(id string) string {
	return `{"order_id":"` + id + `","event":"confirmed_late","bookmaker":"fortuna",` +
		`"reason":"Fortuna: found in the bet history (390 Kč at 1.60) · Tipsport never pressed: placed alone","legs":` + loneFound + `}`
}

// Order 0154f503: proven not placed from protocol 17 only; the order ends stopped and checked, every leg not placed,
// its "Outcome unknown" alert resolved, a "Stopped" info alert, and the auto pause it alone raised lifted.
func TestLateAlone_NothingPlaced(t *testing.T) {
	e, id := loneEnv(t, true)
	if r, ids := e.autoPause(); r != "Outcome unknown · order "+id[:8] || len(ids) != 1 {
		t.Fatalf("paused: %q %v", r, ids)
	}
	// Protocol 13 (the late proof, no lone legs): refused, nothing changes.
	e.proto("13")
	if s, b := e.post(loneNotPlaced(id)); s != 400 || !strings.Contains(b, "bad_event") {
		t.Fatalf("protocol 13: %d %s", s, b)
	}
	if row, _, _ := e.svc.BotOrderByID(e.userID, id); row.State != "outcome_unknown" {
		t.Fatalf("changed by protocol 13: %+v", row)
	}
	e.proto("17")
	if s, b := e.post(loneNotPlaced(id)); s != 204 {
		t.Fatalf("not_placed_late: %d %s", s, b)
	}
	row, _, _ := e.svc.BotOrderByID(e.userID, id)
	want := "Not placed late · Fortuna: not in the bet history (3 reads over 6 min, the history reaches past the press) · Tipsport never pressed: nothing placed"
	if row.State != "stopped" || row.CheckedAt == 0 || row.Stake != 0 || row.Reason != want {
		t.Fatalf("order row: %+v", row)
	}
	var stored []storedLeg
	json.Unmarshal([]byte(row.LegsJSON), &stored)
	if len(stored) != 2 || stored[0].Placed == nil || *stored[0].Placed || stored[1].Placed == nil || *stored[1].Placed {
		t.Fatalf("stored legs: %+v", stored)
	}
	ledger := orderLedger(t, e, id)
	if len(ledger) != 2 || ledger[0].Result != notPlaced || ledger[0].ResultSource != "bot" || ledger[1].Result != notPlaced ||
		ledger[1].ResultSource != "bot" || ledger[1].Bookmaker != "tipsport" || ledger[0].Payout != nil {
		t.Fatalf("ledger: %+v", ledger)
	}
	// Nothing placed: no order in the bankroll's list or counts.
	orders, err := e.bots.loadLedger(e.userID)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.row.ID == id && !o.nothingPlaced() {
			t.Fatalf("the order counts in the bankroll: %+v", o.legs)
		}
	}
	if r, ids := e.autoPause(); r != "" || len(ids) != 0 {
		t.Fatalf("still auto paused: %q %v", r, ids)
	}
	if a := e.alertRows(titleAutoPaused); len(a) != 1 || !strings.HasSuffix(a[0], "|true") {
		t.Fatalf("auto paused alert: %v", a)
	}
	if a := e.alertRows(titleOutcomeUnknown); len(a) != 1 || !strings.HasSuffix(a[0], "|true") {
		t.Fatalf("outcome unknown alert: %v", a)
	}
	if a := e.alertRows(orderResultTitles["stopped"]); len(a) != 1 || !strings.Contains(a[0], want) {
		t.Fatalf("stopped alert: %v", a)
	}
	if a := e.alertRows(titleOneLegPlaced); len(a) != 0 {
		t.Fatalf("one leg placed raised: %v", a)
	}
	// Posted again: 204, nothing changes; no cashout.
	if s, _ := e.post(loneNotPlaced(id)); s != 204 {
		t.Fatalf("again: %d", s)
	}
	if again, _, _ := e.svc.BotOrderByID(e.userID, id); again.State != "stopped" || again.Reason != want || again.CheckedAt != row.CheckedAt {
		t.Fatalf("changed by the repeat: %+v", again)
	}
	s, b := request(t, e.srv, "GET", "/api/me/bot/orders/"+id+"/late-cashout?leg=0", "", "", bearer(e.code))
	if s != 200 || !strings.Contains(b, `"ok":false`) {
		t.Fatalf("late cashout after nothing placed: %d %s", s, b)
	}
}

// Never when a leg the final event reported placed would be called never pressed (both legs pressed: two legs proven
// is no proof), never prematch, never over the owner's decision; another order's pause stays.
func TestLateAlone_NothingPlacedRefusals(t *testing.T) {
	r := newLateRig(t)
	both := r.unknown("arb-both", false) // both legs reported placed at the end
	r.status(strings.Replace(tipBetIdle, `"proto":2`, `"proto":17`, 1))
	none := `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":false},{"bookmaker":"betano","stake":1030,"odds":2,"placed":false}]`
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(both, none)); s != 400 {
		t.Fatalf("both pressed, none placed: %d %s", s, b)
	}
	// The one-sided proof (protocol 12/13) still works from 17.
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(both, notPlacedLegs)); s != 204 {
		t.Fatalf("one-sided from 17: %d %s", s, b)
	}

	e, id := loneEnv(t, false)
	e.proto("17")
	if s, b := e.post(loneNotPlaced(id)); s != 400 {
		t.Fatalf("prematch: %d %s", s, b)
	}
	e2, id2 := loneEnv(t, true)
	e2.proto("17")
	if _, err := e2.svc.SetBotLedgerResult(e2.userID, id2, 0, "not_placed", nil, nil, "manual", e2.clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if s, _ := e2.post(loneNotPlaced(id2)); s != 404 {
		t.Fatalf("a leg the owner set: %d", s)
	}
	// Another order joined the pause: it stays for the owner's Resume.
	e3, id3 := loneEnv(t, true)
	other := postOrderOK(t, e3.srv, e3.token, orderJSON("tennis-live:bb:T:1", legJSON("tipsport", "s1", 2.1, 100), legJSON("fortuna", "s2", 2.05, 102)))
	e3.event(`{"order_id":"` + other.OrderID + `","event":"outcome_unknown","reason":"no answer"}`)
	e3.proto("17")
	if s, b := e3.post(loneNotPlaced(id3)); s != 204 {
		t.Fatalf("nothing placed: %d %s", s, b)
	}
	if r, ids := e3.autoPause(); r != "Outcome unknown · order "+id3[:8] || len(ids) != 2 {
		t.Fatalf("pause: %q %v", r, ids)
	}
}

// Found while the other leg was never pressed: one leg placed alone (outcome_unknown, "Confirmed late · …"), its ledger
// row open at the ticket's odds, the other not placed, "One leg placed", the standalone cashout allowed on the found leg;
// then cashed_out_late ends it as after not_placed_late.
func TestLateAlone_ConfirmedLateOneLegPlaced(t *testing.T) {
	e, id := loneEnv(t, true)
	e.proto("13")
	if s, b := e.post(loneConfirmed(id)); s != 400 {
		t.Fatalf("protocol 13: %d %s", s, b)
	}
	e.proto("17")
	if s, b := e.post(loneConfirmed(id)); s != 204 {
		t.Fatalf("confirmed_late: %d %s", s, b)
	}
	row, _, _ := e.svc.BotOrderByID(e.userID, id)
	want := "Confirmed late · Fortuna: found in the bet history (390 Kč at 1.60) · Tipsport never pressed: placed alone"
	if row.State != "outcome_unknown" || row.CheckedAt != 0 || row.Reason != want {
		t.Fatalf("order row: %+v", row)
	}
	ledger := orderLedger(t, e, id)
	if len(ledger) != 2 || ledger[0].Result != "open" || ledger[0].Odds != 1.6 || ledger[0].TicketID != "F-1" ||
		ledger[1].Result != notPlaced || ledger[1].ResultSource != "bot" {
		t.Fatalf("ledger: %+v", ledger)
	}
	orders, _ := e.bots.loadLedger(e.userID)
	var found bool
	for _, o := range orders {
		if o.row.ID == id {
			found = true
			if ev := o.eval(e.clk.now().UnixMilli()); ev.status != "pending" || !ev.oneSided {
				t.Fatalf("eval: %+v", ev)
			}
		}
	}
	if !found {
		t.Fatal("not in the ledger")
	}
	if a := e.alertRows(titleOutcomeUnknown); len(a) != 1 || !strings.HasSuffix(a[0], "|true") {
		t.Fatalf("outcome unknown alert: %v", a)
	}
	if a := e.alertRows(titleOneLegPlaced); len(a) != 1 || !strings.HasSuffix(a[0], want+" · "+hintLateCashout+"|false") {
		t.Fatalf("one leg placed alert: %v", a)
	}
	if r, _ := e.autoPause(); r == "" {
		t.Fatal("the auto pause was lifted with a bet left alone")
	}
	// Posted again: 204, nothing changes.
	if s, _ := e.post(loneConfirmed(id)); s != 204 {
		t.Fatalf("again: %d", s)
	}
	if a := e.alertRows(titleOneLegPlaced); len(a) != 1 {
		t.Fatalf("raised again: %v", a)
	}
	// The standalone cashout of the found leg.
	cash := func(leg string) lateCashoutView {
		_, b := request(t, e.srv, "GET", "/api/me/bot/orders/"+id+"/late-cashout?leg="+leg, "", "", bearer(e.code))
		var v lateCashoutView
		json.Unmarshal([]byte(b), &v)
		return v
	}
	if v := cash("0"); !v.OK {
		t.Fatalf("late cashout leg 0: %+v", v)
	}
	if v := cash("1"); v.OK || v.Why != "the leg is not placed" {
		t.Fatalf("late cashout leg 1: %+v", v)
	}
	at := e.clk.now().UnixMilli()
	res := `{"results":[{"orderId":"` + id + `","leg":0,"windowId":"fortuna-1","result":"cashed_out","payout":370,"settledAt":` + itoa(at) + `}]}`
	if s, b := request(t, e.srv, "POST", "/api/me/bot/results", "", res, bearer(e.code)); s != 200 {
		t.Fatalf("result: %d %s", s, b)
	}
	e.event(`{"order_id":"` + id + `","event":"cashed_out_late","bookmaker":"fortuna","reason":"Fortuna cashed out · 370 Kč of 390 Kč"}`)
	if row, _, _ := e.svc.BotOrderByID(e.userID, id); row.State != "cashed_out" || row.CheckedAt == 0 || row.Reason != want+" · Fortuna cashed out · 370 Kč of 390 Kč" {
		t.Fatalf("after the cashout: %+v", row)
	}
	e.event(`{"order_id":"` + id + `","event":"cashed_out_late","bookmaker":"fortuna","reason":"Fortuna cashed out · 370 Kč of 390 Kč"}`) // again
}

// A leg the final event reported placed may never be left not placed by confirmed_late (that is not_placed_late's
// proof); a prematch lone leg found is one leg placed alone, with no cashout (the owner decides).
func TestLateAlone_ConfirmedLateRefusals(t *testing.T) {
	r := newLateRig(t)
	both := r.unknown("arb-both", false)
	r.status(strings.Replace(tipBetIdle, `"proto":2`, `"proto":17`, 1))
	ev := `{"order_id":"` + both + `","event":"confirmed_late","bookmaker":"tipsport","reason":"x","legs":` + notPlacedLegs + `}`
	if s, b := postEvent(t, r.srv, r.code, ev); s != 400 {
		t.Fatalf("a pressed leg left not placed: %d %s", s, b)
	}
	none := `{"order_id":"` + both + `","event":"confirmed_late","reason":"x","legs":[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":false},{"bookmaker":"betano","stake":1030,"odds":2,"placed":false}]}`
	if s, _ := postEvent(t, r.srv, r.code, none); s != 400 {
		t.Fatalf("none placed: %d", s)
	}

	e, id := loneEnv(t, false)
	e.proto("17")
	if s, b := e.post(loneConfirmed(id)); s != 204 {
		t.Fatalf("prematch lone leg found: %d %s", s, b)
	}
	if a := e.alertRows(titleOneLegPlaced); len(a) != 1 || strings.Contains(a[0], hintLateCashout) {
		t.Fatalf("prematch alert: %v", a)
	}
	_, b := request(t, e.srv, "GET", "/api/me/bot/orders/"+id+"/late-cashout?leg=0", "", "", bearer(e.code))
	if !strings.Contains(b, `"why":"a prematch order"`) {
		t.Fatalf("prematch cashout: %s", b)
	}
}

// Probe A (review of f2e7a04): a lone leg confirmed late (Fortuna open with ticket F-1) is never flipped to not placed by
// a later not_placed_late: refused 404 (the order was already proven late), the order and its ledger untouched.
func TestLateAlone_NothingPlacedAfterConfirmedLateRefused(t *testing.T) {
	e, id := loneEnv(t, true)
	e.proto("17")
	if s, b := e.post(loneConfirmed(id)); s != 204 {
		t.Fatalf("confirmed_late: %d %s", s, b)
	}
	before, _, _ := e.svc.BotOrderByID(e.userID, id)
	if s, b := e.post(loneNotPlaced(id)); s != 404 || !strings.Contains(b, "unknown_order") {
		t.Fatalf("not_placed_late after confirmed_late: %d %s", s, b)
	}
	row, _, _ := e.svc.BotOrderByID(e.userID, id)
	if row.State != "outcome_unknown" || row.CheckedAt != 0 || row.Reason != before.Reason || row.LegsJSON != before.LegsJSON {
		t.Fatalf("order row changed: %+v", row)
	}
	ledger := orderLedger(t, e, id)
	if ledger[0].Result != "open" || ledger[0].TicketID != "F-1" || ledger[1].Result != notPlaced {
		t.Fatalf("ledger: %+v", ledger)
	}
	if r, ids := e.autoPause(); r != unknownPauseReason(id) || len(ids) != 1 {
		t.Fatalf("auto pause lifted: %q %v", r, ids)
	}
}

// Probe B (review of f2e7a04): an ordinary outcome_unknown (Tipsport confirmed, Betano not) proven one-sided by
// protocol 12/13 is never rewritten into a lone confirmed_late, nor ended "nothing placed": both refused 404, Tipsport's
// bet stays open under the one-sided order.
func TestLateAlone_OneSidedNeverRewritten(t *testing.T) {
	r := newLateRig(t)
	id := r.unknown("arb-probe-b", false)
	r.status(strings.Replace(tipBetIdle, `"proto":2`, `"proto":17`, 1))
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 204 {
		t.Fatalf("one-sided not_placed_late: %d %s", s, b)
	}
	before, _, _ := r.svc.BotOrderByID(r.userID, id)
	lone := `{"order_id":"` + id + `","event":"confirmed_late","bookmaker":"tipsport","reason":"x","legs":` + notPlacedLegs + `}`
	if s, b := postEvent(t, r.srv, r.code, lone); s != 404 {
		t.Fatalf("confirmed_late after the one-sided proof: %d %s", s, b)
	}
	none := `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":false},{"bookmaker":"betano","stake":1030,"odds":2,"placed":false}]`
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, none)); s != 404 {
		t.Fatalf("nothing placed after the one-sided proof: %d %s", s, b)
	}
	row, _, _ := r.svc.BotOrderByID(r.userID, id)
	if row.State != "outcome_unknown" || row.CheckedAt != 0 || row.Reason != before.Reason || row.LegsJSON != before.LegsJSON {
		t.Fatalf("order row changed: %+v", row)
	}
	legs := ledgerOf(t, r.svc, r.userID)
	if len(legs) != 2 || legs[0].Result != "open" || legs[1].Result != notPlaced {
		t.Fatalf("ledger: %+v", legs)
	}
	// The one-sided proof posted again is still a repeat (204, nothing changes).
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 204 {
		t.Fatalf("one-sided again: %d %s", s, b)
	}
}

// Finding 6 (review of f2e7a04): after a one-sided proof a full confirmed_late (protocol 9: every leg placed) is refused
// 404: it would make the order placed while the proven leg's ledger row stays not_placed.
func TestLate_FullConfirmedAfterOneSidedRefused(t *testing.T) {
	r := newLateRig(t)
	id := r.unknown("arb-f6", false)
	r.proto13()
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 204 {
		t.Fatalf("one-sided not_placed_late: %d %s", s, b)
	}
	both := `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2.1,"placed":true}]`
	if s, b := postEvent(t, r.srv, r.code, `{"order_id":"`+id+`","event":"confirmed_late","reason":"x","legs":`+both+`}`); s != 404 {
		t.Fatalf("full confirmed_late after the one-sided proof: %d %s", s, b)
	}
	if row, _, _ := r.svc.BotOrderByID(r.userID, id); row.State != "outcome_unknown" || !strings.HasPrefix(row.Reason, reasonNotPlacedLate) {
		t.Fatalf("order row: %+v", row)
	}
}

// A leg the nothing-placed proof would write not placed is never one the ledger already knows better: a ticket id, or a
// result the bot read (won, lost…). Refused 404, the ledger untouched.
func TestLateAlone_NothingPlacedNeverOverridesASettledLeg(t *testing.T) {
	e, id := loneEnv(t, true)
	e.proto("17")
	at := e.clk.now().UnixMilli()
	zero := 0.0
	if _, err := e.svc.SetBotLedgerResult(e.userID, id, 0, "lost", &zero, &at, "bot", at); err != nil {
		t.Fatal(err)
	}
	if s, b := e.post(loneNotPlaced(id)); s != 404 {
		t.Fatalf("a leg the bot settled lost: %d %s", s, b)
	}
	if l := orderLedger(t, e, id); l[0].Result != "lost" || l[0].ResultSource != "bot" {
		t.Fatalf("ledger: %+v", l)
	}

	e2, id2 := loneEnv(t, true)
	e2.proto("17")
	if _, err := e2.db.Exec(`UPDATE bot_ledger_legs SET ticket_id = 'F-9' WHERE order_id = ? AND leg = 0`, id2); err != nil {
		t.Fatal(err)
	}
	if s, b := e2.post(loneNotPlaced(id2)); s != 404 {
		t.Fatalf("a leg with a ticket: %d %s", s, b)
	}
	if l := orderLedger(t, e2, id2); l[0].Result != "open" {
		t.Fatalf("ledger: %+v", l)
	}
	if row, _, _ := e2.svc.BotOrderByID(e2.userID, id2); row.State != "outcome_unknown" {
		t.Fatalf("order row: %+v", row)
	}
}

// Nothing placed updates auto mode's day: an order whose day was loaded after it ended (its Fortuna ledger row open, as
// after a restart) no longer blocks its match once every leg is proven not placed.
func TestLateAlone_NothingPlacedLiftsTheMatchBlock(t *testing.T) {
	e, id := loneEnv(t, true)
	e.proto("17")
	e.bots.mu.Lock()
	e.bots.forgetAutoDayLocked(e.userID)
	d, err := e.bots.autoDayLocked(e.userID, &effects{})
	if err != nil {
		e.bots.mu.Unlock()
		t.Fatal(err)
	}
	rec := d.recs[id]
	may := rec != nil && rec.mayHavePlaced() && rec.ledger[0] == "open"
	e.bots.mu.Unlock()
	if !may {
		t.Fatalf("before: %+v", rec)
	}
	if s, b := e.post(loneNotPlaced(id)); s != 204 {
		t.Fatalf("not_placed_late: %d %s", s, b)
	}
	e.bots.mu.Lock()
	rec = e.bots.auto.days[e.userID].recs[id]
	e.bots.mu.Unlock()
	if rec == nil || rec.state != "stopped" || rec.mayHavePlaced() {
		t.Fatalf("after: %+v", rec)
	}
}

// Nothing placed lifts the "Stuck order" auto pause this order alone raised (the outcome_unknown end joined it).
func TestLateAlone_NothingPlacedLiftsItsStuckPause(t *testing.T) {
	e, id := loneEnvWith(t, true, false, true)
	if r, ids := e.autoPause(); r != stuckPauseReason(id) || len(ids) != 1 {
		t.Fatalf("paused: %q %v", r, ids)
	}
	e.proto("17")
	if s, b := e.post(loneNotPlaced(id)); s != 204 {
		t.Fatalf("not_placed_late: %d %s", s, b)
	}
	if r, ids := e.autoPause(); r != "" || len(ids) != 0 {
		t.Fatalf("still auto paused: %q %v", r, ids)
	}
}

// With Pause on outcome unknown on, nothing placed lifts the auto pause but never the bots' own pause (the owner resumes).
func TestLateAlone_NothingPlacedKeepsTheBotsPause(t *testing.T) {
	e, id := loneEnvWith(t, true, true, false)
	if st, _ := e.svc.BotSettings(e.userID); !st.Paused {
		t.Fatal("not paused on outcome unknown")
	}
	e.proto("17")
	if s, b := e.post(loneNotPlaced(id)); s != 204 {
		t.Fatalf("not_placed_late: %d %s", s, b)
	}
	if st, _ := e.svc.BotSettings(e.userID); !st.Paused {
		t.Fatal("the bots' pause was lifted")
	}
	if r, _ := e.autoPause(); r != "" {
		t.Fatalf("still auto paused: %q", r)
	}
}

// Three legs (the sorting rule, notPlacedLateLegsOf; orders are two-legged today): nothing placed needs exactly one
// played leg reported placed at the end and every other one never pressed; the one-sided proof exactly one leg proven
// and every other placed. Two pressed legs both "not placed" is no proof, nor is a mix; rule 5's released leg is not
// played.
func TestLateAlone_NotPlacedLateLegsOfThreeLegs(t *testing.T) {
	leg := func(p *bool, released bool) storedLeg { return storedLeg{Placed: p, Released: released} }
	yes, no := ptr(true), ptr(false)
	type c struct {
		name          string
		stored, final []storedLeg
		alone         bool
		want          []int
		nothing, err  bool
	}
	for _, tc := range []c{
		{"one of three pressed, nothing placed", []storedLeg{leg(yes, false), leg(no, false), leg(no, false)},
			[]storedLeg{leg(no, false), leg(no, false), leg(no, false)}, true, []int{0, 1, 2}, true, false},
		{"the same before protocol 17", []storedLeg{leg(yes, false), leg(no, false), leg(no, false)},
			[]storedLeg{leg(no, false), leg(no, false), leg(no, false)}, false, nil, false, true},
		{"two pressed, both not placed", []storedLeg{leg(yes, false), leg(yes, false), leg(no, false)},
			[]storedLeg{leg(no, false), leg(no, false), leg(no, false)}, true, nil, false, true},
		{"a pressed leg left placed beside a never-pressed one", []storedLeg{leg(yes, false), leg(yes, false), leg(no, false)},
			[]storedLeg{leg(yes, false), leg(no, false), leg(no, false)}, true, nil, false, true},
		{"one-sided of three", []storedLeg{leg(yes, false), leg(yes, false), leg(yes, false)},
			[]storedLeg{leg(yes, false), leg(no, false), leg(yes, false)}, false, []int{1}, false, false},
		{"one unreported leg proven, two never pressed", []storedLeg{leg(nil, false), leg(no, false), leg(no, false)},
			[]storedLeg{leg(no, false), leg(no, false), leg(no, false)}, true, []int{0, 1, 2}, true, false},
		{"a released leg is not played", []storedLeg{leg(yes, false), leg(no, true)},
			[]storedLeg{leg(no, false), leg(no, true)}, true, nil, false, true},
		{"released beside two played", []storedLeg{leg(yes, false), leg(no, false), leg(no, true)},
			[]storedLeg{leg(no, false), leg(no, false), leg(no, true)}, true, []int{0, 1}, true, false},
	} {
		got, nothing, err := notPlacedLateLegsOf(tc.stored, tc.final, tc.alone)
		if (err != nil) != tc.err || nothing != tc.nothing || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v %v %v", tc.name, got, nothing, err)
		}
	}
}

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The in-pair cashout the agent confirmed (stuck mode's, the giant error's; owner 2026-12-13 after order 196aa0a6):
// the final cashed_out event's legs carry the cashed-out leg's amount (legs[].cashout).

// cashoutEnv is a live app order on Tipsport 400 @ 1.93 / Fortuna 340 @ 2.26, auto mode on (dry), the controller live.
func cashoutEnv(t *testing.T) (*autoEnv, string) {
	t.Helper()
	e := newAutoEnv(t, "B")
	e.bots.alerts = newAlertEngine(e.clk.now())
	e.agent(win("tipsport", 1, "idle"), win("fortuna", 1, "idle"), win("tipsport", 2, "idle"), win("fortuna", 2, "idle"))
	e.controller(func(st *accounts.BotSettings) { st.OrdersAtOnce, st.PauseOnUnknown, st.DryRun = 3, false, false })
	e.setAuto("dry", "", "", `{"atOnce":3,"perDay":20,"stakePerDay":0,"gapSec":0,"books":[],"perBook":{}}`)
	o := postOrderOK(t, e.srv, e.token, orderJSON("tennis-live:aa:T:1", legJSON("tipsport", "s1", 1.93, 400), legJSON("fortuna", "s2", 2.26, 340)))
	return e, o.OrderID
}

const stuckFlowJSON = `"flow":{"rule":"likely-first","playbook":"likelyFirst","phase":2,"stuck":{"since":1,"cashout":384,"choice":"cashout"}}`

// cashedOutEvent is order id's cashed_out final event; cashout "" = an agent that does not report the amount.
func cashedOutEvent(id, cashout string) string {
	c := ""
	if cashout != "" {
		c = `,"cashout":` + cashout
	}
	return `{"order_id":"` + id + `","event":"cashed_out","bookmaker":"tipsport",` +
		`"reason":"Fortuna rejected the ticket: odds changed 2.26 → 2.19 · More likely side cashed out · 384 Kč of 400 · result -16 Kč",` +
		`"legs":[{"bookmaker":"tipsport","stake":400,"odds":1.93,"placed":true` + c + `},` +
		`{"bookmaker":"fortuna","stake":340,"odds":2.19,"placed":false,"place":{"result":"odds_changed"}}]}`
}

func orderLedger(t *testing.T, e *autoEnv, id string) map[int]accounts.BotLedgerLeg {
	t.Helper()
	legs, err := e.svc.BotLedgerLegs(e.userID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]accounts.BotLedgerLeg{}
	for _, l := range legs {
		if l.OrderID == id {
			out[l.Leg] = l
		}
	}
	return out
}

// Order 196aa0a6: stuck, then the first bet cashed out (confirmed, 384 of 400), the other leg refused. The ledger
// settles the order at once (Tipsport cashed_out 384, Fortuna not_placed: a loss of 16 Kč), the order is checked, the
// stuck pause it raised is lifted (no "One leg placed" pause), and the alert states the cashout and the loss.
func TestCashout_ConfirmedSettlesLedgerAndLiftsStuckPause(t *testing.T) {
	e, id := cashoutEnv(t)
	e.event(`{"order_id":"` + id + `","event":"flow",` + stuckFlowJSON + `}`)
	if r, ids := e.autoPause(); r != "Stuck order · order "+id[:8] || len(ids) != 1 {
		t.Fatalf("stuck: %q %v", r, ids)
	}
	e.event(cashedOutEvent(id, "384"))

	ledger := orderLedger(t, e, id)
	tip, fort := ledger[0], ledger[1]
	if len(ledger) != 2 || tip.Result != "cashed_out" || tip.Payout == nil || *tip.Payout != 384 || tip.ResultSource != "bot" || tip.SettledAt == nil {
		t.Fatalf("tipsport leg: %+v (ledger %d rows)", tip, len(ledger))
	}
	if fort.Result != notPlaced || fort.Payout != nil || fort.ResultSource != "bot" || fort.Bookmaker != "fortuna" {
		t.Fatalf("fortuna leg: %+v", fort)
	}
	orders, err := e.bots.loadLedger(e.userID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("ledger orders: %v %d", err, len(orders))
	}
	ev := orders[0].eval(e.clk.now().UnixMilli())
	if ev.status != "settled" || ev.profit == nil || *ev.profit != -16 || ev.pending {
		t.Fatalf("eval %+v (profit %v)", ev, ev.profit)
	}
	row, _, err := e.svc.BotOrderByID(e.userID, id)
	if err != nil || row.State != "cashed_out" || row.CheckedAt == 0 {
		t.Fatalf("order row: %v %+v", err, row)
	}
	if r, ids := e.autoPause(); r != "" || len(ids) != 0 {
		t.Fatalf("still paused: %q %v", r, ids)
	}
	if a := e.alertRows(titleAutoPaused); len(a) != 1 || !strings.HasSuffix(a[0], "|true") {
		t.Fatalf("auto paused alert not resolved: %v", a)
	}
	if a := e.alertRows(titleStuck); len(a) != 1 || !strings.HasSuffix(a[0], "|true") {
		t.Fatalf("stuck alert not resolved: %v", a)
	}
	a := e.alertRows("Cashed out")
	want := "order|" + id + "|Order " + id[:8] + " · Tipsport 1, Fortuna 1 (Home PC) · Tipsport cashed out 400 → 384 Kč · Fortuna not placed · " +
		"loss −16 Kč · Fortuna rejected the ticket: odds changed 2.26 → 2.19|false"
	if len(a) != 1 || a[0] != want {
		t.Fatalf("cashed out alert:\n got %v\nwant %s", a, want)
	}
	// The results checks no longer list the leg; a later read of the ticket replaces the result in place.
	if open := openLegsOf(orders, e.codeID); len(open) != 0 {
		t.Fatalf("open legs %+v", open)
	}
	now := e.clk.now().UnixMilli()
	e.bots.dbMu.Lock()
	st, err := e.bots.applyResult(e.userID, e.codeID, resultItem{OrderID: id, Leg: 0, WindowID: tip.WindowID, Result: "cashed_out",
		Payout: ptrF(384), SettledAt: &now}, now)
	e.bots.dbMu.Unlock()
	if err != nil || st != resultSame {
		t.Fatalf("results check: %v %s", err, st)
	}
	// A fresh arb on the same match stays blocked today (conservative): the match went stuck.
	e.expect(e.arb2("tennis-live:aa", "GAME_HANDICAP", 1), "match_blocked", "Match blocked today · order "+id[:8])
}

func ptrF(v float64) *float64 { return &v }

// A confirmed cashout never pauses auto ("One leg placed" was raised for every cashed_out before 2026-12-13), with or
// without the amount: nothing is left open.
func TestCashout_NeverPausesOneSided(t *testing.T) {
	for _, cashout := range []string{"384", ""} {
		e, id := cashoutEnv(t)
		e.event(cashedOutEvent(id, cashout))
		if r, ids := e.autoPause(); r != "" || len(ids) != 0 {
			t.Fatalf("cashout %q: paused %q %v", cashout, r, ids)
		}
	}
}

// An agent that does not report the amount: the leg stays open (the owner sets it), the other leg is not_placed, the
// order needs its check and the stuck pause stays for the owner's Resume; the alert keeps the agent's reason.
func TestCashout_WithoutAmountLeavesCheckAndPause(t *testing.T) {
	e, id := cashoutEnv(t)
	e.event(`{"order_id":"` + id + `","event":"flow",` + stuckFlowJSON + `}`)
	e.event(cashedOutEvent(id, ""))
	ledger := orderLedger(t, e, id)
	if ledger[0].Result != "open" || ledger[0].Payout != nil || ledger[1].Result != notPlaced {
		t.Fatalf("ledger %+v", ledger)
	}
	if row, _, _ := e.svc.BotOrderByID(e.userID, id); row.CheckedAt != 0 {
		t.Fatalf("checked without the amount: %+v", row)
	}
	if r, ids := e.autoPause(); r != "Stuck order · order "+id[:8] || len(ids) != 1 {
		t.Fatalf("pause %q %v", r, ids)
	}
	if a := e.alertRows("Cashed out"); len(a) != 1 || !strings.HasSuffix(a[0], "(Home PC) · Fortuna rejected the ticket: odds changed 2.26 → 2.19 · More likely side cashed out · 384 Kč of 400 · result -16 Kč|false") {
		t.Fatalf("alert %v", a)
	}
}

// Another order's pause, or one another order joined, is never lifted by this order's cashout.
func TestCashout_KeepsOtherPauses(t *testing.T) {
	e, id := cashoutEnv(t)
	e.event(`{"order_id":"` + id + `","event":"flow",` + stuckFlowJSON + `}`)
	other := postOrderOK(t, e.srv, e.token, orderJSON("tennis-live:bb:T:1", legJSON("tipsport", "s1", 2.1, 100), legJSON("fortuna", "s2", 2.05, 102)))
	e.event(`{"order_id":"` + other.OrderID + `","event":"outcome_unknown","reason":"no answer"}`)
	e.event(cashedOutEvent(id, "384"))
	if r, ids := e.autoPause(); r != "Stuck order · order "+id[:8] || len(ids) != 2 {
		t.Fatalf("pause %q %v", r, ids)
	}

	e2, id2 := cashoutEnv(t)
	first := postOrderOK(t, e2.srv, e2.token, orderJSON("tennis-live:cc:T:1", legJSON("tipsport", "s1", 2.1, 100), legJSON("fortuna", "s2", 2.05, 102)))
	e2.event(`{"order_id":"` + first.OrderID + `","event":"outcome_unknown","reason":"no answer"}`)
	e2.event(`{"order_id":"` + id2 + `","event":"flow",` + stuckFlowJSON + `}`)
	e2.event(cashedOutEvent(id2, "384"))
	if r, ids := e2.autoPause(); r != "Outcome unknown · order "+first.OrderID[:8] || len(ids) != 2 {
		t.Fatalf("pause %q %v", r, ids)
	}
}

// A cashout amount is kept only on a cashed_out event's placed leg, within 0 … stake · odds (+1 Kč).
func TestCashoutOf(t *testing.T) {
	fl := func(placed bool, v float64) finalLeg { return finalLeg{Placed: placed, Cashout: &v} }
	for _, c := range []struct {
		event string
		leg   finalLeg
		want  float64 // -1 = nil
	}{
		{"cashed_out", fl(true, 384), 384},
		{"cashed_out", fl(true, 384.456), 384.46},
		{"cashed_out", fl(true, 773), 773}, // 400 · 1.93 = 772 (+1 slack)
		{"cashed_out", fl(true, 774), -1},
		{"cashed_out", fl(true, -1), -1},
		{"cashed_out", fl(false, 384), -1},
		{"placed", fl(true, 384), -1},
		{"cashed_out", finalLeg{Placed: true}, -1},
	} {
		got := cashoutOf(c.event, c.leg, 400, 1.93)
		if (c.want < 0) != (got == nil) || (got != nil && *got != c.want) {
			t.Errorf("%s %+v: %v, want %v", c.event, c.leg, got, c.want)
		}
	}
}

// The Telegram line of a confirmed cashout, in Czech.
func TestCashout_TelegramText(t *testing.T) {
	a := botAlert{Kind: alertOrder, Severity: severityInfo, Title: "Cashed out", CreatedAt: time.Date(2026, 12, 13, 16, 5, 0, 0, prague).UnixMilli(),
		Detail: joinDetail("Order 196aa0a6", "Tipsport 1, Fortuna 1 (Home PC)",
			cashoutSummary([]storedLeg{
				{botLeg: botLeg{Bookmaker: "tipsport", Stake: 400, Odds: 1.93}, Placed: ptrB(true), Cashout: ptrF(384)},
				{botLeg: botLeg{Bookmaker: "fortuna", Stake: 340, Odds: 2.19}, Placed: ptrB(false)},
			}),
			cashoutWhy("Fortuna rejected the ticket: odds changed 2.26 → 2.19 · More likely side cashed out · 384 Kč of 400 · result -16 Kč"))}
	got := alertText(a, "", prague)
	want := severityIcons[severityInfo] + " Cashout · Příkaz 196aa0a6 · Tipsport 1, Fortuna 1 (Home PC) · Tipsport vyplaceno 400 → 384 Kč · " +
		"Fortuna nevsazeno · ztráta −16 Kč · Fortuna: tiket odmítnut, kurz se změnil 2.26 → 2.19 · 16:05"
	if got != want {
		t.Fatalf("telegram\n got %s\nwant %s", got, want)
	}
	// rule 5: a gain, the released leg not named; a reason the agent wrote otherwise stays English
	giant := cashoutSummary([]storedLeg{
		{botLeg: botLeg{Bookmaker: "tipsport", Stake: 1000, Odds: 2.05}, Placed: ptrB(true), Cashout: ptrF(1150.5)},
		{botLeg: botLeg{Bookmaker: "fortuna"}, Placed: ptrB(false), Released: true},
	})
	if giant != "Tipsport cashed out 1 000 → 1 150.50 Kč · profit +150.50 Kč" || cashoutWhy("Giant error · cashed out 1 150 Kč · result +150 Kč") != "Giant error" {
		t.Fatalf("giant %q", giant)
	}
	if cs := alertDetailCS(giant); cs != "Tipsport vyplaceno 1 000 → 1 150.50 Kč · zisk +150.50 Kč" {
		t.Fatalf("giant cs %q", cs)
	}
	if cs := alertDetailCS("Over placed, Under not placed · Fortuna refused the bet: Tiket nebyl vsazen"); cs != "Over placed, Under not placed · Fortuna: sázka odmítnuta: Tiket nebyl vsazen" {
		t.Fatalf("cs %q", cs)
	}
}

func ptrB(v bool) *bool { return &v }

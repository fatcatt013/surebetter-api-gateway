package main

import (
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// Follow-ups to dcbe65b: a confirmed_late that contradicts an earlier not_placed_late stays refused 404, and now raises
// a "Late proofs disagree" attention alert (one open per order, a repeat updates it); the cashout-late events refuse a
// prematch order as the late-cashout check does.

// disagreeRig is an alert rig with a live Slavia – Sparta order that ended outcome_unknown with both legs reported
// placed, then proven one-sided by a protocol-13 agent (Betano not placed late, Tipsport's bet alone).
func disagreeRig(t *testing.T) (*alertRig, string) {
	t.Helper()
	r := newAlertRig(t)
	r.live()
	setSettings(t, r.svc, r.b, r.uid, func(st *accounts.BotSettings) { st.PauseOnUnknown = false })
	r.link()
	r.agentWithWindows()
	res, err := r.b.submit(r.uid, botOrderIn{ArbKey: "arb-d", Match: "Slavia – Sparta", IsLive: true, Legs: []botLeg{
		{Bookmaker: "tipsport", SourceID: "s1", Odds: 2.1, Stake: 100}, {Bookmaker: "betano", SourceID: "s2", Odds: 2.05, Stake: 102}}})
	if err != nil || res.State != "sent" {
		t.Fatalf("order: %+v %v", res, err)
	}
	id := res.OrderID
	r.event(id, "accepted", "", "")
	if err := r.b.event(r.uid, r.code.ID, botEventIn{OrderID: id, Event: "outcome_unknown", Reason: "Betano placeBet: no confirmation", Legs: disagreeBoth}, ""); err != nil {
		t.Fatal(err)
	}
	if !r.b.setStatus(r.uid, r.code.ID, statusOf(botStatusIn{Proto: 13, Windows: []botWindow{alertWin("tipsport", 1, "idle", "bot", ""), alertWin("betano", 1, "idle", "bot", "")}})) {
		t.Fatal("status")
	}
	if err := r.b.notPlacedLate(r.uid, r.code.ID, botEventIn{OrderID: id, Event: eventNotPlacedLate, Bookmaker: "betano", Reason: "Betano: not in the bet history", Legs: disagreeOne}); err != nil {
		t.Fatal(err)
	}
	appMessages(r.app)
	r.out.take()
	return r, id
}

var (
	disagreeBoth = []finalLeg{{Bookmaker: "tipsport", Stake: 100, Odds: 2.1, Placed: true}, {Bookmaker: "betano", Stake: 102, Odds: 2.05, Placed: true}}
	disagreeOne  = []finalLeg{{Bookmaker: "tipsport", Stake: 100, Odds: 2.1, Placed: true}, {Bookmaker: "betano", Stake: 102, Odds: 2.05, Placed: false}}
)

func (r *alertRig) disagreeRows(orderID string) []accounts.BotAlertRow {
	r.t.Helper()
	var out []accounts.BotAlertRow
	for _, a := range r.rows() {
		if a.Title == titleLateProofsDisagree && a.OrderID == orderID {
			out = append(out, a)
		}
	}
	return out
}

func TestLate_DisagreeAlertWhenConfirmedLateContradictsNotPlacedLate(t *testing.T) {
	r, id := disagreeRig(t)
	logs := captureLogs(t)
	before, _, _ := r.svc.BotOrderByID(r.uid, id)
	confirm := botEventIn{OrderID: id, Event: eventConfirmedLate, Bookmaker: "betano", Reason: "Betano: found in the bet history", Legs: disagreeBoth}
	if err := r.b.confirmLate(r.uid, r.code.ID, confirm); err != errUnknownOrder {
		t.Fatalf("confirmed_late after not_placed_late: %v", err)
	}
	if row, _, _ := r.svc.BotOrderByID(r.uid, id); row.State != before.State || row.Reason != before.Reason || row.LegsJSON != before.LegsJSON || row.CheckedAt != 0 {
		t.Fatalf("order row changed: %+v", row)
	}
	if legs := ledgerOf(t, r.svc, r.uid); len(legs) != 2 || legs[0].Result != "open" || legs[1].Result != notPlaced {
		t.Fatalf("ledger: %+v", legs)
	}
	events, alerts, _ := appMessages(r.app)
	if len(events) != 0 || len(alerts) != 1 {
		t.Fatalf("app: %+v %+v", events, alerts)
	}
	a := alerts[0]
	wantDetail := "Order " + shortID(id) + " · Slavia – Sparta · Betano · " + detailLateProofsDisagree + " · " + hintCheckBetHistory
	if a.Title != titleLateProofsDisagree || a.Kind != alertAttention || a.Severity != severityAttention || a.OrderID != id ||
		a.AgentID != r.code.ID || a.Detail != wantDetail || a.ResolvedAt != 0 {
		t.Fatalf("alert: %+v", a)
	}
	if rows := r.disagreeRows(id); len(rows) != 1 || rows[0].ID != a.ID {
		t.Fatalf("rows: %+v", rows)
	}
	jobs := r.out.take()
	if len(jobs) != 1 || !strings.Contains(jobs[0].Text, "Dodatečná ověření si odporují") || !strings.Contains(jobs[0].Text, "zkontroluj historii sázek") {
		t.Fatalf("telegram: %+v", jobs)
	}
	if l := logs.String(); !strings.Contains(l, `"level":"warn"`) || !strings.Contains(l, id) || !strings.Contains(l, "late proofs disagree") {
		t.Fatalf("no warn line: %s", l)
	}

	// A repeat updates the open alert: same id, new time and detail in the app, no second row, no second Telegram.
	r.clk.t = r.clk.t.Add(3 * time.Minute)
	if err := r.b.confirmLate(r.uid, r.code.ID, confirm); err != errUnknownOrder {
		t.Fatalf("repeat: %v", err)
	}
	_, alerts, _ = appMessages(r.app)
	if len(alerts) != 1 || alerts[0].ID != a.ID || alerts[0].CreatedAt != r.clk.now().UnixMilli() || alerts[0].Detail != wantDetail {
		t.Fatalf("repeat app: %+v", alerts)
	}
	if rows := r.disagreeRows(id); len(rows) != 1 || rows[0].CreatedAt != r.clk.now().UnixMilli() {
		t.Fatalf("repeat rows: %+v", rows)
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("repeat telegram: %+v", jobs)
	}

	// Dismissed: no longer open in the app, so the next one is a new alert.
	if _, _, err := r.svc.DismissBotAlert(r.uid, a.ID, r.clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := r.b.confirmLate(r.uid, r.code.ID, confirm); err != errUnknownOrder {
		t.Fatalf("after dismiss: %v", err)
	}
	if _, alerts, _ = appMessages(r.app); len(alerts) != 1 || alerts[0].ID == a.ID {
		t.Fatalf("after dismiss: %+v", alerts)
	}
}

// A confirmed_late that agrees with the proof (the leg proven not placed still not placed) is refused 404 as before,
// without the alert.
func TestLate_NoDisagreeAlertWhenTheProofStands(t *testing.T) {
	r, id := disagreeRig(t)
	if err := r.b.confirmLate(r.uid, r.code.ID, botEventIn{OrderID: id, Event: eventConfirmedLate, Bookmaker: "tipsport", Reason: "x", Legs: disagreeOne}); err != errUnknownOrder {
		t.Fatalf("confirmed_late: %v", err)
	}
	if _, alerts, _ := appMessages(r.app); len(alerts) != 0 {
		t.Fatalf("alerts: %+v", alerts)
	}
	if rows := r.disagreeRows(id); len(rows) != 0 {
		t.Fatalf("rows: %+v", rows)
	}
}

// The attention switches decide as for the other attention alerts: "In the app" off stores nothing and sends no app
// message, Telegram still gets it (and again on a repeat, nothing being open in the app); both off: nothing.
func TestLate_DisagreeAlertFollowsTheAttentionSwitches(t *testing.T) {
	r, id := disagreeRig(t)
	set := func(app, tg bool) {
		st := defaultAlertSettings()
		st.Attention = alertChannels{App: app, Telegram: tg}
		if err := r.svc.SaveBotAlertSettings(r.uid, mustJSON(st)); err != nil {
			t.Fatal(err)
		}
		r.b.alertSettingsSaved(r.uid, st)
	}
	confirm := botEventIn{OrderID: id, Event: eventConfirmedLate, Bookmaker: "betano", Reason: "x", Legs: disagreeBoth}
	set(false, true)
	for i := 0; i < 2; i++ {
		if err := r.b.confirmLate(r.uid, r.code.ID, confirm); err != errUnknownOrder {
			t.Fatal(err)
		}
		if _, alerts, _ := appMessages(r.app); len(alerts) != 0 {
			t.Fatalf("app off: %+v", alerts)
		}
		if jobs := r.out.take(); len(jobs) != 1 {
			t.Fatalf("app off, telegram (%d): %+v", i, jobs)
		}
	}
	if rows := r.disagreeRows(id); len(rows) != 0 {
		t.Fatalf("app off rows: %+v", rows)
	}
	set(false, false)
	if err := r.b.confirmLate(r.uid, r.code.ID, confirm); err != errUnknownOrder {
		t.Fatal(err)
	}
	if _, alerts, _ := appMessages(r.app); len(alerts) != 0 {
		t.Fatalf("both off: %+v", alerts)
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("both off telegram: %+v", jobs)
	}
}

// Over HTTP (protocol 17): an order proven nothing placed (stopped, checked) whose lone leg the agent then finds is still
// refused 404 unknown_order, the order and ledger untouched, and the disagreement raised naming Fortuna.
func TestLateAlone_ConfirmedAfterNothingPlacedDisagrees(t *testing.T) {
	e, id := loneEnv(t, true)
	e.proto("17")
	if s, b := e.post(loneNotPlaced(id)); s != 204 {
		t.Fatalf("not_placed_late: %d %s", s, b)
	}
	before, _, _ := e.svc.BotOrderByID(e.userID, id)
	if s, b := e.post(loneConfirmed(id)); s != 404 || !strings.Contains(b, "unknown_order") {
		t.Fatalf("confirmed_late after nothing placed: %d %s", s, b)
	}
	row, _, _ := e.svc.BotOrderByID(e.userID, id)
	if row.State != "stopped" || row.Reason != before.Reason || row.LegsJSON != before.LegsJSON {
		t.Fatalf("order row changed: %+v", row)
	}
	if l := orderLedger(t, e, id); l[0].Result != notPlaced || l[1].Result != notPlaced {
		t.Fatalf("ledger: %+v", l)
	}
	a := e.alertRows(titleLateProofsDisagree)
	if len(a) != 1 || !strings.HasPrefix(a[0], "attention|"+id+"|Order "+shortID(id)+" · TYLOO – Rare Atom · Fortuna · "+detailLateProofsDisagree) {
		t.Fatalf("alert: %v", a)
	}
}

// A confirmed_late posted again on an order already confirmed late stays a 204 no-op; when its placed legs differ from
// the stored ones it is logged as a warning.
func TestLate_ConfirmedLateRepeatWithOtherLegsWarns(t *testing.T) {
	e, id := loneEnv(t, true)
	e.proto("17")
	if s, b := e.post(loneConfirmed(id)); s != 204 {
		t.Fatalf("confirmed_late: %d %s", s, b)
	}
	before, _, _ := e.svc.BotOrderByID(e.userID, id)
	logs := captureLogs(t)
	if s, b := e.post(loneConfirmed(id)); s != 204 {
		t.Fatalf("the same again: %d %s", s, b)
	}
	if strings.Contains(logs.String(), `"level":"warn"`) {
		t.Fatalf("warned on the same legs: %s", logs.String())
	}
	other := strings.Replace(loneConfirmed(id), `"odds":2.95,"placed":false`, `"odds":2.95,"placed":true`, 1)
	if s, b := e.post(other); s != 204 {
		t.Fatalf("other legs again: %d %s", s, b)
	}
	if l := logs.String(); !strings.Contains(l, `"level":"warn"`) || !strings.Contains(l, id) {
		t.Fatalf("no warn line: %s", l)
	}
	if row, _, _ := e.svc.BotOrderByID(e.userID, id); row.State != before.State || row.Reason != before.Reason || row.LegsJSON != before.LegsJSON {
		t.Fatalf("order row changed: %+v", row)
	}
	if a := e.alertRows(titleLateProofsDisagree); len(a) != 0 {
		t.Fatalf("alert: %v", a)
	}
}

// The cashout-late events refuse a prematch order (a lone leg confirmed late on it: the owner decides, as the
// late-cashout check says): 404 unknown_order like the events' other order refusals, nothing changes.
func TestLateCashoutEvents_RefusePrematch(t *testing.T) {
	for _, ev := range []string{eventCashedOutLate, eventCashoutOpen, eventCashoutUnknown} {
		t.Run(ev, func(t *testing.T) {
			e, id := loneEnv(t, false)
			e.proto("17")
			if s, b := e.post(loneConfirmed(id)); s != 204 {
				t.Fatalf("prematch lone leg found: %d %s", s, b)
			}
			before, _, _ := e.svc.BotOrderByID(e.userID, id)
			if s, b := e.post(`{"order_id":"` + id + `","event":"` + ev + `","bookmaker":"fortuna","reason":"Fortuna cashout"}`); s != 404 || !strings.Contains(b, "unknown_order") {
				t.Fatalf("%s on a prematch order: %d %s", ev, s, b)
			}
			row, _, _ := e.svc.BotOrderByID(e.userID, id)
			if row.State != before.State || row.Reason != before.Reason || row.CheckedAt != before.CheckedAt || row.Stake != before.Stake {
				t.Fatalf("order row changed: %+v", row)
			}
			for _, title := range []string{"Cashed out", titleBetLeftOpen, titleCashoutUnknown} {
				if a := e.alertRows(title); len(a) != 0 {
					t.Fatalf("%s alert: %v", title, a)
				}
			}
		})
	}
}

// The same events on the live twin are still taken (the refusal is the prematch condition alone).
func TestLateCashoutEvents_LiveLoneLegStillTaken(t *testing.T) {
	e, id := loneEnv(t, true)
	e.proto("17")
	if s, b := e.post(loneConfirmed(id)); s != 204 {
		t.Fatalf("lone leg found: %d %s", s, b)
	}
	if s, b := e.post(`{"order_id":"` + id + `","event":"cashout_open","bookmaker":"fortuna","reason":"Fortuna: no cashout taken in 15 min"}`); s != 204 {
		t.Fatalf("cashout_open on a live order: %d %s", s, b)
	}
}

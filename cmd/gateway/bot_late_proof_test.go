package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// proto13Status is tipBetIdle from a protocol-13 agent (posted after the order ended: from protocol 7 on, an agent's
// windows need a balance to take an order); proto12Status from the first protocol-12 build (bot a6d7d2c), never armed.
var (
	proto13Status = strings.Replace(tipBetIdle, `"proto":2`, `"proto":13`, 1)
	proto12Status = strings.Replace(tipBetIdle, `"proto":2`, `"proto":12`, 1)
)

// lateRig: a live agent with one order that ended outcome_unknown with both legs reported placed (the incident of
// 2026-12-06, order c55ebaf6: Tipsport confirmed, Betano here the leg pressed and not confirmed).
type lateRig struct {
	t      *testing.T
	srv    *httptest.Server
	svc    *accounts.Service
	bots   *botHub
	token  string
	userID int64
	code   string
	codeID int64
	clk    *botClock
}

func newLateRig(t *testing.T) *lateRig {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	clk := &botClock{t: time.Date(2026, 12, 6, 15, 14, 0, 0, time.UTC)}
	code, codeID := liveAgent(t, srv, svc, bots, token, clk)
	return &lateRig{t: t, srv: srv, svc: svc, bots: bots, token: token, userID: userIDOf(t, svc, token), code: code, codeID: codeID, clk: clk}
}

// unknown sends an order (live unless prematch) and ends it outcome_unknown, both legs reported placed.
func (r *lateRig) unknown(arb string, prematch bool) string {
	r.t.Helper()
	body := totalsOrder(arb)
	if prematch {
		body = strings.Replace(strings.Replace(body, `"is_live":true`, `"is_live":false`, 1), `"live":true`, `"live":false`, 1)
	}
	id := postOrderOK(r.t, r.srv, r.token, body).OrderID
	r.clk.advance(30 * time.Second)
	ev := `{"order_id":"` + id + `","event":"outcome_unknown","bookmaker":"betano","reason":"Betano placeBet: no confirmation seen within 10 s (Tipsport was placed)",` +
		`"legs":[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2,"placed":true}]}`
	if s, b := postEvent(r.t, r.srv, r.code, ev); s != 204 {
		r.t.Fatalf("outcome_unknown: %d %s", s, b)
	}
	return id
}

func (r *lateRig) proto13() {
	r.t.Helper()
	r.status(proto13Status)
}

func (r *lateRig) status(body string) {
	r.t.Helper()
	if s, b := postStatus(r.t, r.srv, r.code, body); s != 204 {
		r.t.Fatalf("status: %d %s", s, b)
	}
}

const notPlacedLegs = `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2,"placed":false}]`

func notPlacedEvent(id, legs string) string {
	return `{"order_id":"` + id + `","event":"not_placed_late","bookmaker":"betano",` +
		`"reason":"Betano: not in the bet history (3 reads over 6 min, the history reaches past the press)","legs":` + legs + `}`
}

func (r *lateRig) lateCashout(id string, leg string) (int, lateCashoutView) {
	r.t.Helper()
	s, b := request(r.t, r.srv, "GET", "/api/me/bot/orders/"+id+"/late-cashout?leg="+leg, "", "", bearer(r.code))
	var v lateCashoutView
	json.Unmarshal([]byte(b), &v)
	return s, v
}

func TestBot_NotPlacedLate(t *testing.T) {
	r := newLateRig(t)
	id := r.unknown("arb-c55e", false)
	r.clk.advance(7 * time.Minute)

	// An agent older than protocol 13 never posts it: refused (400, the agent drops it).
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 400 || !strings.Contains(b, "bad_event") {
		t.Fatalf("a protocol-2 agent: %d %s", s, b)
	}
	r.proto13()
	both := `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2,"placed":true}]`
	none := `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":false},{"bookmaker":"betano","stake":1030,"odds":2,"placed":false}]`
	for name, legs := range map[string]string{"both placed": both, "none placed": none} {
		if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, legs)); s != 400 {
			t.Fatalf("%s: %d %s", name, s, b)
		}
	}
	if s, _ := postEvent(t, r.srv, r.code, `{"order_id":"`+id+`","event":"not_placed_late"}`); s != 400 {
		t.Fatalf("no legs: %d", s)
	}
	if s, v := r.lateCashout(id, "0"); s != 200 || v.OK || v.Why == "" {
		t.Fatalf("late cashout before the proof: %d %+v", s, v)
	}

	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 204 {
		t.Fatalf("not_placed_late: %d %s", s, b)
	}
	row, _, _ := r.svc.BotOrderByID(r.userID, id)
	if row.State != "outcome_unknown" || row.CheckedAt != 0 ||
		row.Reason != "Not placed late · Betano: not in the bet history (3 reads over 6 min, the history reaches past the press)" {
		t.Fatalf("order row: %+v", row)
	}
	var stored []storedLeg
	json.Unmarshal([]byte(row.LegsJSON), &stored)
	if len(stored) != 2 || stored[0].Placed == nil || !*stored[0].Placed || stored[1].Placed == nil || *stored[1].Placed {
		t.Fatalf("stored legs: %+v", stored)
	}
	legs := ledgerOf(t, r.svc, r.userID)
	if len(legs) != 2 || legs[0].Result != "open" || legs[1].Result != "not_placed" || legs[1].ResultSource != "bot" || legs[1].Payout != nil {
		t.Fatalf("ledger: %+v", legs)
	}
	// The bankroll: one real leg, still open: a one-sided pending order.
	orders, err := r.bots.loadLedger(r.userID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("ledger orders: %+v %v", orders, err)
	}
	if e := orders[0].eval(r.clk.now().UnixMilli()); e.status != "pending" || !e.oneSided || e.reason != pendingOneSided {
		t.Fatalf("eval: %+v", e)
	}
	if st, _ := r.svc.BotSettings(r.userID); !st.Paused {
		t.Fatal("the proof lifted the pause")
	}
	// Posted again: 204, nothing changes.
	if s, _ := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 204 {
		t.Fatalf("again: %d", s)
	}
	if again, _, _ := r.svc.BotOrderByID(r.userID, id); again.Reason != row.Reason || again.State != row.State {
		t.Fatalf("changed by the repeat: %+v", again)
	}

	// The standalone cashout: allowed on the placed leg only.
	if s, v := r.lateCashout(id, "0"); s != 200 || !v.OK {
		t.Fatalf("late cashout leg 0: %d %+v", s, v)
	}
	if _, v := r.lateCashout(id, "1"); v.OK || v.Why != "the leg is not placed" {
		t.Fatalf("late cashout leg 1: %+v", v)
	}
	// The user switched the bots to Dry run: no cashout (asked before the watch and right before the press).
	setSettings(t, r.svc, r.bots, r.userID, func(st *accounts.BotSettings) { st.DryRun = true })
	if _, v := r.lateCashout(id, "0"); v.OK || v.Why != "the bots are in dry run" {
		t.Fatalf("late cashout in dry run: %+v", v)
	}
	setSettings(t, r.svc, r.bots, r.userID, func(st *accounts.BotSettings) { st.DryRun = false })
	other, _ := newBotCode(t, r.srv, r.token, "Laptop")
	if s, _ := request(t, r.srv, "GET", "/api/me/bot/orders/"+id+"/late-cashout?leg=0", "", "", bearer(other)); s != 404 {
		t.Fatalf("another agent: %d", s)
	}

	// Cashed out: the amount as the leg's result, then cashed_out_late.
	at := r.clk.now().UnixMilli()
	res := `{"results":[{"orderId":"` + id + `","leg":0,"windowId":"tipsport-1","result":"cashed_out","payout":950,"settledAt":` + itoa(at) + `}]}`
	if s, b := request(t, r.srv, "POST", "/api/me/bot/results", "", res, bearer(r.code)); s != 200 || !strings.Contains(b, `"ok"`) {
		t.Fatalf("result: %d %s", s, b)
	}
	if s, _ := r.lateCashout(id, "0"); s != 200 {
		t.Fatalf("late cashout after the result: %d", s)
	}
	ev := `{"order_id":"` + id + `","event":"cashed_out_late","bookmaker":"tipsport","reason":"Tipsport cashed out · 950 Kč of 1 000 Kč"}`
	if s, b := postEvent(t, r.srv, r.code, ev); s != 204 {
		t.Fatalf("cashed_out_late: %d %s", s, b)
	}
	row, _, _ = r.svc.BotOrderByID(r.userID, id)
	if row.State != "cashed_out" || row.CheckedAt == 0 || row.Stake != 1000 ||
		row.Reason != "Not placed late · Betano: not in the bet history (3 reads over 6 min, the history reaches past the press) · Tipsport cashed out · 950 Kč of 1 000 Kč" {
		t.Fatalf("order row after the cashout: %+v", row)
	}
	if legs := ledgerOf(t, r.svc, r.userID); legs[0].Result != "cashed_out" || legs[0].Payout == nil || *legs[0].Payout != 950 {
		t.Fatalf("ledger after the cashout: %+v", legs)
	}
	// Settled: the one real leg cashed out, 50 Kč lost.
	if orders, _ := r.bots.loadLedger(r.userID); orders[0].eval(r.clk.now().UnixMilli()).status != "settled" ||
		orders[0].eval(r.clk.now().UnixMilli()).profit == nil || *orders[0].eval(r.clk.now().UnixMilli()).profit != -50 {
		t.Fatalf("not settled: %+v", orders[0].eval(r.clk.now().UnixMilli()))
	}
	if s, _ := postEvent(t, r.srv, r.code, ev); s != 204 {
		t.Fatalf("cashed_out_late again: %d", s)
	}
	if _, v := r.lateCashout(id, "0"); v.OK {
		t.Fatalf("late cashout after the end: %+v", v)
	}
}

// Only a live order that ended outcome_unknown; never once the owner checked it or set a leg; a cashout never once the
// owner set a leg meanwhile; cashout_open adds the agent's reason.
func TestBot_NotPlacedLateNeverOverridesTheOwner(t *testing.T) {
	r := newLateRig(t)
	setSettings(t, r.svc, r.bots, r.userID, func(st *accounts.BotSettings) { st.PauseOnUnknown = false })
	prematch := r.unknown("arb-prematch", true)
	checked := r.unknown("arb-checked", false)
	manual := r.unknown("arb-manual", false)
	later := r.unknown("arb-later", false)
	open := r.unknown("arb-open", false)
	r.proto13()
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(prematch, notPlacedLegs)); s != 400 {
		t.Fatalf("a prematch order: %d %s", s, b)
	}
	if _, err := r.svc.MarkBotOrderChecked(r.userID, checked, r.clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if s, _ := postEvent(t, r.srv, r.code, notPlacedEvent(checked, notPlacedLegs)); s != 404 {
		t.Fatalf("an order the owner checked: %d", s)
	}
	if _, err := r.svc.SetBotLedgerResult(r.userID, manual, 1, "not_placed", nil, nil, "manual", r.clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if s, _ := postEvent(t, r.srv, r.code, notPlacedEvent(manual, notPlacedLegs)); s != 404 {
		t.Fatalf("a leg the owner set: %d", s)
	}
	for id, want := range map[string]string{prematch: "", checked: "", manual: ""} {
		if row, _, _ := r.svc.BotOrderByID(r.userID, id); strings.HasPrefix(row.Reason, reasonNotPlacedLate) != (want != "") {
			t.Fatalf("%s changed: %+v", id, row)
		}
	}

	// Proven, then the owner sets the placed leg by hand: the cashout is no longer allowed, its end refused.
	if s, _ := postEvent(t, r.srv, r.code, notPlacedEvent(later, notPlacedLegs)); s != 204 {
		t.Fatalf("later: %d", s)
	}
	pay := 900.0
	if _, err := r.svc.SetBotLedgerResult(r.userID, later, 0, "cashed_out", &pay, nil, "manual", r.clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, v := r.lateCashout(later, "0"); v.OK || v.Why != "a leg was set by hand" {
		t.Fatalf("after a manual result: %+v", v)
	}
	if _, err := r.svc.MarkBotOrderChecked(r.userID, later, r.clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, v := r.lateCashout(later, "0"); v.OK || v.Why != "the order was checked" {
		t.Fatalf("after the check: %+v", v)
	}
	if s, _ := postEvent(t, r.srv, r.code, `{"order_id":"`+later+`","event":"cashed_out_late","reason":"x"}`); s != 404 {
		t.Fatalf("cashed_out_late on a checked order: %d", s)
	}

	// None taken: the reason gets the agent's, the order stays outcome unknown.
	if s, _ := postEvent(t, r.srv, r.code, notPlacedEvent(open, notPlacedLegs)); s != 204 {
		t.Fatalf("open: %d", s)
	}
	ev := `{"order_id":"` + open + `","event":"cashout_open","bookmaker":"tipsport","reason":"Tipsport placed alone: no cashout taken in 15 min, the bet stays open"}`
	for i := 0; i < 2; i++ { // the repeat changes nothing
		if s, b := postEvent(t, r.srv, r.code, ev); s != 204 {
			t.Fatalf("cashout_open: %d %s", s, b)
		}
	}
	row, _, _ := r.svc.BotOrderByID(r.userID, open)
	if row.State != "outcome_unknown" || row.CheckedAt != 0 || !strings.HasSuffix(row.Reason, " · Tipsport placed alone: no cashout taken in 15 min, the bet stays open") ||
		strings.Count(row.Reason, "placed alone") != 1 {
		t.Fatalf("after cashout_open: %+v", row)
	}
}

// The app's side: "Outcome unknown" resolved into "One leg placed" (botEvent outcome_unknown with the new reason, a bot
// notice); a cashout_open raises "Bet left open"; cashed_out_late resolves the order's attention alerts and raises
// "Cashed out". Telegram gets them in Czech.
func TestBotAlerts_NotPlacedLate(t *testing.T) {
	r := newAlertRig(t)
	r.live()
	setSettings(t, r.svc, r.b, r.uid, func(st *accounts.BotSettings) { st.PauseOnUnknown = false }) // two orders in a row
	r.link()
	r.agentWithWindows()
	legs := []finalLeg{{Bookmaker: "tipsport", Stake: 100, Odds: 2.1, Placed: true}, {Bookmaker: "betano", Stake: 102, Odds: 2.05, Placed: true}}
	one := []finalLeg{legs[0], {Bookmaker: "betano", Stake: 102, Odds: 2.05, Placed: false}}
	end := func(arb string) string {
		res, err := r.b.submit(r.uid, botOrderIn{ArbKey: arb, Match: "Slavia – Sparta", IsLive: true, Legs: []botLeg{
			{Bookmaker: "tipsport", SourceID: "s1", Odds: 2.1, Stake: 100}, {Bookmaker: "betano", SourceID: "s2", Odds: 2.05, Stake: 102}}})
		if err != nil || res.State != "sent" {
			t.Fatalf("order: %+v %v", res, err)
		}
		id := res.OrderID
		r.event(id, "accepted", "", "")
		if err := r.b.event(r.uid, r.code.ID, botEventIn{OrderID: id, Event: "outcome_unknown", Reason: "Betano placeBet: no confirmation", Legs: legs}, ""); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := end("arb-1")
	id2 := end("arb-2") // both sent before the protocol-13 status (from protocol 7 on a window needs its balance)
	r.alerts()
	// Older than protocol 13: refused.
	if err := r.b.notPlacedLate(r.uid, r.code.ID, botEventIn{OrderID: id, Event: eventNotPlacedLate, Legs: one}); err != errOldAgent {
		t.Fatalf("a protocol-2 agent: %v", err)
	}
	if !r.b.setStatus(r.uid, r.code.ID, statusOf(botStatusIn{Proto: 13, Windows: []botWindow{alertWin("tipsport", 1, "idle", "bot", ""), alertWin("betano", 1, "idle", "bot", "")}})) {
		t.Fatal("status")
	}
	appMessages(r.app)
	if err := r.b.notPlacedLate(r.uid, r.code.ID, botEventIn{OrderID: id, Event: eventNotPlacedLate, Bookmaker: "betano", Reason: "Betano: not in the bet history", Legs: one}); err != nil {
		t.Fatal(err)
	}
	events, alerts, bot := appMessages(r.app)
	if len(events) != 1 || events[0].Event != "outcome_unknown" || events[0].Reason != "Not placed late · Betano: not in the bet history" || bot == 0 {
		t.Fatalf("botEvents: %+v (bot %d)", events, bot)
	}
	var resolved bool
	var oneLeg botAlert
	for _, a := range alerts {
		resolved = resolved || (a.Title == titleOutcomeUnknown && a.ResolvedAt > 0)
		if a.Title == titleOneLegPlaced {
			oneLeg = a
		}
	}
	if !resolved || oneLeg.OrderID != id || oneLeg.Severity != severityAttention || oneLeg.ResolvedAt != 0 ||
		!strings.HasSuffix(oneLeg.Detail, "Not placed late · Betano: not in the bet history · "+hintLateCashout) {
		t.Fatalf("alerts: %+v", alerts)
	}
	if err := r.b.lateCashoutEnd(r.uid, r.code.ID, botEventIn{OrderID: id, Event: eventCashoutOpen, Bookmaker: "tipsport", Reason: "Tipsport placed alone: no cashout taken in 15 min, the bet stays open"}); err != nil {
		t.Fatal(err)
	}
	if _, alerts, _ = appMessages(r.app); len(alerts) != 1 || alerts[0].Title != titleBetLeftOpen || alerts[0].Severity != severityAttention {
		t.Fatalf("cashout_open alerts: %+v", alerts)
	}
	// Pressed, not confirmed: its own alert, never "Bet left open"; the order stays outcome unknown.
	unk := botEventIn{OrderID: id, Event: eventCashoutUnknown, Bookmaker: "tipsport", Reason: "Tipsport cashout pressed: cashout not confirmed · check Tipsport"}
	if err := r.b.lateCashoutEnd(r.uid, r.code.ID, unk); err != nil {
		t.Fatal(err)
	}
	if ev, alerts, _ := appMessages(r.app); len(alerts) != 1 || alerts[0].Title != titleCashoutUnknown || len(ev) != 1 || ev[0].Event != "outcome_unknown" ||
		!strings.HasSuffix(ev[0].Reason, " · Tipsport cashout pressed: cashout not confirmed · check Tipsport") {
		t.Fatalf("cashout_unknown: %+v %+v", ev, alerts)
	}
	if err := r.b.lateCashoutEnd(r.uid, r.code.ID, unk); err != nil { // posted again: nothing new
		t.Fatal(err)
	}
	if ev, alerts, _ := appMessages(r.app); len(alerts) != 0 || len(ev) != 0 {
		t.Fatalf("cashout_unknown again: %+v %+v", ev, alerts)
	}

	if err := r.b.notPlacedLate(r.uid, r.code.ID, botEventIn{OrderID: id2, Event: eventNotPlacedLate, Reason: "Betano: not in the bet history", Legs: one}); err != nil {
		t.Fatal(err)
	}
	appMessages(r.app)
	if err := r.b.lateCashoutEnd(r.uid, r.code.ID, botEventIn{OrderID: id2, Event: eventCashedOutLate, Bookmaker: "tipsport", Reason: "Tipsport cashed out · 95 Kč of 100 Kč"}); err != nil {
		t.Fatal(err)
	}
	events, alerts, _ = appMessages(r.app)
	if len(events) != 1 || events[0].Event != "cashed_out" {
		t.Fatalf("cashed_out_late botEvents: %+v", events)
	}
	var oneLegResolved, cashed bool
	for _, a := range alerts {
		oneLegResolved = oneLegResolved || (a.Title == titleOneLegPlaced && a.OrderID == id2 && a.ResolvedAt > 0)
		cashed = cashed || (a.Title == "Cashed out" && a.OrderID == id2)
	}
	if !oneLegResolved || !cashed {
		t.Fatalf("cashed_out_late alerts: %+v", alerts)
	}
	// Telegram: Czech titles.
	var texts []string
	for _, j := range r.out.take() {
		texts = append(texts, j.Text)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"Vsazena jen jedna strana", "Sázka zůstala otevřená", "dodatečně ověřeno: nevsazeno"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("telegram has no %q:\n%s", want, joined)
		}
	}
}

// appMessages drains the app socket: its botEvents, alerts and how many {"type":"bot"} notices.
func appMessages(app *Client) ([]botEventMsg, []botAlert, int) {
	var events []botEventMsg
	var alerts []botAlert
	bot := 0
	for {
		select {
		case b := <-app.send:
			var m struct {
				Type  string   `json:"type"`
				Alert botAlert `json:"alert"`
			}
			json.Unmarshal(b, &m)
			switch m.Type {
			case "botEvent":
				var e botEventMsg
				json.Unmarshal(b, &e)
				events = append(events, e)
			case "alert":
				alerts = append(alerts, m.Alert)
			case "bot":
				bot++
			}
		default:
			return events, alerts, bot
		}
	}
}

// TestBot_LateProof_Proto12Refused: the first protocol-12 build (bot a6d7d2c, holes in its proof) reports the same
// protocol as later 12s: the gateway takes the late proof, the standalone cashout's ends and the late-cashout check only
// from protocol 13, so deploying the gateway can never arm it.
func TestBot_LateProof_Proto12Refused(t *testing.T) {
	r := newLateRig(t)
	id := r.unknown("arb-p12", false)
	r.clk.advance(7 * time.Minute)
	r.status(proto12Status)
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 400 || !strings.Contains(b, "bad_event") {
		t.Fatalf("not_placed_late from protocol 12: %d %s", s, b)
	}
	for _, ev := range []string{eventCashedOutLate, eventCashoutOpen, eventCashoutUnknown} {
		if s, b := postEvent(t, r.srv, r.code, `{"order_id":"`+id+`","event":"`+ev+`","bookmaker":"tipsport","reason":"x"}`); s != 400 {
			t.Fatalf("%s from protocol 12: %d %s", ev, s, b)
		}
	}
	if s, v := r.lateCashout(id, "0"); s != 200 || v.OK {
		t.Fatalf("late cashout from protocol 12: %d %+v", s, v)
	}
	// The same agent at protocol 13: the proof is taken and the cashout allowed.
	r.proto13()
	if s, b := postEvent(t, r.srv, r.code, notPlacedEvent(id, notPlacedLegs)); s != 204 {
		t.Fatalf("not_placed_late from protocol 13: %d %s", s, b)
	}
	if s, v := r.lateCashout(id, "0"); s != 200 || !v.OK {
		t.Fatalf("late cashout from protocol 13: %d %+v", s, v)
	}
	// Back to protocol 12 (the old build restarted): the check refuses again, before the press.
	r.status(proto12Status)
	if _, v := r.lateCashout(id, "0"); v.OK || v.Why != "the agent is older than protocol 13" {
		t.Fatalf("late cashout after a downgrade: %+v", v)
	}
}

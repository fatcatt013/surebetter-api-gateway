package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The incident of 2026-12-01 (order a41269c3): Tipsport placed and confirmed, Betano (here: the second leg) pressed and
// not confirmed in time; the agent then finds its ticket in the bet history and posts confirmed_late.
func TestBot_ConfirmedLate(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	userID := userIDOf(t, svc, token)
	clk := &botClock{t: time.Date(2026, 12, 1, 12, 17, 0, 0, time.UTC)}
	code, codeID := liveAgent(t, srv, svc, bots, token, clk)
	id := postOrderOK(t, srv, token, totalsOrder("arb-late")).OrderID
	clk.advance(60 * time.Second)
	unknown := `{"order_id":"` + id + `","event":"outcome_unknown","bookmaker":"betano","reason":"Betano placeBet: no confirmation seen within 10–30 s (Tipsport was placed)",` +
		`"legs":[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2,"placed":true}]}`
	if s, b := postEvent(t, srv, code, unknown); s != 204 {
		t.Fatalf("outcome_unknown: %d %s", s, b)
	}
	st, err := svc.BotSettings(userID)
	if err != nil || !st.Paused {
		t.Fatalf("paused after the outcome unknown: %+v %v", st, err)
	}
	endedAt := clk.now().UnixMilli()
	clk.advance(2 * time.Minute)

	late := func(legs string) string {
		return `{"order_id":"` + id + `","event":"confirmed_late","bookmaker":"betano","reason":"Betano: found in the bet history (1 030 Kč at 2.10)",` +
			`"legs":` + legs + `}`
	}
	notAll := `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":false},{"bookmaker":"betano","stake":1030,"odds":2.1,"placed":true}]`
	if s, b := postEvent(t, srv, code, late(notAll)); s != 400 || !strings.Contains(b, "bad_event") {
		t.Fatalf("a leg still not placed: %d %s", s, b)
	}
	if s, b := postEvent(t, srv, code, `{"order_id":"`+id+`","event":"confirmed_late"}`); s != 400 {
		t.Fatalf("no legs: %d %s", s, b)
	}
	other, _ := newBotCode(t, srv, token, "Laptop")
	good := late(`[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2.1,"placed":true,"ticket_id":"F-77"}]`)
	if s, b := postEvent(t, srv, other, good); s != 404 {
		t.Fatalf("another agent: %d %s", s, b)
	}
	if row, _, _ := svc.BotOrderByID(userID, id); row.State != "outcome_unknown" {
		t.Fatalf("refused posts changed the order: %+v", row)
	}

	if s, b := postEvent(t, srv, code, good); s != 204 {
		t.Fatalf("confirmed_late: %d %s", s, b)
	}
	row, found, err := svc.BotOrderByID(userID, id)
	if err != nil || !found || row.State != "placed" || row.CheckedAt != clk.now().UnixMilli() || row.EndedAt != endedAt || row.Stake != 2030 ||
		row.Reason != "Confirmed late · Betano: found in the bet history (1 030 Kč at 2.10)" {
		t.Fatalf("order row: %+v %v", row, err)
	}
	var stored []storedLeg
	json.Unmarshal([]byte(row.LegsJSON), &stored)
	if len(stored) != 2 || stored[1].Odds != 2.1 || stored[1].TicketID != "F-77" || stored[1].Placed == nil || !*stored[1].Placed {
		t.Fatalf("stored legs: %+v", stored)
	}
	legs := ledgerOf(t, svc, userID)
	if len(legs) != 2 || legs[1].Odds != 2.1 || legs[1].Stake != 1030 || legs[1].TicketID != "F-77" || legs[1].PlacedAt != endedAt ||
		legs[1].Result != "open" || legs[0].Odds != 2.05 {
		t.Fatalf("ledger: %+v", legs)
	}
	// The booking applies: two real legs on a market that cannot push, the order no longer needs a check.
	orders, err := bots.loadLedger(userID)
	if err != nil || len(orders) != 1 || orders[0].check {
		t.Fatalf("ledger order: %+v %v", orders, err)
	}
	if e := orders[0].eval(clk.now().UnixMilli()); e.status != "booked" || e.booked == nil {
		t.Fatalf("eval: %+v", e)
	}
	// The pause stays: the owner resumes.
	if st, _ := svc.BotSettings(userID); !st.Paused {
		t.Fatal("the late confirmation lifted the pause")
	}
	// Checked: the agent's needs-check windows clear when it re-reads its checked orders.
	ids, err := svc.CheckedBotOrderIDs(userID, codeID, 0)
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("checked ids: %v %v", ids, err)
	}
	// Posted again (a lost answer): 204, nothing changes.
	clk.advance(time.Minute)
	if s, b := postEvent(t, srv, code, good); s != 204 {
		t.Fatalf("again: %d %s", s, b)
	}
	if again, _, _ := svc.BotOrderByID(userID, id); again.CheckedAt != row.CheckedAt || again.Reason != row.Reason {
		t.Fatalf("changed by the repeat: %+v", again)
	}
}

func TestBot_ConfirmedLateOnlyForAnOutcomeUnknownLiveOrder(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	clk := &botClock{t: time.Date(2026, 12, 1, 12, 17, 0, 0, time.UTC)}
	code, _ := liveAgent(t, srv, svc, bots, token, clk)
	legs := `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2,"placed":true}]`
	id := postOrderOK(t, srv, token, totalsOrder("arb-placed")).OrderID
	late := `{"order_id":"` + id + `","event":"confirmed_late","legs":` + legs + `}`
	if s, _ := postEvent(t, srv, code, late); s != 404 {
		t.Fatalf("a running order: %d", s)
	}
	if s, b := postEvent(t, srv, code, `{"order_id":"`+id+`","event":"placed","legs":`+legs+`}`); s != 204 {
		t.Fatalf("placed: %d %s", s, b)
	}
	if s, _ := postEvent(t, srv, code, late); s != 404 {
		t.Fatalf("a placed order: %d", s)
	}
	if s, _ := postEvent(t, srv, code, `{"order_id":"nope","event":"confirmed_late","legs":`+legs+`}`); s != 404 {
		t.Fatalf("an unknown order: %d", s)
	}
}

// The owner's decision stands: an order they marked Checked, or a leg they set (not placed), is never confirmed late;
// a ticket id another leg holds is refused.
func TestBot_ConfirmedLateNeverOverridesTheOwner(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	userID := userIDOf(t, svc, token)
	clk := &botClock{t: time.Date(2026, 12, 1, 12, 17, 0, 0, time.UTC)}
	code, _ := liveAgent(t, srv, svc, bots, token, clk)
	setSettings(t, svc, bots, userID, func(st *accounts.BotSettings) { st.PauseOnUnknown = false }) // several orders in a row
	legs := func(ticket string) string {
		return `[{"bookmaker":"tipsport","stake":1000,"odds":2.05,"placed":true},{"bookmaker":"betano","stake":1030,"odds":2.1,"placed":true` + ticket + `}]`
	}
	unknownOrder := func(arb string) string {
		t.Helper()
		id := postOrderOK(t, srv, token, totalsOrder(arb)).OrderID
		if s, b := postEvent(t, srv, code, `{"order_id":"`+id+`","event":"outcome_unknown","legs":`+legs("")+`}`); s != 204 {
			t.Fatalf("outcome_unknown: %d %s", s, b)
		}
		return id
	}
	late := func(id, ticket string) int {
		t.Helper()
		s, _ := postEvent(t, srv, code, `{"order_id":"`+id+`","event":"confirmed_late","reason":"x","legs":`+legs(ticket)+`}`)
		return s
	}

	checked := unknownOrder("arb-checked")
	if _, err := svc.MarkBotOrderChecked(userID, checked, clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if s := late(checked, ""); s != 404 {
		t.Fatalf("an order the owner checked: %d", s)
	}
	manual := unknownOrder("arb-manual")
	if _, err := svc.SetBotLedgerResult(userID, manual, 1, "not_placed", nil, nil, "manual", clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if s := late(manual, ""); s != 404 {
		t.Fatalf("a leg the owner set not placed: %d", s)
	}
	first := unknownOrder("arb-first")
	if s := late(first, `,"ticket_id":"F-1"`); s != 204 {
		t.Fatalf("first: %d", s)
	}
	second := unknownOrder("arb-second")
	if s := late(second, `,"ticket_id":"F-1"`); s != 400 {
		t.Fatalf("another leg's ticket id: %d", s)
	}
	for id, want := range map[string]string{checked: "outcome_unknown", manual: "outcome_unknown", first: "placed", second: "outcome_unknown"} {
		if row, _, _ := svc.BotOrderByID(userID, id); row.State != want {
			t.Fatalf("%s: %s, want %s", id, row.State, want)
		}
	}
}

// The app's side: the "Outcome unknown" alert resolved, a "Placed" alert, botEvent placed with the reason, a bot notice.
func TestBotAlerts_ConfirmedLateResolvesOutcomeUnknown(t *testing.T) {
	r := newAlertRig(t)
	r.live()
	r.agentWithWindows()
	id := r.order("arb-1")
	r.event(id, "accepted", "", "")
	legs := []finalLeg{{Bookmaker: "tipsport", Stake: 100, Odds: 2.1, Placed: true}, {Bookmaker: "betano", Stake: 102, Odds: 2.05, Placed: true}}
	if err := r.b.event(r.uid, r.code.ID, botEventIn{OrderID: id, Event: "outcome_unknown", Reason: "Betano placeBet: no confirmation", Legs: legs}, ""); err != nil {
		t.Fatal(err)
	}
	if got := r.alerts(); len(got) != 1 || got[0].Title != titleOutcomeUnknown {
		t.Fatalf("outcome unknown alert: %+v", got)
	}
	r.clk.t = r.clk.t.Add(2 * time.Minute)
	if err := r.b.confirmLate(r.uid, r.code.ID, botEventIn{OrderID: id, Event: eventConfirmedLate, Bookmaker: "betano", Reason: "Betano: found in the bet history", Legs: legs}); err != nil {
		t.Fatal(err)
	}
	var events []botEventMsg
	var alerts []botAlert
	bot := 0
	for {
		select {
		case b := <-r.app.send:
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
			continue
		default:
		}
		break
	}
	if len(events) != 1 || events[0].Event != "placed" || events[0].OrderID != id || events[0].ArbKey != "arb-1" || events[0].Bookmaker != "betano" ||
		events[0].Reason != "Confirmed late · Betano: found in the bet history" {
		t.Fatalf("botEvents: %+v", events)
	}
	if bot == 0 {
		t.Fatal("no bot notice")
	}
	var resolved, placed bool
	for _, a := range alerts {
		resolved = resolved || (a.Title == titleOutcomeUnknown && a.ResolvedAt > 0)
		placed = placed || (a.Title == "Placed" && a.OrderID == id)
	}
	if !resolved || !placed {
		t.Fatalf("alerts: %+v", alerts)
	}
	st := r.b.settingsLocked(r.uid)
	if !st.Paused {
		t.Fatal("the pause was lifted")
	}
}

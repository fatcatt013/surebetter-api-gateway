package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
	"github.com/surebetter/api-gateway/internal/arbfilter"
)

// A leg's expected end: the start (else the placing) plus the sport's typical length, never before the placing.
func TestLegExpectedEnd(t *testing.T) {
	const m = int64(60_000)
	start, placed := int64(1_000_000_000), int64(900_000_000)
	cases := []struct {
		sport    string
		start    int64
		placedAt int64
		want     int64
	}{
		{"football", start, placed, start + 115*m},
		{"ice-hockey", start, placed, start + 150*m},
		{"basketball", start, placed, start + 140*m},
		{"tennis", start, placed, start + 180*m},
		{"table-tennis", start, placed, start + 60*m},
		{"volleyball", start, placed, start + 120*m},
		{"handball", start, placed, start + 100*m},
		{"american-football", start, placed, start + 210*m},
		{"esports", start, placed, start + 120*m},
		{"darts", start, placed, start + 180*m},           // not listed: 180
		{"", 0, placed, placed + 180*m},                   // no sport, no start: from the placing
		{"football", 0, placed, placed + 115*m},           // no start
		{"football", start, start + 200*m, start + 200*m}, // placed late in a live match: never before the placing
	}
	for _, c := range cases {
		if got := legExpectedEnd(orderInfo{Sport: c.sport, StartTime: c.start}, c.placedAt); got != c.want {
			t.Errorf("legExpectedEnd(%q, start %d, placed %d) = %d, want %d", c.sport, c.start, c.placedAt, got, c.want)
		}
	}
}

// Overdue counts 24 h from the match's expected end: a prematch leg placed two days before its match is not overdue,
// one whose match ended 25 h ago is.
func TestLedgerOrderEval_OverdueFromTheMatch(t *testing.T) {
	const h = int64(3600000)
	now := 1000 * h
	a := lleg("o", 0, "tipsport", 2.1, 100, now-30*h)
	b := lleg("o", 1, "betano", 2.05, 102, now-30*h)
	ahead := &ledgerOrder{row: accounts.BotOrderRow{State: "placed"}, info: orderInfo{Sport: "football", StartTime: now + 18*h},
		stored: make([]storedLeg, 2), legs: []accounts.BotLedgerLeg{a, b}}
	if e := ahead.eval(now); e.status != "booked" || e.pending {
		t.Fatalf("match ahead: %s %v %s", e.status, e.pending, e.reason)
	}
	past := &ledgerOrder{row: accounts.BotOrderRow{State: "placed"}, info: orderInfo{Sport: "football", StartTime: now - 27*h},
		stored: make([]storedLeg, 2), legs: []accounts.BotLedgerLeg{a, b}}
	if e := past.eval(now); e.status != "pending" || e.reason != pendingOverdue {
		t.Fatalf("match ended 25 h ago: %s %s", e.status, e.reason)
	}
	recent := &ledgerOrder{row: accounts.BotOrderRow{State: "placed"}, info: orderInfo{Sport: "football", StartTime: now - 25*h},
		stored: make([]storedLeg, 2), legs: []accounts.BotLedgerLeg{a, b}}
	if e := recent.eval(now); e.status != "booked" {
		t.Fatalf("match ended 23 h ago: %s %s", e.status, e.reason)
	}
}

func TestStartTimeOf(t *testing.T) {
	for raw, want := range map[string]int64{"": 0, "null": 0, "0": 0, "-5": 0, "1.5": 0, `"1795710000000"`: 0, "1e15": 0,
		"1795710000000": 1795710000000, "1.79571e12": 1795710000000} {
		if got := startTimeOf(json.RawMessage(raw)); got != want {
			t.Errorf("startTimeOf(%s) = %d, want %d", raw, got, want)
		}
	}
}

func TestTicketIDOf(t *testing.T) {
	long := strings.Repeat("x", 64)
	for in, want := range map[string]string{"": "", "123:456": "123:456", long: long, long + "y": "", "a\nb": "", "a\x00": "", "ID 12": "ID 12"} {
		if got := ticketIDOf(in); got != want {
			t.Errorf("ticketIDOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// The app's start_time goes into the order's info and the agent's order message; a bad one is dropped, never refused.
// Auto mode takes the arb's start.
func TestBot_OrderStartTime(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	userID := userIDOf(t, svc, token)
	code, _ := newBotCode(t, srv, token, "PC")
	bot := dialBot(t, srv, code)
	waitBot(t, bots, userID, true)
	if s, b := postStatus(t, srv, code, tipBetIdle); s != 200 {
		t.Fatalf("status: %d %s", s, b)
	}
	body := strings.TrimSuffix(totalsOrder("arb-st"), "}") + `,"start_time":1795710000000}`
	sent := postOrderOK(t, srv, token, body)
	o := readOrderJSON(t, bot)
	if o["start_time"] != float64(1795710000000) {
		t.Fatalf("agent message start_time: %v", o["start_time"])
	}
	row, found, err := svc.BotOrderByID(userID, sent.OrderID)
	if err != nil || !found || !strings.Contains(row.InfoJSON, `"startTime":1795710000000`) {
		t.Fatalf("info_json: %+v %v", row, err)
	}
	var bad botOrderIn
	if err := json.Unmarshal([]byte(strings.TrimSuffix(totalsOrder("arb-st2"), "}")+`,"start_time":"soon"}`), &bad); err != nil {
		t.Fatal(err)
	}
	if info := infoOf(bad); info.StartTime != 0 {
		t.Fatalf("a bad start_time kept: %d", info.StartTime)
	}
	if m, _ := json.Marshal(botOrderMsg{}); strings.Contains(string(m), "start_time") {
		t.Fatalf("an unknown start went out: %s", m)
	}

	in := autoOrderIn(ArbOpportunity{EventID: "e", MarketType: "TOTAL_GOALS", Sport: "football", StartTime: 1795720000000},
		arbfilter.Arb{}, nil, autoSettings{Bankroll: &botBankroll{Mode: "maxleg", MaxLeg: 500}})
	if startTimeOf(in.StartTime) != 1795720000000 {
		t.Fatalf("auto start_time: %s", in.StartTime)
	}
}

func TestBot_ResultsOpenAndPost(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	userID := userIDOf(t, svc, token)
	clk := &botClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	code, _ := liveAgent(t, srv, svc, bots, token, clk)
	start := clk.now().Add(-time.Hour).UnixMilli()
	body := strings.TrimSuffix(totalsOrder("arb-r"), "}") + `,"start_time":` + strconv.FormatInt(start, 10) + `}`
	id := postOrderOK(t, srv, token, body).OrderID
	clk.advance(30 * time.Second)
	placedAt := clk.now().UnixMilli()
	placed := `{"order_id":"` + id + `","event":"placed","legs":[{"bookmaker":"tipsport","stake":1000,"odds":2.08,"placed":true,"ticket_id":"T-1"},` +
		`{"bookmaker":"betano","stake":1040,"odds":0,"placed":true,"ticket_id":"` + strings.Repeat("9", 65) + `"}]}`
	if s, b := postEvent(t, srv, code, placed); s != 204 {
		t.Fatalf("placed: %d %s", s, b)
	}
	legs := ledgerOf(t, svc, userID)
	if len(legs) != 2 || legs[0].TicketID != "T-1" || legs[1].TicketID != "" {
		t.Fatalf("ticket ids on the ledger: %+v", legs)
	}

	// The open legs of this agent.
	s, raw := request(t, srv, "GET", "/api/me/bot/results/open", "", "", bearer(code))
	if s != 200 {
		t.Fatalf("open: %d %s", s, raw)
	}
	var open struct{ Legs []openLegView }
	json.Unmarshal([]byte(raw), &open)
	if len(open.Legs) != 2 {
		t.Fatalf("open legs: %s", raw)
	}
	l0 := open.Legs[0]
	if l0.OrderID != id || l0.Leg != 0 || l0.WindowID != "tipsport-1" || l0.Bookmaker != "tipsport" || l0.Odds != 2.08 || l0.Stake != 1000 ||
		l0.PlacedAt != placedAt || l0.TicketID == nil || *l0.TicketID != "T-1" || !l0.Live || l0.Sport != "football" || l0.StartTime != start ||
		l0.ExpectedEnd != start+115*60_000 || l0.Voidable || l0.MarketType != "TOTAL_CORNERS" {
		t.Fatalf("open leg 0: %+v", l0)
	}
	if open.Legs[1].TicketID != nil {
		t.Fatalf("leg 1 ticket: %v", *open.Legs[1].TicketID)
	}
	if s, _ := request(t, srv, "GET", "/api/me/bot/results/open", token, "", nil); s != 403 {
		t.Fatalf("a session on the agent's route: %d", s)
	}
	other, _ := newBotCode(t, srv, token, "Laptop")
	if s, raw := request(t, srv, "GET", "/api/me/bot/results/open", "", "", bearer(other)); s != 200 || !strings.Contains(raw, `"legs":[]`) {
		t.Fatalf("another agent's list: %d %s", s, raw)
	}

	post := func(c, body string) (int, []resultStatus) {
		t.Helper()
		s, raw := request(t, srv, "POST", "/api/me/bot/results", "", body, bearer(c))
		var out struct{ Results []resultStatus }
		json.Unmarshal([]byte(raw), &out)
		return s, out.Results
	}
	settledAt := clk.now().UnixMilli()
	item := func(leg int, window, result string, payout float64, extra string) string {
		return `{"orderId":"` + id + `","leg":` + strconv.Itoa(leg) + `,"windowId":"` + window + `","result":"` + result + `","payout":` +
			strconv.FormatFloat(payout, 'f', -1, 64) + `,"settledAt":` + strconv.FormatInt(settledAt, 10) + extra + `}`
	}
	statuses := func(rs []resultStatus) string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Status)
		}
		return strings.Join(out, ",")
	}

	// Validation: bad items answered one by one.
	s, rs := post(code, `{"results":[`+strings.Join([]string{
		item(0, "tipsport-1", "won", 2000, ""),           // payout far from 2080
		item(0, "tipsport-1", "half_won", 1540, ""),      // half on a market that cannot push
		item(0, "tipsport-1", "open", 0, ""),             // not a result
		item(0, "tipsport-1", "cashed_out", 2100, ""),    // more than the win (2080)
		item(0, "tipsport-1", "won", -1, ""),             // negative
		item(0, "tipsport-2", "won", 2080, ""),           // another window
		item(1, "betano-1", "lost", 0, `,"settledAt":0`), // no time (the later key wins in Go's decoder)
		`{"orderId":"nope","leg":0,"windowId":"tipsport-1","result":"won","payout":1,"settledAt":1}`,
	}, ",")+`]}`)
	if s != 200 || statuses(rs) != "bad_result,bad_result,bad_result,bad_result,bad_result,not_found,bad_result,not_found" {
		t.Fatalf("validation: %d %v", s, rs)
	}
	if s, rs := post(other, `{"results":[`+item(0, "tipsport-1", "won", 2080, "")+`]}`); s != 200 || statuses(rs) != "not_found" {
		t.Fatalf("another agent: %d %v", s, rs)
	}

	// A ticket id: another than the leg's own, or one another leg holds, is refused.
	if _, rs := post(code, `{"results":[`+item(0, "tipsport-1", "won", 2080, `,"ticketId":"OTHER"`)+`,`+item(1, "betano-1", "lost", 0, `,"ticketId":"T-1"`)+`]}`); statuses(rs) != "bad_result,bad_result" {
		t.Fatalf("ticket ids: %v", rs)
	}
	// Stored: won within the 1 Kč slack (as reported), lost with a ticket id for a leg that has none.
	s, rs = post(code, `{"results":[`+item(0, "tipsport-1", "won", 2079.5, `,"ticketId":"T-1"`)+`,`+item(1, "betano-1", "lost", 0, `,"ticketId":"B-7"`)+`]}`)
	if s != 200 || statuses(rs) != "ok,ok" {
		t.Fatalf("store: %d %v", s, rs)
	}
	legs = ledgerOf(t, svc, userID)
	if legs[0].Result != "won" || *legs[0].Payout != 2079.5 || *legs[0].SettledAt != settledAt || legs[0].ResultSource != "bot" ||
		legs[0].TicketID != "T-1" || legs[1].Result != "lost" || *legs[1].Payout != 0 || legs[1].TicketID != "B-7" {
		t.Fatalf("stored: %+v", legs)
	}
	// The same again: same; a re-settlement: ok.
	if _, rs := post(code, `{"results":[`+item(0, "tipsport-1", "won", 2079.5, "")+`]}`); statuses(rs) != "same" {
		t.Fatalf("again: %v", rs)
	}
	if _, rs := post(code, `{"results":[`+item(0, "tipsport-1", "cashed_out", 900, "")+`]}`); statuses(rs) != "ok" {
		t.Fatalf("re-settled: %v", rs)
	}
	// Settled legs are no longer open.
	if _, raw := request(t, srv, "GET", "/api/me/bot/results/open", "", "", bearer(code)); !strings.Contains(raw, `"legs":[]`) {
		t.Fatalf("open after results: %s", raw)
	}
	// The owner's result wins: manual is never changed.
	if s, b := request(t, srv, "PUT", "/api/me/bot/bankroll/orders/"+id+"/legs/1", token, `{"result":"void"}`, nil); s != 204 {
		t.Fatalf("manual: %d %s", s, b)
	}
	if _, rs := post(code, `{"results":[`+item(1, "betano-1", "lost", 0, "")+`]}`); statuses(rs) != "manual" {
		t.Fatalf("over manual: %v", rs)
	}
	if l := ledgerOf(t, svc, userID)[1]; l.Result != "void" || l.ResultSource != "manual" {
		t.Fatalf("manual changed: %+v", l)
	}
	// Reset to Open by the owner: open again, and the agent may report it.
	if s, _ := request(t, srv, "PUT", "/api/me/bot/bankroll/orders/"+id+"/legs/1", token, `{"result":"open"}`, nil); s != 204 {
		t.Fatal("reset")
	}
	if _, rs := post(code, `{"results":[`+item(1, "betano-1", "lost", 0, "")+`]}`); statuses(rs) != "ok" {
		t.Fatalf("after a reset: %v", rs)
	}
	// settledAt bounds.
	ahead := strconv.FormatInt(settledAt+6*60_000, 10)
	if _, rs := post(code, `{"results":[`+item(0, "tipsport-1", "lost", 0, `,"settledAt":`+ahead)+`]}`); statuses(rs) != "bad_result" {
		t.Fatalf("settledAt ahead: %v", rs)
	}
	for _, bad := range []string{`{}`, `{"results":[]}`, `nope`, `{"results":[` + strings.Repeat(item(0, "tipsport-1", "lost", 0, "")+",", 50) +
		item(0, "tipsport-1", "lost", 0, "") + `]}`} {
		if s, _ := request(t, srv, "POST", "/api/me/bot/results", "", bad, bearer(code)); s != 400 {
			t.Fatalf("body %.40s: %d", bad, s)
		}
	}
}

// A ticket taken at higher odds than its leg's (a slip set to accept only higher odds; order 24eace84: 1.97 in the
// ledger, 2.19 on the ticket): the item's optional odds settle the leg at them and replace the leg's; never lower, never
// over maxResultOdds; without odds the leg's (stored) odds count.
func TestBot_ResultsAtHigherOdds(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	userID := userIDOf(t, svc, token)
	clk := &botClock{t: time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)}
	code, _ := liveAgent(t, srv, svc, bots, token, clk)
	id := postOrderOK(t, srv, token, totalsOrder("arb-h")).OrderID
	clk.advance(30 * time.Second)
	placed := `{"order_id":"` + id + `","event":"placed","legs":[{"bookmaker":"tipsport","stake":1000,"odds":2.08,"placed":true},` +
		`{"bookmaker":"betano","stake":1040,"odds":0,"placed":true}]}`
	if s, b := postEvent(t, srv, code, placed); s != 204 {
		t.Fatalf("placed: %d %s", s, b)
	}
	settledAt := clk.now().UnixMilli()
	post := func(result string, payout float64, extra string) string {
		t.Helper()
		body := `{"results":[{"orderId":"` + id + `","leg":0,"windowId":"tipsport-1","result":"` + result + `","payout":` +
			strconv.FormatFloat(payout, 'f', -1, 64) + `,"settledAt":` + strconv.FormatInt(settledAt, 10) + extra + `}]}`
		s, raw := request(t, srv, "POST", "/api/me/bot/results", "", body, bearer(code))
		var out struct{ Results []resultStatus }
		json.Unmarshal([]byte(raw), &out)
		if s != 200 || len(out.Results) != 1 {
			t.Fatalf("post: %d %s", s, raw)
		}
		return out.Results[0].Status
	}
	for _, bad := range []struct {
		result string
		payout float64
		odds   string
	}{
		{"won", 2070, `,"odds":2.07`},    // lower than the leg's 2.08
		{"won", 2190, ``},                // the payout at 2.19 without its odds
		{"won", 2080, `,"odds":2.19`},    // the payout at the leg's odds, not at the ticket's
		{"won", 1001000, `,"odds":1001`}, // over maxResultOdds
	} {
		if st := post(bad.result, bad.payout, bad.odds); st != "bad_result" {
			t.Errorf("%s %v %s: %s", bad.result, bad.payout, bad.odds, st)
		}
	}
	if l := ledgerOf(t, svc, userID)[0]; l.Result != "open" || l.Odds != 2.08 {
		t.Fatalf("refused items changed the leg: %+v", l)
	}
	// Equal odds sent: as without them.
	if st := post("lost", 0, `,"odds":2.08`); st != "ok" {
		t.Fatalf("equal odds: %s", st)
	}
	if l := ledgerOf(t, svc, userID)[0]; l.Result != "lost" || l.Odds != 2.08 {
		t.Fatalf("equal odds stored: %+v", l)
	}
	// The ticket at 2.19 won: stored with its odds and payout (within the 1 Kč slack at 2.19).
	if st := post("won", 2190, `,"odds":2.19`); st != "ok" {
		t.Fatalf("higher odds: %s", st)
	}
	if l := ledgerOf(t, svc, userID)[0]; l.Result != "won" || *l.Payout != 2190 || l.Odds != 2.19 || l.ResultSource != "bot" {
		t.Fatalf("stored: %+v", l)
	}
	// Posted again, with or without the odds: same (the leg's odds are now 2.19); lower than them now: refused.
	if st := post("won", 2190, `,"odds":2.19`); st != "same" {
		t.Fatalf("again: %s", st)
	}
	if st := post("won", 2190, ``); st != "same" {
		t.Fatalf("again without odds: %s", st)
	}
	if st := post("won", 2080, `,"odds":2.08`); st != "bad_result" {
		t.Fatalf("back to lower odds: %s", st)
	}
	// A cashout is capped by the win at the ticket's odds.
	if st := post("cashed_out", 2150, `,"odds":2.19`); st != "ok" {
		t.Fatalf("cashout under the win at 2.19: %s", st)
	}
}

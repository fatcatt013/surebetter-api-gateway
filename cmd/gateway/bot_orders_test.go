package main

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

type ordersAnswer struct {
	Running    []orderView `json:"running"`
	Waiting    []orderView `json:"waiting"`
	History    []orderView `json:"history"`
	NextBefore *string     `json:"nextBefore"`
	Range      botRange    `json:"range"`
	Today      botToday    `json:"today"`
	Target     *orderView  `json:"target"`
}

func getOrders(t *testing.T, srv *httptest.Server, token, query string) ordersAnswer {
	t.Helper()
	s, b := request(t, srv, "GET", "/api/me/bot/orders"+query, token, "", nil)
	var a ordersAnswer
	if err := json.Unmarshal([]byte(b), &a); s != 200 || err != nil || a.Running == nil || a.Waiting == nil || a.History == nil {
		t.Fatalf("GET orders%s: %d %s", query, s, b)
	}
	return a
}

func TestBotOrders_RunningWaitingAndHistory(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	clk := &botClock{t: time.Date(2026, 11, 13, 11, 0, 0, 0, time.UTC)} // 12:00 in Prague
	bots.now = clk.now
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	app := appSocket(t, srv, token)
	code, codeID := newBotCode(t, srv, token, "Home PC")
	bot := startAgentWith(t, srv, code, p2Status("", win("tipsport", 1, "idle"), win("betano", 2, "idle")), app)

	// Yesterday (Prague): an order that ended.
	if err := svc.InsertBotOrder(accounts.BotOrderRow{ID: "00000000000000aa", UserID: uid, ArbKey: "old", State: "waiting", DryRun: true,
		Stake: 10, InfoJSON: `{"match":"Old","market":"","live":false,"profitPct":1}`, LegsJSON: "[]",
		CreatedAt: time.Date(2026, 11, 12, 22, 59, 0, 0, time.UTC).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EndBotOrder("00000000000000aa", "placed", "", "[]", 10, time.Date(2026, 11, 12, 22, 59, 30, 0, time.UTC).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	ended := placeOrder(t, srv, token, "arb-1", bot, app)
	clk.advance(time.Second)
	if s, b := postEvent(t, srv, code, `{"order_id":"`+ended.OrderID+`","event":"stopped","reason":"odds dropped"}`); s != 204 {
		t.Fatalf("final: %d %s", s, b)
	}
	expectEvent(t, app, ended.OrderID, "stopped", "")
	expectBot(t, app, "after the final event")
	clk.advance(time.Second)
	body := `{"arb_key":"arb-2","legs":[` + legJSON("tipsport", "s1", 2.1, 100) + `,` + legJSON("betano", "s2", 2.05, 102.4) +
		`],"match":"Lyon – Lille","market":"Corners 10.5","live":true,"profit_pct":2.4}`
	running := postOrderOK(t, srv, token, body)
	readOrder(t, bot)
	expectEvent(t, app, running.OrderID, "sent", "")
	expectBot(t, app, "on the sent order")
	clk.advance(time.Second)
	if s, b := postEvent(t, srv, code, `{"order_id":"`+running.OrderID+`","event":"leg_step","bookmaker":"betano","step":"checkOdds"}`); s != 204 {
		t.Fatalf("leg_step: %d %s", s, b)
	}
	expectEvent(t, app, running.OrderID, "leg_step", "")
	waiting := postOrderOK(t, srv, token, tipBetOrder("arb-3"))

	got := getOrders(t, srv, token, "")
	if len(got.Running) != 1 || len(got.Waiting) != 1 || len(got.History) != 1 || got.Today != (botToday{Orders: 3, Placed: 0}) {
		t.Fatalf("orders: %+v", got)
	}
	r := got.Running[0]
	sent := clk.now().Add(-time.Second).UnixMilli()
	normal := 0 // the leg's level in the agent's limit index when it was sent
	want := orderView{ID: running.OrderID, ArbKey: "arb-2", State: "running", DryRun: true, AgentID: codeID, Agent: "Home PC",
		Match: "Lyon – Lille", Market: "Corners 10.5", Live: true, ProfitPct: 2.4, Stake: 202, CreatedAt: sent, SentAt: sent, Rounding: 1, OddsDrop: "strict", Source: "app",
		Legs: []orderLegView{{Bookmaker: "tipsport", WindowID: "tipsport-1", Odds: 2.1, Stake: 100, LimitLevel: &normal},
			{Bookmaker: "betano", WindowID: "betano-2", Odds: 2.05, Stake: 102.4, Step: "checkOdds", StepAt: clk.now().UnixMilli(), LimitLevel: &normal}}}
	if rj, wj := mustJSON(r), mustJSON(want); rj != wj {
		t.Fatalf("running:\n got %s\nwant %s", rj, wj)
	}
	if w := got.Waiting[0]; w.ID != waiting.OrderID || w.State != "waiting" || w.Reason != "Orders at once: 1 running" || w.AgentID != 0 ||
		w.Agent != "" || w.SentAt != 0 || w.Legs[0].WindowID != "" {
		t.Fatalf("waiting: %+v", w)
	}
	if h := got.History[0]; h.ID != ended.OrderID || h.State != "stopped" || h.Reason != "odds dropped" || h.Agent != "Home PC" ||
		h.AgentID != codeID || h.EndedAt == 0 || h.Legs[0].WindowID != "tipsport-1" || h.Legs[1].WindowID != "betano-2" {
		t.Fatalf("history: %+v", h)
	}
	// Another day: its history only; running and waiting are always now.
	got = getOrders(t, srv, token, "?day=2026-11-12")
	if len(got.History) != 1 || got.History[0].ID != "00000000000000aa" || got.History[0].Match != "Old" || got.History[0].OddsDrop != "strict" ||
		got.History[0].MinProfitPct != 0 || len(got.Running) != 1 ||
		got.Today.Orders != 3 {
		t.Fatalf("yesterday: %+v", got)
	}
	for _, q := range []string{"?day=2026-13-01", "?day=yesterday", "?day=2026-11-1"} {
		if s, b := request(t, srv, "GET", "/api/me/bot/orders"+q, token, "", nil); s != 400 || !strings.Contains(b, `"bad_query"`) {
			t.Errorf("%s: %d %s", q, s, b)
		}
	}
	if s, b := request(t, srv, "GET", "/api/me/bot/orders", "", "", bearer(code)); s != 403 || !strings.Contains(b, `"session_required"`) {
		t.Fatalf("with a bot code: %d %s", s, b)
	}
}

func TestBotOrders_Cancel(t *testing.T) {
	srv, svc, _, db := newBotServerDB(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	app := appSocket(t, srv, token)
	code := newCode(t, srv, token, "bot")
	bot := startBot(t, srv, code, app)
	running := placeOrder(t, srv, token, "arb-1", bot, app)
	waiting := postOrderOK(t, srv, token, tipBetOrder("arb-2"))
	expectEvent(t, app, waiting.OrderID, "waiting", "")
	expectBot(t, app, "on the waiting order")
	del := func(id, token string, extra map[string]string) (int, string) {
		return request(t, srv, "DELETE", "/api/me/bot/orders/"+id, token, "", extra)
	}
	if s, b := del(running.OrderID, token, nil); s != 409 || !strings.Contains(b, `"order_running"`) {
		t.Fatalf("running: %d %s", s, b)
	}
	other := newUser(t, svc, "o@example.com", accounts.RoleUser)
	if s, b := del(waiting.OrderID, other, nil); s != 404 || !strings.Contains(b, `"unknown_order"`) {
		t.Fatalf("another user's: %d %s", s, b)
	}
	if s, b := del(waiting.OrderID, token, map[string]string{"Origin": "http://evil.example"}); s != 403 || !strings.Contains(b, `"bad_origin"`) {
		t.Fatalf("cross-site: %d %s", s, b)
	}
	if s, b := del(waiting.OrderID, token, nil); s != 204 {
		t.Fatalf("cancel: %d %s", s, b)
	}
	expectEvent(t, app, waiting.OrderID, "stopped", "Cancelled")
	expectBot(t, app, "on the cancelled order")
	if state, reason, _, _, _ := orderRow(t, db, waiting.OrderID); state != "stopped" || reason != "Cancelled" {
		t.Fatalf("row: %s %s", state, reason)
	}
	if s, b := del(waiting.OrderID, token, nil); s != 404 || !strings.Contains(b, `"unknown_order"`) {
		t.Fatalf("ended: %d %s", s, b)
	}
	if s, b := del("0123456789abcdef", token, nil); s != 404 || !strings.Contains(b, `"unknown_order"`) {
		t.Fatalf("unknown: %d %s", s, b)
	}
}

// Phase 3 fields of the Orders view: the arb's fields, each leg's side and placed, and the agent's
// last flow with its rule and playbook, for running orders and in the history.
func TestBotOrders_FlowRuleAndPlacedInTheViews(t *testing.T) {
	srv, svc, _ := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	app := appSocket(t, srv, token)
	code := newCode(t, srv, token, "bot")
	bot := startAgentWith(t, srv, code, p2Status("", win("tipsport", 1, "idle"), win("betano", 1, "idle"), win("fortuna", 1, "busy")), app)
	a := postOrderOK(t, srv, token, totalsOrder("arb-1"))
	readOrder(t, bot)
	expectEvent(t, app, a.OrderID, "sent", "")
	expectBot(t, app, "on the sent order")
	if s, b := postEvent(t, srv, code, `{"order_id":"`+a.OrderID+`","event":"flow","flow":`+flowPhase1+`}`); s != 204 {
		t.Fatalf("flow: %d %s", s, b)
	}
	expectEvent(t, app, a.OrderID, "flow", "")
	waiting := postOrderOK(t, srv, token, orderJSON("arb-2", legJSON("tipsport", "s1", 2.1, 100), legJSON("fortuna", "s3", 2, 100)))
	expectEvent(t, app, waiting.OrderID, "waiting", "")
	expectBot(t, app, "on the waiting order")
	// An order stored before Phase 3: no arb fields in its info_json.
	if err := svc.InsertBotOrder(accounts.BotOrderRow{ID: "00000000000000aa", UserID: uid, ArbKey: "old", State: "waiting", DryRun: true, Stake: 10,
		InfoJSON: `{"match":"Old","market":"","live":false,"profitPct":1}`, LegsJSON: `[{"bookmaker":"tipsport","windowId":"tipsport-1"}]`,
		CreatedAt: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EndBotOrder("00000000000000aa", "placed", "", `[{"bookmaker":"tipsport","windowId":"tipsport-1"}]`, 10, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	got := getOrders(t, srv, token, "")
	r := got.Running[0]
	if r.MarketType != "TOTAL_CORNERS" || r.Line == nil || *r.Line != 9.5 || !r.IsLive || r.Sport != "football" || r.Rounding != 10 ||
		r.Rule != "totals-over-first" || r.Playbook != "overFirst" || string(r.Flow) != flowPhase1 ||
		r.Legs[0].OutcomeID != "OVER" || r.Legs[1].OutcomeID != "UNDER" || r.Legs[0].Placed != nil || r.Legs[0].FairOdds != nil ||
		r.Legs[1].FairOdds == nil || *r.Legs[1].FairOdds != 1.95 {
		t.Fatalf("running: %s", mustJSON(r))
	}
	if w := got.Waiting[0]; w.Rule != "" || w.Playbook != "" || string(w.Flow) != "null" || w.Line != nil || w.Rounding != 1 {
		t.Fatalf("waiting: %s", mustJSON(w))
	}
	if h := got.History[0]; h.ID != "00000000000000aa" || h.Rounding != 1 || h.Line != nil || string(h.Flow) != "null" || h.Legs[0].Placed != nil {
		t.Fatalf("an order from before Phase 3: %s", mustJSON(h))
	}

	if s, b := postEvent(t, srv, code, `{"order_id":"`+a.OrderID+`","event":"placed","legs":[{"bookmaker":"tipsport","stake":1000,"odds":2.08,"placed":true},`+
		`{"bookmaker":"betano","stake":1040,"odds":2,"placed":true}]}`); s != 204 {
		t.Fatalf("placed: %d %s", s, b)
	}
	expectEvent(t, app, a.OrderID, "placed", "")
	got = getOrders(t, srv, token, "")
	var h orderView
	for _, o := range got.History {
		if o.ID == a.OrderID {
			h = o
		}
	}
	if h.Rule != "totals-over-first" || h.Playbook != "overFirst" || string(h.Flow) != flowPhase1 || h.Stake != 2040 || h.Legs[0].Odds != 2.08 ||
		h.Legs[1].Stake != 1040 || h.Legs[0].Placed == nil || !*h.Legs[0].Placed || h.Legs[1].Placed == nil || !*h.Legs[1].Placed ||
		h.MarketType != "TOTAL_CORNERS" || h.Rounding != 10 || h.Legs[1].OutcomeID != "UNDER" || h.Legs[1].FairOdds == nil || *h.Legs[1].FairOdds != 1.95 {
		t.Fatalf("history: %s", mustJSON(h))
	}
}

func TestBotOrders_OddsDropAndMinimum(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	setSettings(t, svc, bots, uid, func(st *accounts.BotSettings) { st.OddsDrop = "rearb" })
	app := appSocket(t, srv, token)
	code := newCode(t, srv, token, "bot")
	bot := startBot(t, srv, code, app)
	a := postOrderOK(t, srv, token, strings.TrimSuffix(tipBetOrder("arb-1"), "}")+`,"min_profit_pct":4.5,"bankroll":`+bankrollJSON+`}`)
	readOrder(t, bot)
	if r := getOrders(t, srv, token, "").Running; len(r) != 1 || r[0].OddsDrop != "rearb" || r[0].MinProfitPct != 4.5 {
		t.Fatalf("running: %+v", r)
	}
	if s, b := postEvent(t, srv, code, `{"order_id":"`+a.OrderID+`","event":"placed"}`); s != 204 {
		t.Fatalf("final: %d %s", s, b)
	}
	if h := getOrders(t, srv, token, "").History; len(h) != 1 || h[0].OddsDrop != "rearb" || h[0].MinProfitPct != 4.5 {
		t.Fatalf("history: %+v", h)
	}
}

// histIDs is the ids of a history page, in order.
func histIDs(h []orderView) string {
	ids := make([]string, 0, len(h))
	for _, o := range h {
		ids = append(ids, o.ID)
	}
	return strings.Join(ids, ",")
}

func TestBotOrders_HistoryRangeFiltersAndCounts(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	clk := &botClock{t: time.Date(2026, 10, 25, 11, 0, 0, 0, time.UTC)} // 12:00 in Prague, the day summer time ends (25 h)
	bots.now = clk.now
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	other := userIDOf(t, svc, newUser(t, svc, "o@example.com", accounts.RoleUser))
	const giant = `{"rule":"giant-error","playbook":"singleLeg","phase":"done","stuck":null}`
	add := func(id string, user int64, state string, dry bool, sent bool, flow string, ended time.Time) {
		t.Helper()
		var sentAt int64
		if sent {
			sentAt = ended.Add(-10 * time.Second).UnixMilli()
		}
		source := sourceApp
		if id == "a03" || id == "a09" || id == "a10" {
			source = sourceAuto
		}
		if err := svc.InsertBotOrder(accounts.BotOrderRow{ID: id, UserID: user, ArbKey: "arb-" + id, State: state, DryRun: dry, Source: source,
			InfoJSON: `{"match":"M","market":"","live":false,"profitPct":1}`, LegsJSON: "[]", FlowJSON: flow,
			CreatedAt: ended.Add(-time.Minute).UnixMilli(), SentAt: sentAt, EndedAt: ended.UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	utc := func(mo time.Month, d, h, mi, s, ms int) time.Time {
		return time.Date(2026, mo, d, h, mi, s, ms*1e6, time.UTC)
	}
	// Prague 2026-10-25 = [10-24 22:00 UTC, 10-25 23:00 UTC).
	add("a01", uid, "placed", false, true, "", utc(10, 24, 21, 59, 59, 999))                                    // 10-24 23:59:59.999 Prague
	add("a02", uid, "placed", false, true, "", utc(10, 24, 22, 0, 0, 0))                                        // 10-25 00:00 Prague
	add("a03", uid, "outcome_unknown", false, true, "", utc(10, 25, 1, 0, 0, 0))                                // problem
	add("a04", uid, "stopped", false, false, "", utc(10, 25, 2, 0, 0, 0))                                       // never sent (expired, cancelled …): no problem
	add("a05", uid, "stopped", true, true, "", utc(10, 25, 3, 0, 0, 0))                                         // sent, the agent stopped it: problem
	add("a06", uid, "cashed_out", false, true, giant, utc(10, 25, 4, 0, 0, 0))                                  // rule 5's way out: no problem
	add("a07", uid, "cashed_out", true, true, `{"rule":"outlier-first","stuck":null}`, utc(10, 25, 5, 0, 0, 0)) // problem
	add("a08", uid, "outcome_unknown", true, true, giant, utc(10, 25, 6, 0, 0, 0))                              // problem (rule 5 too)
	add("a09", uid, "placed", true, true, giant, utc(10, 25, 7, 0, 0, 0))
	add("a10", uid, "placed", false, true, "", utc(10, 25, 22, 59, 59, 999)) // 10-25 23:59:59.999 Prague (CET)
	add("a11", uid, "stopped", false, true, "", utc(10, 25, 23, 0, 0, 0))    // 10-26 00:00 Prague
	add("a12", uid, "running", false, true, "", time.Time{})                 // not ended: never in the history
	add("b01", other, "placed", false, true, "", utc(10, 25, 5, 0, 0, 0))    // another user's
	// The spring change: Prague 2027-03-28 = [03-27 23:00 UTC, 03-28 22:00 UTC) (23 h).
	add("c01", uid, "placed", false, true, "", time.Date(2027, 3, 27, 22, 59, 59, 999e6, time.UTC))
	add("c02", uid, "placed", false, true, "", time.Date(2027, 3, 27, 23, 0, 0, 0, time.UTC))
	add("c03", uid, "placed", false, true, "", time.Date(2027, 3, 28, 21, 59, 59, 999e6, time.UTC))
	add("c04", uid, "placed", false, true, "", time.Date(2027, 3, 28, 22, 0, 0, 0, time.UTC))

	day := "a10,a09,a08,a07,a06,a05,a04,a03,a02"
	for _, c := range []struct {
		query, ids string
		rng        botRange
	}{
		{"", day, botRange{9, 3, 4}}, // today (Prague), as before
		{"?day=2026-10-25", day, botRange{9, 3, 4}},
		{"?from=2026-10-25&to=2026-10-25", day, botRange{9, 3, 4}},
		{"?from=2026-10-24&to=2026-10-25", day + ",a01", botRange{10, 4, 4}},
		{"?from=2026-10-25&to=2026-10-26", "a11," + day, botRange{10, 3, 5}},
		{"?day=2026-10-25&mode=live", "a10,a06,a04,a03,a02", botRange{5, 2, 1}},
		{"?day=2026-10-25&mode=dry", "a09,a08,a07,a05", botRange{4, 1, 3}},
		{"?day=2026-10-25&mode=all&result=all", day, botRange{9, 3, 4}},
		{"?day=2026-10-25&result=placed", "a10,a09,a02", botRange{9, 3, 4}}, // a09: rule 5 placed
		{"?day=2026-10-25&result=problem", "a08,a07,a05,a03", botRange{9, 3, 4}},
		{"?day=2026-10-25&mode=live&result=problem", "a03", botRange{5, 2, 1}},
		{"?day=2026-10-25&source=auto", "a10,a09,a03", botRange{3, 2, 1}},
		{"?day=2026-10-25&source=app&mode=live", "a06,a04,a02", botRange{3, 1, 0}},
		{"?day=2026-10-25&source=all", day, botRange{9, 3, 4}},
		{"?from=2026-10-26", "c04,c03,c02,c01,a11", botRange{5, 4, 1}},
		{"?to=2026-10-24", "a01", botRange{1, 1, 0}},
		{"?range=all&result=placed", "c04,c03,c02,c01,a10,a09,a02,a01", botRange{15, 8, 5}},
		{"?day=2027-03-28", "c03,c02", botRange{2, 2, 0}},
		{"?from=2027-03-27&to=2027-03-27", "c01", botRange{1, 1, 0}},
		{"?day=2026-10-01", "", botRange{}},
	} {
		got := getOrders(t, srv, token, c.query)
		if ids := histIDs(got.History); ids != c.ids || got.Range != c.rng || got.NextBefore != nil {
			t.Errorf("%s: history %s range %+v next %v; want %s %+v", c.query, ids, got.Range, got.NextBefore, c.ids, c.rng)
		}
		if got.Today != (botToday{Orders: 9, Placed: 2}) { // created today (a03–a11), any state, as before
			t.Errorf("%s: today %+v", c.query, got.Today)
		}
	}
	for _, q := range []string{"?from=2026-10-26&to=2026-10-25", "?from=2026-02-30", "?to=26-10-2026", "?mode=real", "?result=lost",
		"?range=week", "?source=bot", "?range=all&to=2026-10-25", "?day=2026-10-25&from=2026-10-25", "?before=abc", "?before=1.", "?before=-1.a02",
		"?before=x.a02"} {
		if s, b := request(t, srv, "GET", "/api/me/bot/orders"+q, token, "", nil); s != 400 || !strings.Contains(b, `"bad_query"`) {
			t.Errorf("%s: %d %s", q, s, b)
		}
	}
}

func TestBotOrders_HistoryPages(t *testing.T) {
	srv, svc, _ := newBotServer(t)
	defer func(n int) { historyPage = n }(historyPage)
	historyPage = 3
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	end := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	// Five orders ending in the same millisecond, two later, one earlier, one not matching the filter.
	for _, r := range []struct {
		id    string
		at    int64
		state string
	}{{"a1", end, "placed"}, {"a2", end, "placed"}, {"a3", end, "placed"}, {"a4", end, "placed"}, {"a5", end, "placed"},
		{"b1", end + 1, "placed"}, {"b2", end + 2, "placed"}, {"c1", end - 1, "placed"}, {"a6", end, "outcome_unknown"}} {
		if err := svc.InsertBotOrder(accounts.BotOrderRow{ID: r.id, UserID: uid, ArbKey: r.id, State: r.state, InfoJSON: "{}", LegsJSON: "[]",
			CreatedAt: r.at - 1000, SentAt: r.at - 500, EndedAt: r.at}); err != nil {
			t.Fatal(err)
		}
	}
	var pages []string
	q := "?range=all&result=placed"
	for before := ""; ; {
		got := getOrders(t, srv, token, q+before)
		pages = append(pages, histIDs(got.History))
		if got.Range != (botRange{Orders: 9, Placed: 8, Problem: 1}) {
			t.Fatalf("range on every page: %+v", got.Range)
		}
		if got.NextBefore == nil {
			break
		}
		if len(pages) > 5 {
			t.Fatalf("no end: %v", pages)
		}
		before = "&before=" + url.QueryEscape(*got.NextBefore)
	}
	if p := strings.Join(pages, " | "); p != "b2,b1,a5 | a4,a3,a2 | a1,c1" {
		t.Fatalf("pages: %s", p)
	}
	// Exactly a page: no next one.
	if got := getOrders(t, srv, token, "?range=all&result=placed&before="+url.QueryEscape(strconv.FormatInt(end, 10)+".a4")); histIDs(got.History) != "a3,a2,a1" ||
		got.NextBefore == nil {
		t.Fatalf("a full page before a4: %s %v", histIDs(got.History), got.NextBefore)
	}
	if got := getOrders(t, srv, token, "?range=all&result=placed&before="+url.QueryEscape(strconv.FormatInt(end, 10)+".a2")); histIDs(got.History) != "a1,c1" ||
		got.NextBefore != nil {
		t.Fatalf("the last page: %s %v", histIDs(got.History), got.NextBefore)
	}
}

func TestBotOrders_Target(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	clk := &botClock{t: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)}
	bots.now = clk.now
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	other := userIDOf(t, svc, newUser(t, svc, "o@example.com", accounts.RoleUser))
	add := func(id string, user int64, ended time.Time) {
		t.Helper()
		if err := svc.InsertBotOrder(accounts.BotOrderRow{ID: id, UserID: user, ArbKey: "arb-" + id, State: "outcome_unknown",
			InfoJSON: `{"match":"Old"}`, LegsJSON: "[]", CreatedAt: ended.Add(-time.Minute).UnixMilli(), SentAt: ended.Add(-30 * time.Second).UnixMilli(),
			EndedAt: ended.UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Date(2026, 10, 25, 22, 59, 0, 0, time.UTC) // 25.10. 23:59 in Prague, weeks ago
	add("3f2a91c0deadbeef", uid, old)
	add("3f2a91c0deadbee0", uid, old) // shares the 15-character start with the one above
	add("aa00000000000001", other, old)

	// Whatever the filters (today, live only, placed only), the target is there; the history keeps its filters.
	got := getOrders(t, srv, token, "?order=3f2a91c0deadbeef&mode=live&result=placed")
	if got.Target == nil || got.Target.ID != "3f2a91c0deadbeef" || got.Target.EndedAt != old.UnixMilli() || got.Target.State != "outcome_unknown" ||
		got.Target.Match != "Old" || len(got.History) != 0 {
		t.Fatalf("target: %+v history %s", got.Target, histIDs(got.History))
	}
	if got := getOrders(t, srv, token, "?order=3f2a91c0deadbee"); got.Target != nil { // two ids start so
		t.Fatalf("an ambiguous start: %+v", got.Target)
	}
	if got := getOrders(t, srv, token, "?order=3f2a91c0deadbee0"); got.Target == nil || got.Target.ID != "3f2a91c0deadbee0" {
		t.Fatalf("an exact id: %+v", got.Target)
	}
	if got := getOrders(t, srv, token, "?order=3f2a91c0dead"); got.Target != nil {
		t.Fatalf("an ambiguous short start: %+v", got.Target)
	}
	add("b1b1b1b1deadbeef", uid, old)
	if got := getOrders(t, srv, token, "?order=b1b1b1b1"); got.Target == nil || got.Target.ID != "b1b1b1b1deadbeef" {
		t.Fatalf("a unique start: %+v", got.Target)
	}
	for _, q := range []string{"?order=aa00000000000001", "?order=cccccccccccccccc", ""} { // another user's, unknown, not asked
		if got := getOrders(t, srv, token, q); got.Target != nil {
			t.Errorf("%q: %+v", q, got.Target)
		}
	}
	for _, q := range []string{"?order=3F2A91C0DEADBEEF", "?order=3f2a91c", "?order=3f2a91c0%25", "?order=" + strings.Repeat("a", 33)} {
		if s, b := request(t, srv, "GET", "/api/me/bot/orders"+q, token, "", nil); s != 400 || !strings.Contains(b, `"bad_query"`) {
			t.Errorf("%s: %d %s", q, s, b)
		}
	}
}

func TestBotOrders_HarmlessStopsAreNoProblem(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	clk := &botClock{t: time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)}
	bots.now = clk.now
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	end := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	const none = `[{"bookmaker":"tipsport","placed":false},{"bookmaker":"betano","placed":false}]`
	const one = `[{"bookmaker":"tipsport","placed":true},{"bookmaker":"betano","placed":false}]`
	const unreported = `[{"bookmaker":"tipsport"},{"bookmaker":"betano"}]`
	for i, r := range []struct {
		id, reason, legs string
		dry              bool
	}{
		{"h1", "Paused", none, false},                                                       // the owner paused it
		{"h2", "Tipsport odds dropped 2.10 → 2.05", none, false},                            // strict
		{"h3", "Tipsport ready: odds dropped 2.07 → 1.90 while waiting", unreported, false}, // an agent that did not report the legs
		{"h4", "odds dropped 2.10 → 2.02 · 3.9 % < 4 %", none, true},                        // keep mode, a dry run
		{"p1", "Tipsport odds dropped 2.10 → 2.05", one, false},                             // a leg was placed
		{"p2", "Paused", one, false},
		{"p3", "Betano placeBet: stake field not found", none, false}, // an agent error, nothing placed
		{"p4", "", none, false},
		{"p5", "Paused", "not json", false}, // legs unreadable: not proven harmless
		{"p6", "paused", none, false},       // not the agent's pause
	} {
		at := end.Add(time.Duration(i) * time.Second)
		if err := svc.InsertBotOrder(accounts.BotOrderRow{ID: r.id, UserID: uid, ArbKey: r.id, State: "stopped", Reason: r.reason, DryRun: r.dry,
			InfoJSON: "{}", LegsJSON: r.legs, CreatedAt: at.Add(-time.Minute).UnixMilli(), SentAt: at.Add(-30 * time.Second).UnixMilli(),
			EndedAt: at.UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	got := getOrders(t, srv, token, "?result=problem")
	if ids := histIDs(got.History); ids != "p6,p5,p4,p3,p2,p1" || got.Range != (botRange{Orders: 10, Placed: 0, Problem: 6}) {
		t.Fatalf("problems: %s %+v", ids, got.Range)
	}
	if got := getOrders(t, srv, token, "?mode=dry"); got.Range != (botRange{Orders: 1}) {
		t.Fatalf("a dry odds drop: %+v", got.Range)
	}
}

package accounts

import (
	"testing"
)

func botOrderIDs(rows []BotOrderRow) []string {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids
}

func TestBotOrders_Lifecycle(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	code, _ := s.CreateCode(user.UserID, "Home PC", KindBot)

	w := BotOrderRow{ID: "000000000000000a", UserID: user.UserID, ArbKey: "k1", State: "waiting", DryRun: true, Stake: 202,
		InfoJSON: `{"match":"A – B"}`, LegsJSON: `[{"bookmaker":"tipsport"}]`, CreatedAt: 1000, OddsDrop: "strict", MinProfitPct: 4}
	if err := s.InsertBotOrder(w); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkBotOrderSent(w.ID, code.ID, false, "rearb", `[{"bookmaker":"tipsport","windowId":"tipsport-2"}]`, 1500); err != nil {
		t.Fatal(err)
	}
	if err := s.EndBotOrder(w.ID, "placed", "", `[{"bookmaker":"tipsport","windowId":"tipsport-2","step":"placeBet"}]`, 202, 9000); err != nil {
		t.Fatal(err)
	}
	// A row that already ended is not changed again.
	if err := s.EndBotOrder(w.ID, "stopped", "late", `[]`, 1, 9999); err != nil {
		t.Fatal(err)
	}
	rows, err := s.EndedBotOrders(user.UserID, 0, 2000, 500)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ended: %+v %v", rows, err)
	}
	want := BotOrderRow{ID: w.ID, UserID: user.UserID, ArbKey: "k1", CodeID: code.ID, Agent: "Home PC", State: "placed", DryRun: false, Stake: 202,
		InfoJSON: `{"match":"A – B"}`, LegsJSON: `[{"bookmaker":"tipsport","windowId":"tipsport-2","step":"placeBet"}]`,
		CreatedAt: 1000, SentAt: 1500, EndedAt: 9000, OddsDrop: "rearb", MinProfitPct: 4, Source: "app"}
	if rows[0] != want {
		t.Fatalf("row:\n got %+v\nwant %+v", rows[0], want)
	}
}

func TestBotOrders_EndedListAndDayStats(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	other, _ := mustUser(t, s, "other@example.com", RoleUser)
	add := func(id string, userID int64, state string, dryRun bool, stake, created int64) {
		t.Helper()
		if err := s.InsertBotOrder(BotOrderRow{ID: id, UserID: userID, ArbKey: "k" + id, State: "waiting", DryRun: dryRun, Stake: stake,
			InfoJSON: "{}", LegsJSON: "[]", CreatedAt: created}); err != nil {
			t.Fatal(err)
		}
		switch state {
		case "running":
			if err := s.MarkBotOrderSent(id, 0, dryRun, "strict", "[]", created+1); err != nil {
				t.Fatal(err)
			}
		case "placed", "stopped", "outcome_unknown":
			if err := s.EndBotOrder(id, state, "", "[]", stake, created+5); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Day = [1000, 2000).
	add("a1", user.UserID, "placed", false, 100, 999)           // the day before
	add("a2", user.UserID, "placed", false, 200, 1000)          // live, counts
	add("a3", user.UserID, "stopped", false, 400, 1100)         // stopped: its stake is its placed legs, counts
	add("a4", user.UserID, "outcome_unknown", false, 800, 1200) // counts
	add("a5", user.UserID, "placed", true, 1600, 1300)          // dry run: no live stake
	add("a6", user.UserID, "running", false, 3200, 1400)        // counts
	add("a7", user.UserID, "waiting", false, 6400, 1500)        // counts
	add("a8", user.UserID, "placed", false, 12800, 2000)        // the next day
	add("b1", other.UserID, "placed", false, 25600, 1500)       // another user

	st, err := s.BotOrderDay(user.UserID, 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if st != (BotOrderDayStats{Orders: 6, Placed: 2, LiveStake: 200 + 400 + 800 + 3200 + 6400}) {
		t.Fatalf("day stats: %+v", st)
	}
	rows, err := s.EndedBotOrders(user.UserID, 1000, 2000, 500)
	if err != nil {
		t.Fatal(err)
	}
	if got := botOrderIDs(rows); len(got) != 4 || got[0] != "a5" || got[1] != "a4" || got[2] != "a3" || got[3] != "a2" {
		t.Fatalf("ended, newest first: %v", got)
	}
	if rows, _ := s.EndedBotOrders(user.UserID, 1000, 2000, 2); len(rows) != 2 || rows[0].ID != "a5" {
		t.Fatalf("limit 2: %v", botOrderIDs(rows))
	}
	if rows[3].Agent != "" {
		t.Fatalf("an order never sent has no agent: %+v", rows[3])
	}
}

func TestBotOrders_CloseOpen(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	for _, id := range []string{"w1", "r1", "p1"} {
		if err := s.InsertBotOrder(BotOrderRow{ID: id, UserID: user.UserID, ArbKey: id, State: "waiting", DryRun: true, Stake: 1,
			InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1000}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkBotOrderSent("r1", 0, true, "strict", "[]", 1001); err != nil {
		t.Fatal(err)
	}
	if err := s.EndBotOrder("p1", "placed", "", "[]", 1, 1002); err != nil {
		t.Fatal(err)
	}
	// A live waiting order placed nothing: closed stopped, its stake becomes 0 (the day sum counts stopped orders).
	if err := s.InsertBotOrder(BotOrderRow{ID: "w2", UserID: user.UserID, ArbKey: "w2", State: "waiting", DryRun: false, Stake: 500,
		InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	closed, err := s.CloseOpenBotOrders("Gateway restarted", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(closed) != 3 || closed[0].ID != "r1" || closed[0].State != "outcome_unknown" || closed[1].ID != "w1" || closed[1].State != "stopped" ||
		closed[2].ID != "w2" || closed[2].State != "stopped" {
		t.Fatalf("closed: %+v", closed)
	}
	if st, err := s.BotOrderDay(user.UserID, 0, 2000); err != nil || st.LiveStake != 0 {
		t.Fatalf("a live waiting order closed stopped still counts: %+v %v", st, err)
	}
	rows, _ := s.EndedBotOrders(user.UserID, 0, 2000, 500)
	states := map[string]string{}
	for _, r := range rows {
		states[r.ID] = r.State + "/" + r.Reason
		if r.ID != "p1" && r.EndedAt != 5000 {
			t.Fatalf("%s ended_at %d", r.ID, r.EndedAt)
		}
	}
	if states["w1"] != "stopped/Gateway restarted" || states["w2"] != "stopped/Gateway restarted" || states["r1"] != "outcome_unknown/Gateway restarted" || states["p1"] != "placed/" {
		t.Fatalf("states: %v", states)
	}
	if again, err := s.CloseOpenBotOrders("Gateway restarted", 6000); err != nil || len(again) != 0 {
		t.Fatalf("second close: %+v %v", again, err)
	}
}

// The last flow is stored while the order runs; a final state (cashed_out too) stores the real stake.
func TestBotOrders_FlowStakeAndCashedOut(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	if err := s.InsertBotOrder(BotOrderRow{ID: "00000000000000c1", UserID: user.UserID, ArbKey: "k", State: "waiting", DryRun: false, Stake: 2000,
		InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	// Not running yet: the flow is not stored.
	if err := s.SetBotOrderFlow("00000000000000c1", `{"phase":0}`); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkBotOrderSent("00000000000000c1", 0, false, "strict", "[]", 1001); err != nil {
		t.Fatal(err)
	}
	flow := `{"rule":"totals-over-first","playbook":"overFirst","phase":1,"stuck":null}`
	if err := s.SetBotOrderFlow("00000000000000c1", flow); err != nil {
		t.Fatal(err)
	}
	if err := s.EndBotOrder("00000000000000c1", "cashed_out", "Over cashed out · 955 Kč of 1 000", `[{"bookmaker":"tipsport","placed":true}]`, 1000, 1500); err != nil {
		t.Fatal(err)
	}
	// Ended: neither the flow nor the row changes any more.
	if err := s.SetBotOrderFlow("00000000000000c1", `{"phase":2}`); err != nil {
		t.Fatal(err)
	}
	if err := s.EndBotOrder("00000000000000c1", "placed", "", "[]", 1, 1600); err != nil {
		t.Fatal(err)
	}
	rows, err := s.EndedBotOrders(user.UserID, 0, 2000, 500)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ended: %+v %v", rows, err)
	}
	if r := rows[0]; r.State != "cashed_out" || r.Reason != "Over cashed out · 955 Kč of 1 000" || r.Stake != 1000 || r.FlowJSON != flow ||
		r.LegsJSON != `[{"bookmaker":"tipsport","placed":true}]` || r.EndedAt != 1500 {
		t.Fatalf("row: %+v", r)
	}
	// A cashed-out order is not placed, but its live stake counts for the day.
	if st, err := s.BotOrderDay(user.UserID, 0, 2000); err != nil || st != (BotOrderDayStats{Orders: 1, Placed: 0, LiveStake: 1000}) {
		t.Fatalf("day: %+v %v", st, err)
	}
}

func TestBotOrders_SetLegsOfARunningOrder(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	code, _ := s.CreateCode(user.UserID, "Home PC", KindBot)
	w := BotOrderRow{ID: "000000000000000a", UserID: user.UserID, ArbKey: "k1", State: "waiting", DryRun: true, Stake: 202,
		InfoJSON: `{}`, LegsJSON: `[{"bookmaker":"tipsport"}]`, CreatedAt: 1000}
	if err := s.InsertBotOrder(w); err != nil {
		t.Fatal(err)
	}
	legs := func() string {
		var js string
		if err := s.db.QueryRow(`SELECT legs_json FROM bot_orders WHERE id = ?`, w.ID).Scan(&js); err != nil {
			t.Fatal(err)
		}
		return js
	}
	// Only a running row changes: not a waiting one, not an ended one.
	if err := s.SetBotOrderLegs(w.ID, `[{"bookmaker":"x"}]`); err != nil || legs() != `[{"bookmaker":"tipsport"}]` {
		t.Fatalf("waiting: %s %v", legs(), err)
	}
	if err := s.MarkBotOrderSent(w.ID, code.ID, true, "strict", `[{"bookmaker":"tipsport","windowId":"tipsport-1"}]`, 1500); err != nil {
		t.Fatal(err)
	}
	released := `[{"bookmaker":"tipsport","windowId":"tipsport-1","placed":false,"released":true}]`
	if err := s.SetBotOrderLegs(w.ID, released); err != nil || legs() != released {
		t.Fatalf("running: %s %v", legs(), err)
	}
	if err := s.EndBotOrder(w.ID, "placed", "", `[{"bookmaker":"tipsport"}]`, 0, 9000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBotOrderLegs(w.ID, released); err != nil || legs() != `[{"bookmaker":"tipsport"}]` {
		t.Fatalf("ended: %s %v", legs(), err)
	}
}

func TestBotOrders_Checked(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	other, _ := mustUser(t, s, "other@example.com", RoleUser)
	home, _ := s.CreateCode(user.UserID, "Home PC", KindBot)
	vps, _ := s.CreateCode(user.UserID, "VPS", KindBot)
	ended := func(id string, code int64, endedAt int64) {
		t.Helper()
		if err := s.InsertBotOrder(BotOrderRow{ID: id, UserID: user.UserID, ArbKey: id, State: "waiting", InfoJSON: "{}", LegsJSON: "[]",
			CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkBotOrderSent(id, code, false, "strict", "[]", 2); err != nil {
			t.Fatal(err)
		}
		if err := s.SetBotOrderFlow(id, `{"stuck":{}}`); err != nil {
			t.Fatal(err)
		}
		if err := s.EndBotOrder(id, "outcome_unknown", "", "[]", 0, endedAt); err != nil {
			t.Fatal(err)
		}
	}
	ended("000000000000000a", home.ID, 5000)
	ended("000000000000000b", home.ID, 900) // ended before the window
	ended("000000000000000c", vps.ID, 5000) // another agent
	ended("000000000000000d", home.ID, 6000)

	r, found, err := s.BotOrderByID(user.UserID, "000000000000000a")
	if err != nil || !found || r.State != "outcome_unknown" || r.DryRun || r.CodeID != home.ID || r.FlowJSON != `{"stuck":{}}` ||
		r.CheckedAt != 0 || r.EndedAt != 5000 || r.Agent != "Home PC" {
		t.Fatalf("by id: %+v %v %v", r, found, err)
	}
	if _, found, err := s.BotOrderByID(other.UserID, "000000000000000a"); err != nil || found {
		t.Fatalf("another user's order: %v %v", found, err)
	}
	if _, found, err := s.BotOrderByID(user.UserID, "ffffffffffffffff"); err != nil || found {
		t.Fatalf("unknown order: %v %v", found, err)
	}
	// Checked once: a second mark keeps the first time; another user's mark changes nothing.
	for _, id := range []string{"000000000000000a", "000000000000000b", "000000000000000c"} {
		if at, err := s.MarkBotOrderChecked(user.UserID, id, 100); err != nil || at != 100 {
			t.Fatalf("mark %s: %d %v", id, at, err)
		}
	}
	if at, err := s.MarkBotOrderChecked(user.UserID, "000000000000000a", 200); err != nil || at != 100 {
		t.Fatalf("second mark: %d %v", at, err)
	}
	if at, err := s.MarkBotOrderChecked(other.UserID, "000000000000000d", 300); err != nil || at != 0 {
		t.Fatalf("another user's mark: %d %v", at, err)
	}
	ids, err := s.CheckedBotOrderIDs(user.UserID, home.ID, 1000)
	if err != nil || len(ids) != 1 || ids[0] != "000000000000000a" {
		t.Fatalf("checked ids: %v %v", ids, err)
	}
	if ids, err := s.CheckedBotOrderIDs(other.UserID, home.ID, 0); err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("another user's checked ids: %#v %v", ids, err)
	}
	rows, _ := s.EndedBotOrders(user.UserID, 0, 10, 10)
	at := map[string]int64{}
	for _, r := range rows {
		at[r.ID] = r.CheckedAt
	}
	if at["000000000000000a"] != 100 || at["000000000000000d"] != 0 {
		t.Fatalf("ended rows checked_at: %v", at)
	}
}

// The closed orders say whether they were dry runs and which agent had them (the gateway's alerts read them).
func TestBotOrders_CloseOpenReportsDryRunAndAgent(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	code, err := s.CreateCode(user.UserID, "Home PC", KindBot)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []BotOrderRow{
		{ID: "r1", UserID: user.UserID, ArbKey: "r1", CodeID: code.ID, State: "running", DryRun: false, Stake: 200, InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1000},
		{ID: "r2", UserID: user.UserID, ArbKey: "r2", CodeID: code.ID, State: "running", DryRun: true, Stake: 200, InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1000},
		{ID: "w1", UserID: user.UserID, ArbKey: "w1", State: "waiting", DryRun: false, Stake: 200, InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1000},
	} {
		if err := s.InsertBotOrder(r); err != nil {
			t.Fatal(err)
		}
	}
	closed, err := s.CloseOpenBotOrders("Gateway restarted", 5000)
	if err != nil || len(closed) != 3 {
		t.Fatalf("closed: %+v %v", closed, err)
	}
	by := map[string]BotOrderRow{}
	for _, r := range closed {
		by[r.ID] = r
	}
	if r := by["r1"]; r.DryRun || r.CodeID != code.ID || r.Agent != "Home PC" || r.State != "outcome_unknown" || r.Reason != "Gateway restarted" {
		t.Fatalf("r1: %+v", r)
	}
	if r := by["r2"]; !r.DryRun || r.Agent != "Home PC" {
		t.Fatalf("r2: %+v", r)
	}
	if r := by["w1"]; r.DryRun || r.CodeID != 0 || r.Agent != "" || r.State != "stopped" {
		t.Fatalf("w1: %+v", r)
	}
}

// Migration 13: an order keeps its source and match; the day's orders come back oldest first, any state.
func TestBotOrders_SourceEventAndDay(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	other, _ := mustUser(t, s, "other@example.com", RoleUser)
	for _, r := range []BotOrderRow{
		{ID: "b", UserID: user.UserID, ArbKey: "tennis-live:h:T:2.5", State: "waiting", InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 2000, Source: "auto", EventID: "tennis-live:h"},
		{ID: "a", UserID: user.UserID, ArbKey: "k", State: "waiting", InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1000, Source: "bogus"},
		{ID: "c", UserID: user.UserID, ArbKey: "k", State: "waiting", InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 5000},
		{ID: "d", UserID: other.UserID, ArbKey: "k", State: "waiting", InfoJSON: "{}", LegsJSON: "[]", CreatedAt: 1500},
	} {
		if err := s.InsertBotOrder(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.EndBotOrder("b", "placed", "", "[]", 0, 3000); err != nil {
		t.Fatal(err)
	}
	rows, err := s.BotOrdersOfDay(user.UserID, 1000, 5000)
	if err != nil || len(rows) != 2 {
		t.Fatalf("day: %+v %v", rows, err)
	}
	if r := rows[0]; r.ID != "a" || r.Source != "app" || r.EventID != "" {
		t.Fatalf("first: %+v", r)
	}
	if r := rows[1]; r.ID != "b" || r.Source != "auto" || r.EventID != "tennis-live:h" || r.State != "placed" {
		t.Fatalf("second: %+v", r)
	}
	closed, err := s.CloseOpenBotOrders("Gateway restarted", 9000)
	if err != nil || len(closed) != 3 {
		t.Fatalf("closed: %+v %v", closed, err)
	}
	for _, r := range closed {
		if r.Source != "app" {
			t.Fatalf("closed row source: %+v", r)
		}
	}
}

func TestBotOrders_LiveEndedSince(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	other, _ := mustUser(t, s, "other@example.com", RoleUser)
	add := func(id string, userID int64, dry bool, state string, ended int64) {
		t.Helper()
		if err := s.InsertBotOrder(BotOrderRow{ID: id, UserID: userID, ArbKey: "k", State: "waiting", DryRun: dry, Stake: 10, LegsJSON: `[]`,
			CreatedAt: 100, OddsDrop: "strict"}); err != nil {
			t.Fatal(err)
		}
		if state != "waiting" {
			if err := s.MarkBotOrderSent(id, 0, dry, "strict", `[]`, 200); err != nil {
				t.Fatal(err)
			}
		}
		if state != "waiting" && state != "running" {
			if err := s.EndBotOrder(id, state, "", `[]`, 10, ended); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("000000000000000b", user.UserID, false, "placed", 5000)
	add("000000000000000a", user.UserID, false, "stopped", 3000)
	add("000000000000000c", user.UserID, false, "outcome_unknown", 1000) // ended before since
	add("000000000000000d", user.UserID, true, "placed", 4000)           // a dry run
	add("000000000000000e", user.UserID, false, "running", 0)            // not ended
	add("000000000000000f", other.UserID, false, "placed", 4000)         // another user's
	rows, err := s.LiveBotOrdersEndedSince(user.UserID, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if got := botOrderIDs(rows); len(got) != 2 || got[0] != "000000000000000a" || got[1] != "000000000000000b" {
		t.Fatalf("rows = %v, want a then b", got)
	}
}

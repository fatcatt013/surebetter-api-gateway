package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// Roadmap 1b: the bookmaker limits settings, the Place observation, the history, the measured levels and the stake room.

func TestBookLimits_SettingsPut(t *testing.T) {
	srv, svc, _ := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	for name, body := range map[string]string{
		"measured a string": `{"bookLimits":{"measured":"yes"}}`,
		"cap negative":      `{"bookLimits":{"selectionCaps":{"fortuna":-1}}}`,
		"cap over 10M":      `{"bookLimits":{"selectionCaps":{"fortuna":10000001}}}`,
		"cap a fraction":    `{"bookLimits":{"selectionCaps":{"fortuna":10.5}}}`,
		"bad bookmaker":     `{"bookLimits":{"selectionCaps":{"Fortuna":100}}}`,
		"not an object":     `{"bookLimits":5}`,
	} {
		if s, b := putSettings(t, srv, token, body); s != 400 || !strings.Contains(b, `"bad_settings"`) {
			t.Errorf("%s: %d %s, want 400 bad_settings", name, s, b)
		}
	}
	s, b := putSettings(t, srv, token, `{"bookLimits":{"measured":true,"selectionCaps":{"fortuna":2000,"betano":0}}}`)
	if s != 200 || !strings.Contains(b, `"bookLimits":{"measured":true,"selectionCaps":{"fortuna":2000}}`) {
		t.Fatalf("put: %d %s", s, b)
	}
	if st, _ := svc.BotSettings(uid); st.LimitsJSON != `{"measured":true,"selectionCaps":{"fortuna":2000}}` {
		t.Fatalf("stored %q", st.LimitsJSON)
	}
	// A subset keeps the rest; caps replace the map.
	if s, b := putSettings(t, srv, token, `{"bookLimits":{"measured":false}}`); s != 200 ||
		!strings.Contains(b, `"bookLimits":{"measured":false,"selectionCaps":{"fortuna":2000}}`) {
		t.Fatalf("measured off: %d %s", s, b)
	}
	if s, b := putSettings(t, srv, token, `{"bookLimits":{"selectionCaps":{}}}`); s != 200 ||
		!strings.Contains(b, `"bookLimits":{"measured":false,"selectionCaps":{}}`) {
		t.Fatalf("caps cleared: %d %s", s, b)
	}
}

func TestBookLimitsFrom_Defaults(t *testing.T) {
	for _, js := range []string{"", "nope", `{"selectionCaps":{"fortuna":0}}`, `{"selectionCaps":{"BAD":5}}`} {
		if bl := bookLimitsFrom(js); bl.Measured || bl.SelectionCaps == nil || len(bl.SelectionCaps) != 0 {
			t.Errorf("%q: %+v, want the defaults", js, bl)
		}
	}
	if bl := bookLimitsFrom(`{"measured":true,"selectionCaps":{"fortuna":300}}`); !bl.Measured || bl.SelectionCaps["fortuna"] != 300 {
		t.Fatalf("%+v", bl)
	}
}

func TestPlaceObsOf(t *testing.T) {
	ms := func(v int64) *int64 { return &v }
	if placeObsOf(nil) != nil || placeObsOf(&placeObs{Result: "maybe"}) != nil || placeObsOf(&placeObs{}) != nil {
		t.Fatal("an unknown result is dropped")
	}
	got := placeObsOf(&placeObs{Result: "confirmed", Ms: ms(4200), Trimmed: true, MaxStake: 300})
	if got.Result != "confirmed" || *got.Ms != 4200 || !got.Trimmed || got.MaxStake != 300 {
		t.Fatalf("%+v", got)
	}
	got = placeObsOf(&placeObs{Result: "refused", Ms: ms(-1), MaxStake: maxKc + 1})
	if got.Ms != nil || got.MaxStake != 0 {
		t.Fatalf("out of range kept: %+v", got)
	}
	if got = placeObsOf(&placeObs{Result: "unconfirmed", Ms: ms(maxPlaceMs + 1)}); got.Ms != nil {
		t.Fatalf("ms over an hour kept: %+v", got)
	}
}

// sample is a history leg of agent 7 at fortuna, ice-hockey TOTAL_GOALS live, ended at ended, answered with p.
func sample(p placeObs, ended int64) histLeg {
	return histLeg{orderID: "o", codeID: 7, windowID: "fortuna-1", book: "fortuna", sport: "ice-hockey", marketType: "TOTAL_GOALS", live: true,
		place: &p, ended: ended, mayBeOn: p.Result != "refused" && p.Result != "odds_changed"}
}

func repeatLeg(n int, h histLeg) []histLeg {
	out := make([]histLeg, n)
	for i := range out {
		out[i] = h
	}
	return out
}

func TestMeasuredLevel(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).UnixMilli()
	ok := placeObs{Result: "confirmed", Ms: new(int64)}
	refused := placeObs{Result: "refused"}
	level := func(legs []histLeg, mt string) (int, string, bool) {
		return measuredLevel(legs, 7, "fortuna", "ice-hockey", mt, true, now)
	}
	// 7 samples: not enough anywhere.
	if _, _, found := level(repeatLeg(7, sample(ok, now)), "TOTAL_GOALS"); found {
		t.Fatal("7 samples gave a level")
	}
	// 8 accepted: Normal, from the cell.
	if lv, scope, found := level(repeatLeg(8, sample(ok, now)), "TOTAL_GOALS"); !found || lv != 0 || scope != scopeCell {
		t.Fatalf("8 accepted: %d %s %v", lv, scope, found)
	}
	// 2 refused of 8 (25 %): Strict; 1 of 8 (12.5 %): Some limits.
	legs := append(repeatLeg(6, sample(ok, now)), repeatLeg(2, sample(refused, now))...)
	if lv, _, _ := level(legs, "TOTAL_GOALS"); lv != 2 {
		t.Fatalf("25 %% refused: %d", lv)
	}
	legs = append(repeatLeg(7, sample(ok, now)), sample(refused, now))
	if lv, _, _ := level(legs, "TOTAL_GOALS"); lv != 1 {
		t.Fatalf("12.5 %% refused: %d", lv)
	}
	// Re-quotes (25 %) and slow confirmations (50 %) give Some limits.
	legs = append(repeatLeg(6, sample(ok, now)), repeatLeg(2, sample(placeObs{Result: "odds_changed"}, now))...)
	if lv, _, _ := level(legs, "TOTAL_GOALS"); lv != 1 {
		t.Fatalf("25 %% re-quoted: %d", lv)
	}
	slow := int64(measuredSlowMs)
	legs = append(repeatLeg(4, sample(ok, now)), repeatLeg(2, sample(placeObs{Result: "confirmed", Ms: &slow}, now))...)
	legs = append(legs, repeatLeg(2, sample(placeObs{Result: "unconfirmed"}, now))...)
	if lv, _, _ := level(legs, "TOTAL_GOALS"); lv != 1 {
		t.Fatalf("50 %% slow: %d", lv)
	}
	// A trimmed stake and a revealed maximum count as limited.
	legs = append(repeatLeg(6, sample(ok, now)), sample(placeObs{Result: "confirmed", Trimmed: true}, now), sample(placeObs{Result: "refused", MaxStake: 300}, now))
	if lv, _, _ := level(legs, "TOTAL_GOALS"); lv != 2 {
		t.Fatalf("trimmed + revealed: %d", lv)
	}
	// Errors, another agent, prematch and dry samples do not count.
	other := sample(refused, now)
	other.codeID = 8
	pre := sample(refused, now)
	pre.live = false
	legs = append(repeatLeg(7, sample(ok, now)), sample(placeObs{Result: "error"}, now), other, pre)
	if _, _, found := level(legs, "TOTAL_GOALS"); found {
		t.Fatal("errors, another agent's and prematch samples counted")
	}
	// Another market type: the sport scope, then the bookmaker scope.
	if lv, scope, found := level(legs[:0:0], "TOTAL_GOALS"); found {
		t.Fatalf("none: %d %s", lv, scope)
	}
	legs = append(repeatLeg(6, sample(ok, now)), repeatLeg(2, sample(refused, now))...)
	if lv, scope, _ := level(legs, "PUCK_LINE"); lv != 2 || scope != scopeSport {
		t.Fatalf("sport scope: %d %s", lv, scope)
	}
	foot := sample(refused, now)
	foot.sport, foot.marketType = "football", "TOTAL_GOALS"
	if lv, scope, _ := level(append(repeatLeg(6, sample(ok, now)), foot, foot), "PUCK_LINE"); lv != 2 || scope != scopeBook {
		t.Fatalf("bookmaker scope: %d %s", lv, scope)
	}
	// Decay: 14 days halves a sample; 8 samples 14 days old are 4 and not enough; older than 90 days count nothing.
	old := now - measuredHalfLife.Milliseconds()
	if _, _, found := level(repeatLeg(8, sample(ok, old)), "TOTAL_GOALS"); found {
		t.Fatal("8 half-weight samples were enough")
	}
	if _, _, found := level(repeatLeg(100, sample(ok, now-histWindow.Milliseconds()-1)), "TOTAL_GOALS"); found {
		t.Fatal("samples older than 90 days counted")
	}
	// Old refusals weigh less than fresh acceptances: 2 refused 28 days ago (0.5) of 8.5 → 5.9 %: Normal.
	legs = append(repeatLeg(8, sample(ok, now)), repeatLeg(2, sample(refused, now-2*measuredHalfLife.Milliseconds()))...)
	if lv, _, _ := level(legs, "TOTAL_GOALS"); lv != 0 {
		t.Fatalf("decayed refusals: %d", lv)
	}
}

func TestMeasuredCellsOf(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).UnixMilli()
	legs := append(repeatLeg(6, sample(placeObs{Result: "confirmed"}, now)), repeatLeg(2, sample(placeObs{Result: "refused"}, now))...)
	pre := sample(placeObs{Result: "confirmed"}, now)
	pre.live = false
	legs = append(legs, pre)
	cells := measuredCellsOf(legs, 7, now)
	js, _ := json.Marshal(cells)
	want := `[{"bookmaker":"fortuna","sport":"ice-hockey","marketType":"TOTAL_GOALS","live":false,"n":1,"limited":0,"requoted":0,"slow":0,"level":0,"scope":""},` +
		`{"bookmaker":"fortuna","sport":"ice-hockey","marketType":"TOTAL_GOALS","live":true,"n":8,"limited":0.25,"requoted":0,"slow":0,"level":2,"scope":"cell"}]`
	if string(js) != want {
		t.Fatalf("cells %s", js)
	}
	if c := measuredCellsOf(legs, 8, now); len(c) != 0 {
		t.Fatalf("another agent: %+v", c)
	}
}

// The leg's limit_level: a hand-set entry always wins (also at Normal); the measured level only with the switch on.
func TestLegLevel_IndexWinsAndSwitch(t *testing.T) {
	b := newBotHub(nil, nil)
	clk := &botClock{t: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	b.now = clk.now
	now := clk.now().UnixMilli()
	b.hist[1] = append(repeatLeg(6, sample(placeObs{Result: "confirmed"}, now)), repeatLeg(2, sample(placeObs{Result: "refused"}, now))...)
	line := 5.5
	o := &botOrder{userID: 1, info: orderInfo{Sport: "ice-hockey", MarketType: "TOTAL_GOALS", IsLive: true, Line: &line},
		legs: []storedLeg{{botLeg: botLeg{Bookmaker: "fortuna"}}, {botLeg: botLeg{Bookmaker: "tipsport"}}}}
	b.mu.Lock()
	defer b.mu.Unlock()
	if got := b.limitLevelsLocked(7, o); got != [2]int{0, 0} {
		t.Fatalf("switch off: %v", got)
	}
	b.settings[1] = accounts.BotSettings{LimitsJSON: `{"measured":true}`}
	if got := b.limitLevelsLocked(7, o); got != [2]int{0, 0} {
		t.Fatalf("switch on, the limit index not cached (unreadable): %v, want the levels as before 1b", got)
	}
	b.limits[7] = []limitEntry{}
	if got := b.limitLevelsLocked(7, o); got != [2]int{2, 0} {
		t.Fatalf("switch on: %v", got)
	}
	b.limits[7] = []limitEntry{{Bookmaker: "fortuna", Sport: "ice-hockey", MarketTypes: []string{"TOTAL_GOALS"}, Level: 0},
		{Bookmaker: "tipsport", Sport: "ice-hockey", MarketTypes: []string{"TOTAL_GOALS"}, Level: 1}}
	if got := b.limitLevelsLocked(7, o); got != [2]int{0, 1} {
		t.Fatalf("hand-set entries: %v", got)
	}
	if got := b.limitLevelsLocked(8, o); got != [2]int{0, 0} {
		t.Fatalf("another agent without samples: %v", got)
	}
}

// A live order's final event keeps each leg's place on the stored leg and in the history; a dry run adds nothing.
func TestHistory_FinalEventKeepsPlace(t *testing.T) {
	e := newAutoEnv(t, "C")
	e.agent(tipFortIdle...)
	e.controller(func(st *accounts.BotSettings) { st.DryRun = false })
	e.setAuto("live", "", "", `{"atOnce":1,"perDay":20,"stakePerDay":0,"gapSec":0,"books":[],"perBook":{}}`)
	o := e.sendNext(e.arb2("tennis-live:aa", "T", 1))
	id := o["order_id"].(string)
	e.event(`{"order_id":"` + id + `","event":"placed","legs":[` +
		`{"bookmaker":"tipsport","stake":500,"odds":2.1,"placed":true,"place":{"result":"confirmed","ms":4200}},` +
		`{"bookmaker":"fortuna","stake":500,"odds":2.1,"placed":true,"place":{"result":"weird"}}]}`)
	var legsJSON string
	if err := e.db.QueryRow(`SELECT legs_json FROM bot_orders WHERE id = ?`, id).Scan(&legsJSON); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legsJSON, `"place":{"result":"confirmed","ms":4200}`) || strings.Count(legsJSON, `"place"`) != 1 {
		t.Fatalf("legs_json %s", legsJSON)
	}
	e.bots.mu.Lock()
	h := e.bots.hist[e.userID]
	e.bots.mu.Unlock()
	if len(h) != 2 || h[0].place == nil || *h[0].place.Ms != 4200 || h[1].place != nil || !h[0].mayBeOn || h[0].sport != "tennis" ||
		h[0].sourceID != "sid-tipsport-OVER" || h[0].windowID != "tipsport-1" || h[0].eventID != "tennis-live:aa" {
		t.Fatalf("history %+v", h)
	}

	// A new gateway process reads the same history from the rows.
	b := newBotHub(newConnRegistry(), accounts.NewService(e.db, nil))
	b.now = e.clk.now
	b.loadHistory(e.userID)
	if got := b.hist[e.userID]; len(got) != 2 || got[0].place == nil || got[0].place.Result != "confirmed" || got[0].orderID != id {
		t.Fatalf("loaded %+v", got)
	}
}

// Orders that end before the history is loaded are merged into it once.
func TestHistory_PendingMerged(t *testing.T) {
	b := newBotHub(nil, nil)
	placed := true
	o := &botOrder{id: "o1", userID: 1, codeID: 7, legs: []storedLeg{{botLeg: botLeg{Bookmaker: "fortuna", Stake: 300}, WindowID: "fortuna-1", Placed: &placed}}}
	b.mu.Lock()
	b.histOnEndLocked(o, "placed", 1000)
	dry := &botOrder{id: "o2", userID: 1, codeID: 7, dryRun: true, legs: o.legs}
	b.histOnEndLocked(dry, "placed", 1000)
	if len(b.histPending[1]) != 1 {
		t.Fatalf("pending %+v", b.histPending[1])
	}
	b.mu.Unlock()
	b.loadHistory(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	if h := b.hist[1]; len(h) != 1 || h[0].orderID != "o1" || len(b.histPending[1]) != 0 {
		t.Fatalf("history %+v, pending %+v", h, b.histPending[1])
	}
	b.histOnEndLocked(&botOrder{id: "o3", userID: 1, codeID: 7, legs: o.legs}, "stopped", 2000)
	if h := b.hist[1]; len(h) != 2 || h[1].orderID != "o3" {
		t.Fatalf("after an end %+v", h)
	}
}

func TestLegMayBeOn(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		l     storedLeg
		state string
		want  bool
	}{
		{storedLeg{Placed: &yes}, "placed", true},
		{storedLeg{Placed: &no}, "placed", false},
		{storedLeg{Placed: &no}, "outcome_unknown", true},
		{storedLeg{}, "stopped", false},
		{storedLeg{}, "outcome_unknown", true},
		{storedLeg{Placed: &no, Released: true}, "outcome_unknown", false},
	}
	for i, c := range cases {
		if got := legMayBeOn(c.l, c.state); got != c.want {
			t.Errorf("case %d: %v, want %v", i, got, c.want)
		}
	}
}

// roomEnv is a hub with user 1's agent 7 (protocol 2: no balance check) and windows fortuna-1, fortuna-2, tipsport-1.
func roomEnv(t *testing.T, limitsJSON string) (*botHub, int64) {
	t.Helper()
	b := newBotHub(nil, nil)
	clk := &botClock{t: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	b.now = clk.now
	b.settings[1] = accounts.BotSettings{OrdersAtOnce: 1, LimitsJSON: limitsJSON}
	b.hist[1] = []histLeg{}
	b.agents[1] = map[int64]*botPresence{7: {client: &Client{send: make(chan []byte, 8)}, proto: 2, idleSince: map[string]time.Time{},
		windows: []botWindow{{ID: "fortuna-1", Bookmaker: "fortuna", Number: 1, State: "idle"}, {ID: "fortuna-2", Bookmaker: "fortuna", Number: 2, State: "idle"},
			{ID: "tipsport-1", Bookmaker: "tipsport", Number: 1, State: "idle"}}}}
	return b, clk.now().UnixMilli()
}

// roomOrder is an order of user 1 on match ev: tipsport OVER and fortuna UNDER 5.5, stake each.
func roomOrder(id, ev string, stake float64) *botOrder {
	line := 5.5
	return &botOrder{id: id, userID: 1, eventID: ev, state: orderWaiting, info: orderInfo{Sport: "ice-hockey", MarketType: "TOTAL_GOALS", Line: &line, IsLive: true},
		legs: []storedLeg{{botLeg: botLeg{Bookmaker: "tipsport", SourceID: "t-over", OutcomeID: "OVER", Stake: stake}},
			{botLeg: botLeg{Bookmaker: "fortuna", SourceID: "f-under", OutcomeID: "UNDER", Stake: stake}}}}
}

// staked is a history leg of agent 7's window on the fortuna UNDER selection of match ev.
func staked(window, ev, sourceID string, stake float64, ended int64) histLeg {
	return histLeg{orderID: "h", codeID: 7, windowID: window, book: "fortuna", sport: "ice-hockey", marketType: "TOTAL_GOALS", live: true, line: 5.5,
		eventID: ev, sourceID: sourceID, outcomeID: "UNDER", stake: stake, mayBeOn: true, ended: ended}
}

func TestStakeRoom_Room(t *testing.T) {
	b, now := roomEnv(t, `{"selectionCaps":{"fortuna":1000}}`)
	b.mu.Lock()
	defer b.mu.Unlock()
	o := roomOrder("o1", "ih:1", 500)
	sel := selOf(o, 1)
	room := func(window string) (float64, bool) { return b.roomLocked(1, 7, window, sel, o.id) }
	if r, lim := room("fortuna-1"); !lim || r != 1000 {
		t.Fatalf("nothing staked: %v %v", r, lim)
	}
	if r, lim := b.roomLocked(1, 7, "tipsport-1", selOf(o, 0), o.id); lim || r != 0 {
		t.Fatalf("no cap at tipsport: %v %v", r, lim)
	}
	notOn := staked("fortuna-1", "ih:1", "f-under", 900, now)
	notOn.mayBeOn = false
	b.hist[1] = []histLeg{
		staked("fortuna-1", "ih:1", "f-under", 300, now),             // by its id
		staked("fortuna-1", "ih:1", "f-under-prematch", 200, now),    // by the canonical selection
		staked("fortuna-1", "ih:2", "other", 400, now),               // another match
		staked("fortuna-2", "ih:1", "f-under", 600, now),             // another account
		staked("fortuna-1", "ih:1", "f-under", 700, now-73*3600_000), // older than 72 h
		notOn, // not on the bookmaker
	}
	if r, _ := room("fortuna-1"); r != 500 {
		t.Fatalf("fortuna-1: %v, want 1000 − 300 − 200", r)
	}
	if r, _ := room("fortuna-2"); r != 400 {
		t.Fatalf("fortuna-2: %v", r)
	}
	// A running order's leg counts; the order being picked does not.
	run := roomOrder("o2", "ih:1", 450)
	run.state, run.codeID = orderRunning, 7
	run.legs[1].WindowID = "fortuna-1"
	b.orders[run.id] = run
	if r, _ := room("fortuna-1"); r != 50 {
		t.Fatalf("with a running order: %v", r)
	}
	if r, _ := b.roomLocked(1, 7, "fortuna-1", sel, run.id); r != 500 {
		t.Fatalf("the order itself counted: %v", r)
	}
	delete(b.orders, run.id)
	// Never below 0.
	b.hist[1] = append(b.hist[1], staked("fortuna-1", "ih:1", "f-under", 5000, now))
	if r, _ := room("fortuna-1"); r != 0 {
		t.Fatalf("over the cap: %v", r)
	}
	// History not loaded: a cap gives 0, no cap no limit.
	delete(b.hist, 1)
	if r, lim := room("fortuna-1"); !lim || r != 0 {
		t.Fatalf("not loaded with a cap: %v %v", r, lim)
	}
	b.settings[1] = accounts.BotSettings{OrdersAtOnce: 1}
	if _, lim := room("fortuna-1"); lim {
		t.Fatal("not loaded without a cap is limited")
	}
}

// A revealed maximum is what was left at the reveal: later stakes on the selection reduce it; without a cap it limits too.
func TestStakeRoom_Reveal(t *testing.T) {
	b, now := roomEnv(t, "")
	b.mu.Lock()
	defer b.mu.Unlock()
	o := roomOrder("o1", "ih:1", 500)
	reveal := staked("fortuna-1", "ih:1", "f-under", 0, now-60_000)
	reveal.mayBeOn, reveal.place = false, &placeObs{Result: "refused", MaxStake: 400}
	b.hist[1] = []histLeg{staked("fortuna-1", "ih:1", "f-under", 1000, now-120_000), reveal, staked("fortuna-1", "ih:1", "f-under", 150, now)}
	if r, lim := b.roomLocked(1, 7, "fortuna-1", selOf(o, 1), o.id); !lim || r != 250 {
		t.Fatalf("reveal: %v %v, want 400 − 150", r, lim)
	}
	if _, lim := b.roomLocked(1, 7, "fortuna-2", selOf(o, 1), o.id); lim {
		t.Fatal("the reveal limited another account")
	}
	// With a cap the smaller room counts.
	b.settings[1] = accounts.BotSettings{OrdersAtOnce: 1, LimitsJSON: `{"selectionCaps":{"fortuna":1200}}`}
	if r, _ := b.roomLocked(1, 7, "fortuna-1", selOf(o, 1), o.id); r != 50 {
		t.Fatalf("cap and reveal: %v, want 1200 − 1150", r)
	}
}

// The window pick skips a window without the room; none has it: the order waits "No stake room at Fortuna (… Kč)".
func TestStakeRoom_PickAndWait(t *testing.T) {
	b, now := roomEnv(t, `{"selectionCaps":{"fortuna":1000}}`)
	b.mu.Lock()
	defer b.mu.Unlock()
	o := roomOrder("o1", "ih:1", 500)
	b.orders[o.id] = o
	b.hist[1] = []histLeg{staked("fortuna-1", "ih:1", "f-under", 600, now)}
	if _, p, wins := b.pickLocked(o, b.reservedLocked(1), nil); p == nil || wins != [2]string{"tipsport-1", "fortuna-2"} {
		t.Fatalf("pick %v", wins)
	}
	b.hist[1] = append(b.hist[1], staked("fortuna-2", "ih:1", "f-under", 700, now))
	if _, p, _ := b.pickLocked(o, b.reservedLocked(1), nil); p != nil {
		t.Fatal("picked a window without the room")
	}
	if r := b.waitReasonLocked(o); r != "No stake room at Fortuna (400 Kč)" {
		t.Fatalf("wait %q", r)
	}
	// Without a cap nothing changes.
	b.settings[1] = accounts.BotSettings{OrdersAtOnce: 1}
	if _, p, _ := b.pickLocked(o, b.reservedLocked(1), nil); p == nil {
		t.Fatal("no cap: not picked")
	}
}

func TestStakeRoom_FitRoom(t *testing.T) {
	b, now := roomEnv(t, `{"selectionCaps":{"fortuna":1000}}`)
	b.mu.Lock()
	defer b.mu.Unlock()
	o := roomOrder("o1", "ih:1", 500)
	b.hist[1] = []histLeg{staked("fortuna-1", "ih:1", "f-under", 800, now), staked("fortuna-2", "ih:1", "f-under", 700, now)}
	stakes := []float64{600, 500}
	if ok, leg, room := b.fitRoomLocked(o, stakes, 10); !ok || leg != 1 || room != 300 || stakes[0] != 360 || stakes[1] != 300 {
		t.Fatalf("fit: %v %d %v %v", ok, leg, room, stakes)
	}
	stakes = []float64{100, 200}
	if ok, leg, _ := b.fitRoomLocked(o, stakes, 10); !ok || leg != -1 || stakes[0] != 100 || stakes[1] != 200 {
		t.Fatalf("within the room: %v %d %v", ok, leg, stakes)
	}
	b.hist[1] = append(b.hist[1], staked("fortuna-2", "ih:1", "f-under", 300, now))
	if b.bestRoomLocked(o, 1) != 200 || !math.IsInf(b.bestRoomLocked(o, 0), 1) {
		t.Fatalf("best rooms %v %v", b.bestRoomLocked(o, 1), b.bestRoomLocked(o, 0))
	}
	b.hist[1] = append(b.hist[1], staked("fortuna-1", "ih:1", "f-under", 300, now))
	stakes = []float64{600, 500}
	if ok, _, room := b.fitRoomLocked(o, stakes, 10); ok || room != 0 {
		t.Fatalf("no room: %v %v %v", ok, room, stakes)
	}
}

// Auto mode sizes both stakes down to the room, and skips stake_room once there is none.
func TestAuto_StakeRoom(t *testing.T) {
	e := newAutoEnv(t, "B")
	e.agent(tipFortIdle...)
	e.setAuto("dry", "", "", `{"atOnce":2,"perDay":20,"stakePerDay":0,"gapSec":0,"books":[],"perBook":{}}`)
	e.controller(func(st *accounts.BotSettings) {
		st.OrdersAtOnce, st.LimitsJSON, st.OddsDrop = 2, `{"selectionCaps":{"fortuna":300}}`, "rearb"
	})
	e.bots.loadHistory(e.userID)
	e.bots.mu.Lock()
	e.bots.hist[e.userID] = []histLeg{{orderID: "h", codeID: e.codeID, windowID: "fortuna-1", book: "fortuna", sourceID: "sid-fortuna-UNDER",
		stake: 100, mayBeOn: true, ended: e.clk.now().UnixMilli()}}
	e.bots.mu.Unlock()
	o := e.sendNext(e.arb2("tennis-live:aa", "T", 1))
	legs := o["legs"].([]any)
	if legs[0].(map[string]any)["stake"] != 200.0 || legs[1].(map[string]any)["stake"] != 200.0 {
		t.Fatalf("stakes %v / %v, want 200 each", legs[0].(map[string]any)["stake"], legs[1].(map[string]any)["stake"])
	}
	// Sized to the room, it goes strict even in keep mode: keep mode would size it again from the full bankroll.
	if o["odds_drop"] != "strict" {
		t.Fatalf("odds_drop %v, want strict for an order sized to the room", o["odds_drop"])
	}
	// The running order took the rest of the room on the same selection.
	e.expect(e.arb2("tennis-live:bb", "T", 1), "stake_room", "No stake room at Fortuna: 0 < 500 Kč")
}

func TestMeasured_GetRoute(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	_, id := newBotCode(t, srv, token, "Home PC")
	_, otherID := newBotCode(t, srv, newUser(t, svc, "o@example.com", accounts.RoleUser), "Other")
	path := func(agent int64) string { return limitIndexPath(agent) + "/measured" }
	if s, b := limitIndexRequest(t, srv, "GET", path(id), token, ""); s != 200 || b != `{"measured":false,"cells":[]}` {
		t.Fatalf("empty: %d %s", s, b)
	}
	if s, _ := limitIndexRequest(t, srv, "GET", path(otherID), token, ""); s != 404 {
		t.Fatalf("another user's agent: %d", s)
	}
	putSettings(t, srv, token, `{"bookLimits":{"measured":true}}`)
	bots.mu.Lock()
	h := sample(placeObs{Result: "refused"}, bots.now().UnixMilli())
	h.codeID = id
	bots.hist[uid] = []histLeg{h}
	bots.mu.Unlock()
	s, b := limitIndexRequest(t, srv, "GET", path(id), token, "")
	if s != 200 || !strings.HasPrefix(b, `{"measured":true,"cells":[{"bookmaker":"fortuna","sport":"ice-hockey","marketType":"TOTAL_GOALS","live":true,"n":1,"limited":1,`) {
		t.Fatalf("one cell: %d %s", s, b)
	}
}

// With the defaults (no cap, no reveal) the stake room never limits and never walks the history or the running orders;
// an auto order within its room keeps keep mode.
func TestStakeRoom_DefaultsNoLimit(t *testing.T) {
	b, now := roomEnv(t, "")
	b.mu.Lock()
	o := roomOrder("o1", "ih:1", 500)
	b.orders[o.id] = o
	b.hist[1] = []histLeg{staked("fortuna-1", "ih:1", "f-under", 5000, now)}
	if b.roomMayLimitLocked(1, "fortuna", "tipsport") {
		t.Fatal("defaults: the room may limit")
	}
	if _, lim := b.roomLocked(1, 7, "fortuna-1", selOf(o, 1), ""); lim {
		t.Fatal("defaults: limited")
	}
	b.mu.Unlock()

	e := newAutoEnv(t, "B")
	e.agent(tipFortIdle...)
	e.setAuto("dry", "", "", `{"atOnce":2,"perDay":20,"stakePerDay":0,"gapSec":0,"books":[],"perBook":{}}`)
	e.controller(func(st *accounts.BotSettings) {
		st.OrdersAtOnce, st.LimitsJSON, st.OddsDrop = 2, `{"selectionCaps":{"fortuna":100000}}`, "rearb"
	})
	if got := e.sendNext(e.arb2("tennis-live:aa", "T", 1)); got["odds_drop"] != "rearb" {
		t.Fatalf("odds_drop %v, want rearb for an order within its room", got["odds_drop"])
	}
}

// A malformed place is dropped alone: the final event and its legs still count.
func TestHistory_MalformedPlaceKeepsEvent(t *testing.T) {
	e := newAutoEnv(t, "C")
	e.agent(tipFortIdle...)
	e.controller(func(st *accounts.BotSettings) { st.DryRun = false })
	e.setAuto("live", "", "", `{"atOnce":1,"perDay":20,"stakePerDay":0,"gapSec":0,"books":[],"perBook":{}}`)
	o := e.sendNext(e.arb2("tennis-live:aa", "T", 1))
	id := o["order_id"].(string)
	e.event(`{"order_id":"` + id + `","event":"placed","legs":[` +
		`{"bookmaker":"tipsport","stake":480,"odds":2.1,"placed":true,"place":{"result":"confirmed","ms":"soon"}},` +
		`{"bookmaker":"fortuna","stake":500,"odds":2.1,"placed":true,"place":[1]}]}`)
	var legsJSON string
	if err := e.db.QueryRow(`SELECT legs_json FROM bot_orders WHERE id = ?`, id).Scan(&legsJSON); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(legsJSON, `"place"`) || !strings.Contains(legsJSON, `"stake":480`) {
		t.Fatalf("legs_json %s", legsJSON)
	}
}

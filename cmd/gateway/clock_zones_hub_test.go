package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// fakeClocks is a clockSource with fixed readings per event.
type fakeClocks struct{ by map[string][]clockReading }

func (f *fakeClocks) Peek(ev string, _ int64) []clockReading { return f.by[ev] }
func (f *fakeClocks) Prefetch(context.Context, string)       {}

// statusProto posts the agent's windows with protocol proto (from 7 each window needs its balance: richIdle).
func (e *autoEnv) statusProto(proto int, windows ...string) {
	e.t.Helper()
	body := strings.Replace(p2Status("", windows...), `"proto":2`, fmt.Sprintf(`"proto":%d`, proto), 1)
	if s, b := postStatus(e.t, e.srv, e.code, body); s != 200 {
		e.t.Fatalf("status: %d %s", s, b)
	}
}

// nextOrder reads the agent's socket up to its next order message.
func nextOrder(t *testing.T, bot *websocket.Conn) map[string]any {
	t.Helper()
	for {
		m := readJSON(t, bot)
		if o, ok := m["order"].(map[string]any); ok && m["type"] == "order" {
			return o
		}
	}
}

// richIdle is tipsport-1 and fortuna-1 idle with a fresh balance (protocol 7+).
func (e *autoEnv) richIdle() []string {
	at := e.clk.now().UnixMilli()
	return []string{winBal("tipsport", 1, "idle", bal(100000, at)), winBal("fortuna", 1, "idle", bal(100000, at))}
}

const zonesFootball85 = `{"clockZones":{"football":[{"period":0,"from":85,"to":null}]}}`

func TestClockZones_PutAndRead(t *testing.T) {
	e := newAutoEnv(t, "A")
	if s, b := e.put(`{"clockZones":{"football":[{"period":0,"from":85,"to":null},{"period":1,"from":40,"to":null}],"tennis":[]}}`); s != 200 ||
		!strings.Contains(b, `"clockZones":{"football":[{"period":0,"from":85,"to":null},{"period":1,"from":40,"to":null}]}`) {
		t.Fatalf("PUT: %d %s", s, b)
	}
	if s, b := e.put(`{"mode":"off"}`); s != 200 || !strings.Contains(b, `"from":85`) {
		t.Fatalf("a PUT without the field keeps them: %d %s", s, b)
	}
	for _, bad := range []string{`{"clockZones":{"football":[{"period":0,"from":85,"to":80}]}}`, `{"clockZones":[1]}`,
		`{"clockZones":{"Football":[{"from":1}]}}`, `{"clockZones":{"football":[{"period":12,"from":1}]}}`} {
		if s, b := e.put(bad); s != 400 || !strings.Contains(b, "bad_auto") {
			t.Fatalf("%s: %d %s", bad, s, b)
		}
	}
	if s, b := e.put(`{"clockZones":{}}`); s != 200 || !strings.Contains(b, `"clockZones":{}`) {
		t.Fatalf("cleared: %d %s", s, b)
	}
	if got := autoSettingsOf(`{"mode":"log"}`); got.ClockZones == nil || len(got.ClockZones) != 0 {
		t.Fatalf("an older auto_json has no zones: %v", got.ClockZones)
	}
}

// Auto mode: a live arb of a zoned sport inside a zone or with its clock unknown is skipped; outside, the order goes
// only to a protocol-14 agent and carries the zones and the readings with their age. Other sports and prematch arbs
// are never checked.
func TestClockZones_AutoMode(t *testing.T) {
	e := newAutoEnv(t, "B")
	now := e.clk.now().UnixMilli()
	clocks := &fakeClocks{by: map[string][]clockReading{
		"football-live:in":  {{Book: "tipsport", Period: 2, ClockS: 86 * 60, At: now - 2_000}},
		"football-live:out": {{Book: "fortuna", Period: 2, ClockS: 70 * 60, At: now - 3_000}},
		"football-live:old": {{Book: "fortuna", Period: 2, ClockS: 70 * 60, At: now - 91_000}},
	}}
	e.bots.clocks = clocks
	e.agent(tipFortIdle...)
	e.setAuto("dry", "", "", "")
	if s, b := e.put(zonesFootball85); s != 200 {
		t.Fatalf("PUT zones: %d %s", s, b)
	}
	e.expect(e.arb2("football-live:in", "TOTAL_GOALS", 2.5), "clock_zone", "No-bet zone · Tipsport 86′ · from 85′")
	e.expect(e.arb2("football-live:none", "TOTAL_GOALS", 2.5), "clock_unknown", "No-bet zone · clock unknown")
	e.expect(e.arb2("football-live:old", "TOTAL_GOALS", 2.5), "clock_unknown", "No-bet zone · clock unknown")
	e.expect(e.arb2("football-live:out", "TOTAL_GOALS", 2.5), "no_agent", noZoneAgentText) // a protocol-2 agent
	if c := e.counts(); c["clock_zone"] != 1 || c["clock_unknown"] != 2 {
		t.Fatalf("counts %v", c)
	}

	e.statusProto(clockZoneProto, e.richIdle()...)
	e.eval(e.arb2("football-live:out", "TOTAL_GOALS", 2.5))
	if l := e.last(); l.Kind != "sent" {
		t.Fatalf("outside, protocol 14: %+v", l)
	}
	o := nextOrder(t, e.bot)
	js, _ := json.Marshal(map[string]any{"z": o["clock_zones"], "c": o["clocks"]})
	if want := `{"c":[{"age_ms":3000,"at":` + fmt.Sprint(now-3_000) + `,"book":"fortuna","clock_s":4200,"period":2}],"z":[{"from":85,"period":0,"to":null}]}`; string(js) != want {
		t.Fatalf("order zones\n got  %s\n want %s", js, want)
	}
	e.event(fmt.Sprintf(`{"order_id":%q,"event":"stopped","reason":"x"}`, o["order_id"]))

	// a sport without zones and a prematch arb carry nothing and are never checked
	e.clk.t = e.clk.t.Add(time.Hour)
	e.statusProto(clockZoneProto, e.richIdle()...)
	o = e.sendNext(e.arb2("tennis-live:t1", "TOTAL_GAMES", 22.5))
	if _, ok := o["clock_zones"]; ok {
		t.Fatalf("tennis order with zones: %v", o)
	}
}

// Orders by hand: inside a zone or with the clock unknown they go anyway, with the zone in the 202 answer and the
// order view, and without zones to the agent; outside they carry the zones.
func TestClockZones_HandOrders(t *testing.T) {
	e := newAutoEnv(t, "A")
	now := e.clk.now().UnixMilli()
	e.bots.clocks = &fakeClocks{by: map[string][]clockReading{
		"football-live:in":  {{Book: "tipsport", Period: 2, ClockS: 86 * 60, At: now}},
		"football-live:out": {{Book: "tipsport", Period: 2, ClockS: 60 * 60, At: now - 1_000}},
	}}
	e.agent(tipFortIdle...)
	e.statusProto(clockZoneProto, e.richIdle()...)
	e.controller(func(st *accounts.BotSettings) { st.OrdersAtOnce = 5 })
	if s, b := e.put(zonesFootball85); s != 200 {
		t.Fatalf("PUT zones: %d %s", s, b)
	}
	body := func(ev string, live bool) string {
		return fmt.Sprintf(`{"arb_key":"%s:TOTAL_GOALS:2.5","event_id":%q,"is_live":%v,"sport":"football","legs":[%s,%s]}`, ev, ev, live,
			legJSON("tipsport", "s1", 2.1, 100), legJSON("fortuna", "s2", 2.05, 102))
	}
	post := func(b string) (string, map[string]any) {
		t.Helper()
		s, r := postOrder(t, e.srv, e.token, b)
		var a struct {
			Zone string `json:"zone"`
		}
		if json.Unmarshal([]byte(r), &a); s != 202 {
			t.Fatalf("order: %d %s", s, r)
		}
		o := nextOrder(t, e.bot)
		e.event(fmt.Sprintf(`{"order_id":%q,"event":"stopped","reason":"x"}`, o["order_id"])) // frees the windows
		return a.Zone, o
	}
	zone, o := post(body("football-live:in", true))
	// football has a late part: the readings go along without the zones (the agent's late-game rules)
	if zone != "No-bet zone · Tipsport 86′ · from 85′" || o["clock_zones"] != nil || len(o["clocks"].([]any)) != 1 {
		t.Fatalf("inside: zone %q, order %v", zone, o)
	}
	var info string
	e.db.QueryRow(`SELECT info_json FROM bot_orders WHERE id = ?`, o["order_id"]).Scan(&info)
	if !strings.Contains(info, `"clockZone":"No-bet zone · Tipsport 86′ · from 85′"`) {
		t.Fatalf("info_json %s", info)
	}
	zone, o = post(body("football-live:unknown", true))
	if zone != "No-bet zone · clock unknown" || o["clock_zones"] != nil {
		t.Fatalf("unknown: zone %q, order %v", zone, o)
	}
	zone, o = post(body("football-live:out", true))
	if zone != "" || o["clock_zones"] == nil || len(o["clocks"].([]any)) != 1 {
		t.Fatalf("outside: zone %q, order %v", zone, o)
	}
	zone, o = post(body("football:pre", false))
	if zone != "" || o["clock_zones"] != nil {
		t.Fatalf("prematch: zone %q, order %v", zone, o)
	}
}

// The late-game rules (owner 2026-12-13): a live order of a sport with a late part carries the clock readings without
// any zones, to any agent (no protocol gate: an older agent ignores them), by hand and in auto mode. Ice hockey,
// tennis and prematch orders carry none.
func TestLateClocks_WithoutZones(t *testing.T) {
	e := newAutoEnv(t, "B")
	now := e.clk.now().UnixMilli()
	nfl := []clockReading{{Book: "synottip", Period: 4, ClockS: 50 * 60, At: now - 4_000}}
	e.bots.clocks = &fakeClocks{by: map[string][]clockReading{
		"american-football-live:nfl": nfl,
		"football-live:f1":           {{Book: "tipsport", Period: 2, ClockS: 86 * 60, At: now + 3_600_000 - 1_000}}, // read after the hour below
		"ice-hockey-live:h1":         {{Book: "tipsport", Period: 3, ClockS: 55 * 60, At: now - 1_000}},
		"football:pre":               {{Book: "tipsport", Period: 2, ClockS: 86 * 60, At: now + 3_600_000 - 1_000}},
	}}
	e.agent(tipFortIdle...) // protocol 2
	e.controller(func(st *accounts.BotSettings) { st.OrdersAtOnce = 5 })
	e.setAuto("dry", "", "", "")
	o := e.sendNext(e.arb2("american-football-live:nfl", "TOTAL_POINTS", 55.5))
	js, _ := json.Marshal(o["clocks"])
	if want := `[{"age_ms":4000,"at":` + fmt.Sprint(now-4_000) + `,"book":"synottip","clock_s":3000,"period":4}]`; string(js) != want || o["clock_zones"] != nil {
		t.Fatalf("auto NFL order clocks\n got  %s\n want %s (zones %v)", js, want, o["clock_zones"])
	}
	e.event(fmt.Sprintf(`{"order_id":%q,"event":"stopped","reason":"x"}`, o["order_id"]))
	e.clk.t = e.clk.t.Add(time.Hour)
	e.agent(tipFortIdle...)
	o = e.sendNext(e.arb2("ice-hockey-live:h1", "TOTAL_GOALS", 5.5))
	if _, ok := o["clocks"]; ok {
		t.Fatalf("ice hockey is never late: no clocks, got %v", o)
	}
	e.event(fmt.Sprintf(`{"order_id":%q,"event":"stopped","reason":"x"}`, o["order_id"]))
	e.setAuto("off", "", "", "")

	post := func(ev, sport string, live bool) map[string]any {
		t.Helper()
		b := fmt.Sprintf(`{"arb_key":"%s:TOTAL_GOALS:2.5","event_id":%q,"is_live":%v,"sport":%q,"legs":[%s,%s]}`, ev, ev, live, sport,
			legJSON("tipsport", "s1", 2.1, 100), legJSON("fortuna", "s2", 2.05, 102))
		if s, r := postOrder(t, e.srv, e.token, b); s != 202 || strings.Contains(r, `"zone"`) {
			t.Fatalf("order: %d %s", s, r)
		}
		o := nextOrder(t, e.bot)
		e.event(fmt.Sprintf(`{"order_id":%q,"event":"stopped","reason":"x"}`, o["order_id"]))
		return o
	}
	if o := post("football-live:f1", "football", true); o["clock_zones"] != nil || o["clocks"] == nil || len(o["clocks"].([]any)) != 1 {
		t.Fatalf("hand football order: %v", o)
	}
	if o := post("football:pre", "football", false); o["clocks"] != nil {
		t.Fatalf("prematch: %v", o)
	}
	if o := post("ice-hockey-live:h1", "ice-hockey", true); o["clocks"] != nil {
		t.Fatalf("hand hockey order: %v", o)
	}
}

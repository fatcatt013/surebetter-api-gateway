package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/arbfilter"
)

// ── ArbOpportunity deserialization ────────────────────────────────────────────

const fullOppJSON = `{
	"event_id":    "football:a1b2c3d4e5f6",
	"sport":       "football",
	"market_type": "MATCH_WINNER",
	"line":        0.0,
	"profit_pct":  2.5,
	"detected_at": 1000000,
	"name_home":   "arsenal",
	"name_away":   "chelsea",
	"league":      "premier league",
	"market_name": "zapas",
	"start_time":  1775030400000,
	"stakes": [
		{"bookmaker":"betano","outcome_id":"HOME","decimal_odds":2.10,"stake_pct":0.476},
		{"bookmaker":"fortuna","outcome_id":"AWAY","decimal_odds":3.50,"stake_pct":0.286}
	]
}`

func TestArbOpportunity_AllFieldsDeserialized(t *testing.T) {
	var opp ArbOpportunity
	if err := json.Unmarshal([]byte(fullOppJSON), &opp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if opp.NameHome != "arsenal" {
		t.Errorf("NameHome = %q, want arsenal", opp.NameHome)
	}
	if opp.NameAway != "chelsea" {
		t.Errorf("NameAway = %q, want chelsea", opp.NameAway)
	}
	if opp.Sport != "football" {
		t.Errorf("Sport = %q, want football", opp.Sport)
	}
	if opp.Line != 0.0 {
		t.Errorf("Line = %v, want 0.0", opp.Line)
	}
	if opp.League != "premier league" {
		t.Errorf("League = %q, want premier league", opp.League)
	}
	if opp.MarketName != "zapas" {
		t.Errorf("MarketName = %q, want zapas", opp.MarketName)
	}
	if opp.StartTime != 1775030400000 {
		t.Errorf("StartTime = %d, want 1775030400000", opp.StartTime)
	}
}

// source_id (the bookmaker's own selection id) must survive the gateway's
// unmarshal → re-marshal, or the browser extension cannot locate the selection.
func TestStakeAllocation_SourceIDRelayed(t *testing.T) {
	in := `{"bookmaker":"betano","outcome_id":"DRAW","decimal_odds":3.65,"stake_pct":27.4,"source_id":"10309227780","source_market_ref":"ufo:mtyp:00-00"}`
	var s StakeAllocation
	if err := json.Unmarshal([]byte(in), &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, _ := json.Marshal(s)
	var back map[string]any
	_ = json.Unmarshal(out, &back)
	if back["source_id"] != "10309227780" {
		t.Errorf("source_id = %v, want 10309227780 (re-marshalled: %s)", back["source_id"], out)
	}
	if back["source_market_ref"] != "ufo:mtyp:00-00" {
		t.Errorf("source_market_ref = %v, want ufo:mtyp:00-00 (re-marshalled: %s)", back["source_market_ref"], out)
	}
}

// fair_odds (the leg's consensus fair odds, bots rule 2) must survive the gateway's
// unmarshal → re-marshal: a number stays that number, null or absent becomes null.
func TestStakeAllocation_FairOddsRelayed(t *testing.T) {
	for in, want := range map[string]any{
		`{"bookmaker":"tipsport","outcome_id":"OVER","decimal_odds":2.3,"stake_pct":45.9,"fair_odds":1.9741}`: 1.9741,
		`{"bookmaker":"tipsport","outcome_id":"OVER","decimal_odds":2.3,"stake_pct":45.9,"fair_odds":null}`:   nil,
		`{"bookmaker":"tipsport","outcome_id":"OVER","decimal_odds":2.3,"stake_pct":45.9}`:                    nil,
	} {
		var s StakeAllocation
		if err := json.Unmarshal([]byte(in), &s); err != nil {
			t.Fatalf("unmarshal %s: %v", in, err)
		}
		out, _ := json.Marshal(s)
		var back map[string]any
		_ = json.Unmarshal(out, &back)
		got, present := back["fair_odds"]
		if !present || got != want {
			t.Errorf("%s → fair_odds = %v (present %v), want %v (re-marshalled: %s)", in, got, present, want, out)
		}
	}
}

// The match state (arb, every stake, every alternative) survives the unmarshal → re-marshal, stays absent when the
// engine leaves it out, and reaches the Telegram notifier and auto mode (toFilterArb).
func TestArbOpportunity_MatchStateRelayed(t *testing.T) {
	alt := `{"bookmaker":"betano","decimal_odds":4,"label":"Away","market_name":"Zápas","match_url":"","odds_updated_at":5,"fair_odds":null,` +
		`"match_state":"interrupted","match_state_text":"Přerušeno","match_state_since":1795775570000}`
	stake := `{"bookmaker":"kingsbet","outcome_id":"AWAY","decimal_odds":4.1,"stake_pct":24.8,"fair_odds":null,"match_state":"break",` +
		`"match_state_text":"Přestávka (1:2)","match_state_since":1795775570466,"alternatives":[` + alt + `]}`
	in := `{"event_id":"e","sport":"football-live","stakes":[` + stake + `],"match_state":"break","match_state_text":"Přestávka (1:2)",` +
		`"match_state_since":1795775570466}`
	var opp ArbOpportunity
	if err := json.Unmarshal([]byte(in), &opp); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(opp)
	var back struct {
		MatchState      string `json:"match_state"`
		MatchStateText  string `json:"match_state_text"`
		MatchStateSince int64  `json:"match_state_since"`
		Stakes          []struct {
			MatchState      string `json:"match_state"`
			MatchStateText  string `json:"match_state_text"`
			MatchStateSince int64  `json:"match_state_since"`
			Alternatives    []struct {
				MatchState      string `json:"match_state"`
				MatchStateText  string `json:"match_state_text"`
				MatchStateSince int64  `json:"match_state_since"`
			} `json:"alternatives"`
		} `json:"stakes"`
	}
	_ = json.Unmarshal(out, &back)
	if back.MatchState != "break" || back.MatchStateText != "Přestávka (1:2)" || back.MatchStateSince != 1795775570466 || len(back.Stakes) != 1 {
		t.Fatalf("arb match state lost: %s", out)
	}
	if s := back.Stakes[0]; s.MatchState != "break" || s.MatchStateText != "Přestávka (1:2)" || s.MatchStateSince != 1795775570466 ||
		len(s.Alternatives) != 1 || s.Alternatives[0].MatchState != "interrupted" || s.Alternatives[0].MatchStateText != "Přerušeno" ||
		s.Alternatives[0].MatchStateSince != 1795775570000 {
		t.Fatalf("stake match state lost: %s", out)
	}

	var bare ArbOpportunity
	_ = json.Unmarshal([]byte(`{"event_id":"e","stakes":[{"bookmaker":"kingsbet","alternatives":[{"bookmaker":"betano"}]}]}`), &bare)
	if out, _ := json.Marshal(bare); strings.Contains(string(out), "match_state") {
		t.Errorf("an absent match state must stay absent: %s", out)
	}

	ta := toTelegramArb(opp)
	fa := toFilterArb(opp)
	for name, a := range map[string]arbfilter.Arb{"telegram": ta, "filter": fa} {
		if a.MatchState != "break" || a.MatchStateText != "Přestávka (1:2)" || a.MatchStateSince != 1795775570466 ||
			a.Stakes[0].MatchState != "break" || a.Stakes[0].MatchStateSince != 1795775570466 ||
			a.Stakes[0].Alternatives[0].MatchState != "interrupted" || a.Stakes[0].Alternatives[0].MatchStateText != "Přerušeno" {
			t.Errorf("%s arb = %+v", name, a)
		}
	}
}

// alternatives (the other books' prices for the leg's outcome) survive the gateway's
// unmarshal → re-marshal field for field, stay absent when the engine left them out, and
// reach the Telegram notifier for its re-pick.
func TestStakeAllocation_AlternativesRelayed(t *testing.T) {
	alt := `{"bookmaker":"betano","decimal_odds":4,"label":"Away","market_name":"Zápas","match_url":"https://b/m","odds_updated_at":1775037276100,"source_id":"77","source_market_ref":"ufo:1","fair_odds":3.9}`
	alt2 := `{"bookmaker":"tipsport","decimal_odds":3.2,"label":"Away","market_name":"Vítěz","match_url":"","odds_updated_at":5,"fair_odds":null}`
	in := `{"bookmaker":"kingsbet","outcome_id":"AWAY","decimal_odds":4.1,"stake_pct":24.8,"fair_odds":null,"alternatives":[` + alt + `,` + alt2 + `]}`
	var s StakeAllocation
	if err := json.Unmarshal([]byte(in), &s); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(s)
	var back struct {
		Alternatives []json.RawMessage `json:"alternatives"`
	}
	_ = json.Unmarshal(out, &back)
	if len(back.Alternatives) != 2 {
		t.Fatalf("alternatives lost: %s", out)
	}
	for i, want := range []string{alt, alt2} {
		var w, g map[string]any
		_ = json.Unmarshal([]byte(want), &w)
		_ = json.Unmarshal(back.Alternatives[i], &g)
		if len(w) != len(g) {
			t.Fatalf("alternative %d = %s, want %s", i, back.Alternatives[i], want)
		}
		for k, v := range w {
			if g[k] != v {
				t.Errorf("alternative %d %s = %v, want %v", i, k, g[k], v)
			}
		}
	}

	var bare StakeAllocation
	_ = json.Unmarshal([]byte(`{"bookmaker":"kingsbet","outcome_id":"AWAY","decimal_odds":4.1,"stake_pct":24.8}`), &bare)
	if out, _ := json.Marshal(bare); strings.Contains(string(out), "alternatives") {
		t.Errorf("absent alternatives must stay absent: %s", out)
	}

	ta := toTelegramArb(ArbOpportunity{Stakes: []StakeAllocation{s}})
	if q := ta.Stakes[0].Alternatives; len(q) != 2 || q[0].Bookmaker != "betano" || q[0].DecimalOdds != 4 || q[0].MatchURL != "https://b/m" {
		t.Errorf("telegram alternatives = %+v", q)
	}
}

// ── oppStateKey ───────────────────────────────────────────────────────────────

func TestOppStateKey_NoLine(t *testing.T) {
	opp := ArbOpportunity{EventID: "football:abc123", MarketType: "MATCH_WINNER", Line: 0.0}
	got := oppStateKey(opp)
	want := "football:abc123:MATCH_WINNER:0.00"
	if got != want {
		t.Errorf("oppStateKey = %q, want %q", got, want)
	}
}

func TestOppStateKey_WithLine(t *testing.T) {
	opp := ArbOpportunity{EventID: "football:abc123", MarketType: "TOTAL_GOALS", Line: 2.5}
	got := oppStateKey(opp)
	want := "football:abc123:TOTAL_GOALS:2.50"
	if got != want {
		t.Errorf("oppStateKey = %q, want %q", got, want)
	}
}

// ── Hub.ApplyOpportunity ──────────────────────────────────────────────────────

func TestHub_ApplyOpportunity_StoresUnderCompositeKey(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	var opp ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &opp)

	hub.ApplyOpportunity(opp)

	hub.stateMu.RLock()
	defer hub.stateMu.RUnlock()
	key := "football:a1b2c3d4e5f6:MATCH_WINNER:0.00"
	if _, ok := hub.state[key]; !ok {
		t.Errorf("hub.state missing key %q; got keys: %v", key, stateKeys(hub.state))
	}
}

func TestHub_MultipleMarketsPerEvent_BothStored(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	opp1 := ArbOpportunity{EventID: "football:abc", MarketType: "MATCH_WINNER", Line: 0.0}
	opp2 := ArbOpportunity{EventID: "football:abc", MarketType: "TOTAL_GOALS", Line: 2.5}

	hub.ApplyOpportunity(opp1)
	hub.ApplyOpportunity(opp2)

	hub.stateMu.RLock()
	defer hub.stateMu.RUnlock()
	if len(hub.state) != 2 {
		t.Errorf("hub.state has %d entries, want 2 — markets for same event should not overwrite each other", len(hub.state))
	}
}

func TestHub_ApplyOpportunity_PatchPathUsesCompositeKey(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	opp := ArbOpportunity{EventID: "football:abc123", MarketType: "MATCH_WINNER", Line: 0.0}

	op := hub.ApplyOpportunity(opp)

	want := "/arb/football:abc123:MATCH_WINNER:0.00"
	if op.Path != want {
		t.Errorf("patch path = %q, want %q", op.Path, want)
	}
}

func TestHub_Snapshot_OnlySerializesArbOpportunity(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	var opp ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &opp)
	hub.ApplyOpportunity(opp)

	snap := hub.Snapshot()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(snap, &raw); err != nil {
		t.Fatalf("snapshot is not a valid JSON object: %v", err)
	}
	entry, ok := raw["football:a1b2c3d4e5f6:MATCH_WINNER:0.00"]
	if !ok {
		t.Fatal("snapshot missing composite key football:a1b2c3d4e5f6:MATCH_WINNER:0.00")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(entry, &fields); err != nil {
		t.Fatalf("snapshot entry is not a valid JSON object: %v", err)
	}
	if _, has := fields["lastSeen"]; has {
		t.Error("snapshot entry must not contain lastSeen field from arbEntry wrapper")
	}
	if _, has := fields["event_id"]; !has {
		t.Error("snapshot entry must contain event_id from ArbOpportunity")
	}
}

// ── Hub.evictStale ───────────────────────────────────────────────────────────

func TestHub_EvictStale_ExpiredEntryRemovedAndRemoveOpReturned(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	var opp ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &opp)
	hub.ApplyOpportunity(opp)

	// Backdate lastSeen to simulate an expired entry
	key := "football:a1b2c3d4e5f6:MATCH_WINNER:0.00"
	hub.stateMu.Lock()
	e := hub.state[key]
	e.lastSeen = time.Now().Add(-200 * time.Second)
	hub.state[key] = e
	hub.stateMu.Unlock()

	ops := hub.evictStale(120*time.Second, 120*time.Second)

	if len(ops) != 1 {
		t.Fatalf("want 1 remove op, got %d", len(ops))
	}
	if ops[0].Op != "remove" {
		t.Errorf("op.Op = %q, want remove", ops[0].Op)
	}
	wantPath := "/arb/football:a1b2c3d4e5f6:MATCH_WINNER:0.00"
	if ops[0].Path != wantPath {
		t.Errorf("op.Path = %q, want %q", ops[0].Path, wantPath)
	}
	hub.stateMu.RLock()
	_, still := hub.state[key]
	hub.stateMu.RUnlock()
	if still {
		t.Error("evicted entry must be deleted from hub.state")
	}
}

func TestHub_EvictStale_FreshEntryNotEvicted(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	var opp ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &opp)
	hub.ApplyOpportunity(opp)

	ops := hub.evictStale(120*time.Second, 120*time.Second)

	if len(ops) != 0 {
		t.Fatalf("fresh entry must not be evicted, got %d ops", len(ops))
	}
	hub.stateMu.RLock()
	_, ok := hub.state["football:a1b2c3d4e5f6:MATCH_WINNER:0.00"]
	hub.stateMu.RUnlock()
	if !ok {
		t.Error("fresh entry must remain in hub.state after eviction sweep")
	}
}

func TestHub_EvictStale_InvalidatesSnapshotCache(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	var opp ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &opp)
	hub.ApplyOpportunity(opp)
	// Warm the snapshot cache
	_ = hub.Snapshot()
	hub.stateMu.RLock()
	cachePopulated := hub.snapshotCache != nil
	hub.stateMu.RUnlock()
	if !cachePopulated {
		t.Fatal("precondition: snapshot cache should be populated after Snapshot()")
	}

	// Backdate and evict
	key := "football:a1b2c3d4e5f6:MATCH_WINNER:0.00"
	hub.stateMu.Lock()
	e := hub.state[key]
	e.lastSeen = time.Now().Add(-200 * time.Second)
	hub.state[key] = e
	hub.stateMu.Unlock()

	hub.evictStale(120*time.Second, 120*time.Second)

	hub.stateMu.RLock()
	cacheNil := hub.snapshotCache == nil
	hub.stateMu.RUnlock()
	if !cacheNil {
		t.Error("evictStale must set snapshotCache to nil after removing entries")
	}
}

func TestHub_EvictStale_LiveUsesShorterTTLThanPrematch(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})

	// A prematch arb and a live arb, both last seen 20s ago.
	var pre ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &pre) // sport "football", prematch
	hub.ApplyOpportunity(pre)

	var live ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &live)
	live.Sport = "tennis-live"
	live.EventID = "tennis-live:aaaabbbbcccc"
	hub.ApplyOpportunity(live)

	backdate := func(key string) {
		hub.stateMu.Lock()
		e := hub.state[key]
		e.lastSeen = time.Now().Add(-20 * time.Second)
		hub.state[key] = e
		hub.stateMu.Unlock()
	}
	preKey := oppStateKey(pre)
	liveKey := oppStateKey(live)
	backdate(preKey)
	backdate(liveKey)

	// prematchTTL 120s (keeps the 20s-old prematch), liveTTL 8s (evicts the live one).
	ops := hub.evictStale(120*time.Second, 8*time.Second)

	if len(ops) != 1 {
		t.Fatalf("want exactly 1 remove op (the live arb), got %d", len(ops))
	}
	if ops[0].Path != "/arb/"+liveKey {
		t.Errorf("evicted path = %q, want %q", ops[0].Path, "/arb/"+liveKey)
	}
	hub.stateMu.RLock()
	_, liveStill := hub.state[liveKey]
	_, preStill := hub.state[preKey]
	hub.stateMu.RUnlock()
	if liveStill {
		t.Error("live arb older than liveTTL must be evicted")
	}
	if !preStill {
		t.Error("prematch arb younger than prematchTTL must be retained")
	}
}

func TestHub_RemoveOpportunity_DropsPresentKeyAndReturnsRemoveOp(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	var opp ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &opp)
	hub.ApplyOpportunity(opp)
	_ = hub.Snapshot() // warm cache

	op, ok := hub.RemoveOpportunity(opp)
	if !ok {
		t.Fatal("RemoveOpportunity must report ok=true for a present key")
	}
	if op.Op != "remove" || op.Path != "/arb/"+oppStateKey(opp) {
		t.Errorf("unexpected remove op: %+v", op)
	}
	hub.stateMu.RLock()
	_, still := hub.state[oppStateKey(opp)]
	cacheNil := hub.snapshotCache == nil
	hub.stateMu.RUnlock()
	if still {
		t.Error("removed key must be deleted from state")
	}
	if !cacheNil {
		t.Error("RemoveOpportunity must invalidate the snapshot cache")
	}
}

func TestHub_RemoveOpportunity_AbsentKeyIsNoOp(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	var opp ArbOpportunity
	json.Unmarshal([]byte(fullOppJSON), &opp)

	_, ok := hub.RemoveOpportunity(opp) // never applied
	if ok {
		t.Error("RemoveOpportunity on an absent key must report ok=false (no broadcast)")
	}
}

func TestOppStateKey_PlayerNameDisambiguates(t *testing.T) {
	base := ArbOpportunity{EventID: "tennis-live:abc123", MarketType: "GAME_HANDICAP", Line: 1.5}
	a := base
	a.PlayerName = "duckworth"
	b := base
	b.PlayerName = "dedura-palomero"

	if oppStateKey(a) == oppStateKey(b) {
		t.Fatalf("distinct players must yield distinct keys; both = %q", oppStateKey(a))
	}
	if want := "tennis-live:abc123:GAME_HANDICAP:duckworth:1.50"; oppStateKey(a) != want {
		t.Errorf("key = %q, want %q", oppStateKey(a), want)
	}
	// A playerless market keeps the 3-part key (backward compatible).
	none := base
	if want := "tennis-live:abc123:GAME_HANDICAP:1.50"; oppStateKey(none) != want {
		t.Errorf("playerless key = %q, want %q", oppStateKey(none), want)
	}
}

func TestHub_ApplyOpportunity_PlayerArbsDoNotCollide(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	base := ArbOpportunity{EventID: "tennis-live:abc123", MarketType: "GAME_HANDICAP", Line: 1.5, ProfitPct: 2.0}
	a := base
	a.PlayerName = "duckworth"
	b := base
	b.PlayerName = "dedura-palomero"

	hub.ApplyOpportunity(a)
	hub.ApplyOpportunity(b)

	hub.stateMu.RLock()
	n := len(hub.state)
	hub.stateMu.RUnlock()
	if n != 2 {
		t.Fatalf("two distinct player arbs must both be stored, got %d entries", n)
	}
}

// ── helpers ───────────────────────────────────────────────────────────────────

func stateKeys(m map[string]arbEntry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// ev_fair_odds / ev_books (the app's EV number) reach /ws clients on stakes and alternatives; absent stays absent.
func TestStakeAllocation_EvFieldsRelayed(t *testing.T) {
	in := `{"bookmaker":"betano","outcome_id":"OVER","decimal_odds":2.3,"stake_pct":45.9,"fair_odds":null,"ev_fair_odds":2.1,"ev_books":1,` +
		`"alternatives":[{"bookmaker":"fortuna","decimal_odds":2.2,"label":"o","market_name":"m","match_url":"","odds_updated_at":1,"fair_odds":null,"ev_fair_odds":2.05,"ev_books":2}]}`
	var s StakeAllocation
	if err := json.Unmarshal([]byte(in), &s); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(s)
	var back map[string]any
	_ = json.Unmarshal(out, &back)
	alt := back["alternatives"].([]any)[0].(map[string]any)
	if back["ev_fair_odds"] != 2.1 || back["ev_books"] != 1.0 || alt["ev_fair_odds"] != 2.05 || alt["ev_books"] != 2.0 {
		t.Fatalf("ev fields lost: %s", out)
	}
	out, _ = json.Marshal(StakeAllocation{Bookmaker: "x"})
	if strings.Contains(string(out), "ev_") {
		t.Fatalf("absent ev fields must stay absent: %s", out)
	}
}

// score / score_check (live match stats) reach /ws clients on stakes, alternatives and the arb; absent stays absent.
func TestScoreFieldsRelayed(t *testing.T) {
	in := `{"event_id":"e","sport":"football","market_type":"MATCH_WINNER","line":0,"profit_pct":1,"detected_at":1,` +
		`"stakes":[{"bookmaker":"betano","outcome_id":"HOME","decimal_odds":2.1,"stake_pct":50,"match_url":"","odds_updated_at":1,"fair_odds":null,` +
		`"score":{"home":1,"away":0,"period":2,"clock_s":600,"read_at":5},` +
		`"alternatives":[{"bookmaker":"fortuna","decimal_odds":2.2,"label":"h","market_name":"m","match_url":"","odds_updated_at":1,"fair_odds":null,"score":{"home":1,"away":1,"read_at":6}}]}],` +
		`"score_check":{"disagree":true,"since":7,"provisional":true}}`
	var o ArbOpportunity
	if err := json.Unmarshal([]byte(in), &o); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(o)
	var back map[string]any
	_ = json.Unmarshal(out, &back)
	leg := back["stakes"].([]any)[0].(map[string]any)
	sc := leg["score"].(map[string]any)
	alt := leg["alternatives"].([]any)[0].(map[string]any)["score"].(map[string]any)
	chk := back["score_check"].(map[string]any)
	if sc["home"] != 1.0 || sc["period"] != 2.0 || sc["clock_s"] != 600.0 || sc["read_at"] != 5.0 ||
		alt["home"] != 1.0 || alt["away"] != 1.0 || alt["read_at"] != 6.0 ||
		chk["disagree"] != true || chk["since"] != 7.0 || chk["provisional"] != true {
		t.Fatalf("score fields lost: %s", out)
	}
	if _, ok := alt["period"]; ok {
		t.Fatalf("absent period must stay absent: %s", out)
	}
	out, _ = json.Marshal(StakeAllocation{Bookmaker: "x"})
	if strings.Contains(string(out), `"score"`) {
		t.Fatalf("absent score must stay absent: %s", out)
	}
	out, _ = json.Marshal(ArbOpportunity{EventID: "e"})
	if strings.Contains(string(out), `"score_check"`) || strings.Contains(string(out), `"goal_recent"`) {
		t.Fatalf("absent score_check / goal_recent must stay absent: %s", out)
	}
}

// goal_recent (after a goal) reaches /ws clients verbatim, survives the re-pick and goes into the score snapshot.
func TestGoalRecentRelayed(t *testing.T) {
	in := `{"event_id":"e","sport":"football-live","market_type":"TOTAL_GOALS","line":2.5,"profit_pct":1,"detected_at":1,` +
		`"stakes":[{"bookmaker":"betano","outcome_id":"OVER","decimal_odds":2.1,"stake_pct":50,"match_url":"","odds_updated_at":1,"fair_odds":null,` +
		`"alternatives":[{"bookmaker":"fortuna","decimal_odds":2.2,"label":"o","market_name":"m","match_url":"","odds_updated_at":1,"fair_odds":null}]},` +
		`{"bookmaker":"tipsport","outcome_id":"UNDER","decimal_odds":2.1,"stake_pct":50,"match_url":"","odds_updated_at":1,"fair_odds":null}],` +
		`"goal_recent":{"since":1000,"until":31000,"behind":["fortuna"]}}`
	var o ArbOpportunity
	if err := json.Unmarshal([]byte(in), &o); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(o)
	if !strings.Contains(string(out), `"goal_recent":{"since":1000,"until":31000,"behind":["fortuna"]}`) {
		t.Fatalf("goal_recent lost: %s", out)
	}
	a := toFilterArb(o)
	r, ok := arbfilter.Repick(a, []string{"fortuna", "tipsport"})
	if !ok || r.Stakes[0].Bookmaker != "fortuna" || r.GoalRecent == nil || r.GoalRecent.Since != 1000 {
		t.Fatalf("re-pick: %+v", r)
	}
	if !arbfilter.AfterGoal(r, 50_000) || arbfilter.AfterGoal(a, 50_000) || !arbfilter.AfterGoal(a, 31_000) {
		t.Fatal("after a goal: the re-picked arb has the behind book, the engine's does not past until")
	}
	if snap := scoreSnapshot(o); !strings.Contains(snap, `"goal_recent":{"since":1000,"until":31000,"behind":["fortuna"]}`) {
		t.Fatalf("snapshot: %s", snap)
	}
}

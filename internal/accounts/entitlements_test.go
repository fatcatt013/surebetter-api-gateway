package accounts

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

func ms(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }

func TestEffectiveState(t *testing.T) {
	const now = int64(1_000_000_000)
	grace := 5 * 24 * time.Hour
	g := grace.Milliseconds()
	none := sql.NullInt64{}
	for _, c := range []struct {
		name          string
		stored        string
		end, cancelAt sql.NullInt64
		want          string
		entitled      bool
	}{
		{"free without end", StateFree, none, none, StateFree, true},
		{"free before its end", StateFree, ms(now + 1), none, StateFree, true},
		{"free at its end", StateFree, ms(now), none, StateExpired, false},
		{"trialing in the trial", StateTrialing, ms(now + 1), none, StateTrialing, true},
		{"trialing after the trial, in grace", StateTrialing, ms(now - 1), none, StatePastDue, true},
		{"trialing past grace", StateTrialing, ms(now - g), none, StateExpired, false},
		{"active in the period", StateActive, ms(now + 1), none, StateActive, true},
		{"active after the period, in grace", StateActive, ms(now - g + 1), none, StatePastDue, true},
		{"active past grace", StateActive, ms(now - g - 1), none, StateExpired, false},
		{"active, cancel ahead", StateActive, ms(now + 10), ms(now + 10), StateCancels, true},
		{"active, cancel reached", StateActive, ms(now + 10), ms(now), StateExpired, false},
		{"past due in grace", StatePastDue, ms(now - 1), none, StatePastDue, true},
		{"past due past grace", StatePastDue, ms(now - g), none, StateExpired, false},
		{"expired", StateExpired, none, none, StateExpired, false},
		{"cancelled", StateCancelled, none, none, StateCancelled, false},
		{"unknown", "paused", none, none, StateExpired, false},
	} {
		got := effectiveState(c.stored, c.end, c.cancelAt, now, grace)
		if got != c.want || entitledState(got) != c.entitled {
			t.Errorf("%s: %s (entitled %v), want %s (%v)", c.name, got, entitledState(got), c.want, c.entitled)
		}
	}
	if entitledState(StateNone) {
		t.Error("no subscription is not entitled")
	}
}

func TestEntitlements_KeysAndJSON(t *testing.T) {
	e := parseEntitlements("statistics,arbs_prematch,nonsense,bots")
	if e != EntArbsPrematch|EntBots|EntStatistics {
		t.Fatalf("parsed %b", e)
	}
	b, _ := json.Marshal(e)
	if string(b) != `["arbs_prematch","bots","statistics"]` {
		t.Fatalf("json %s", b)
	}
	if b, _ := json.Marshal(Entitlements(0)); string(b) != `[]` {
		t.Fatalf("empty json %s", b)
	}
	if b, _ := json.Marshal(EntAll); string(b) != `["arbs_prematch","arbs_live","value_bets","extension","telegram_alerts","bots","statistics"]` {
		t.Fatalf("all json %s", b)
	}
	if !e.Has(EntBots) || e.Has(EntBots|EntArbsLive) || !e.Has(0) {
		t.Fatal("Has")
	}
	if k, ok := EntitlementOf("value_bets"); !ok || k != EntValueBets {
		t.Fatal("EntitlementOf value_bets")
	}
	if _, ok := EntitlementOf("everything"); ok {
		t.Fatal("EntitlementOf an unknown key")
	}
	for in, want := range map[string]time.Duration{"5": 5 * 24 * time.Hour, " 0 ": 0, "": 5 * 24 * time.Hour, "-1": 5 * 24 * time.Hour, "x": 5 * 24 * time.Hour} {
		if got := graceOf(in); got != want {
			t.Errorf("graceOf(%q) = %v, want %v", in, got, want)
		}
	}
}

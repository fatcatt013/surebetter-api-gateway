package telegram

import (
	"encoding/json"
	"testing"
)

func TestValidate_AcceptsValidAndDisabled(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if err := (BotConfig{}).Validate(); err != nil {
		t.Fatalf("disabled empty config rejected: %v", err)
	}
}

func TestValidate_AcceptsMatchStates(t *testing.T) {
	for _, m := range []string{"", "all", "hide_break", "hide_interrupted"} {
		c := validConfig()
		c.Filter.MatchState = m
		if err := c.Validate(); err != nil {
			t.Errorf("match_state %q rejected: %v", m, err)
		}
	}
}

// only_stopped and the legacy only_interrupted are the bots' auto mode's (Bots › Auto), not the Telegram bot's.
func TestValidate_RejectsAutoOnlyMatchStates(t *testing.T) {
	for _, m := range []string{"only_stopped", "only_interrupted"} {
		c := validConfig()
		c.Filter.MatchState = m
		if err := c.Validate(); err == nil {
			t.Errorf("match_state %s accepted", m)
		}
	}
}

// A config stored with only_interrupted (before it became auto-mode only) loads as all.
func TestLoad_OnlyInterruptedReadsAsAll(t *testing.T) {
	store := newMemStore()
	store.cfg = validConfig()
	store.cfg.Filter.MatchState = "only_interrupted"
	n, _ := newTestNotifier(t, store, nil)
	if got := n.Config().Filter.MatchState; got != "all" {
		t.Fatalf("match_state = %q, want all", got)
	}
	store.cfg.Filter.MatchState = "hide_break"
	if n, _ = newTestNotifier(t, store, nil); n.Config().Filter.MatchState != "hide_break" {
		t.Fatalf("hide_break not kept: %q", n.Config().Filter.MatchState)
	}
}

func TestValidate_RejectsBadFields(t *testing.T) {
	cases := map[string]func(c *BotConfig){
		"no preset":    func(c *BotConfig) { c.Preset = nil },
		"empty preset": func(c *BotConfig) { c.Preset = &PresetRef{} },
		"live state":   func(c *BotConfig) { c.Filter.LiveState = "sometimes" },
		"min age":      func(c *BotConfig) { c.Filter.MinAgeSec = -1 },
		"three leg":    func(c *BotConfig) { c.Filter.ThreeLeg = "sometimes" },
		"match state":  func(c *BotConfig) { c.Filter.MatchState = "only_break" },
		"mode":         func(c *BotConfig) { c.Bankroll.Mode = "yolo" },
		"split total":  func(c *BotConfig) { c.Bankroll.Total = 0 },
		"maxleg max":   func(c *BotConfig) { c.Bankroll.Mode = "maxleg"; c.Bankroll.MaxLeg = 0 },
		"currency":     func(c *BotConfig) { c.Bankroll.Currency = "USD" },
		"rounding":     func(c *BotConfig) { c.Bankroll.Rounding = 5 },
	}
	for name, mutate := range cases {
		c := validConfig()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: Validate() = nil, want an error", name)
		}
	}
}

func TestNormalize_FillsBlockedMarkets(t *testing.T) {
	var c BotConfig
	c.Normalize()
	raw, _ := json.Marshal(c.Filter)
	var back map[string]any
	_ = json.Unmarshal(raw, &back)
	if _, ok := back["blocked_markets"].(map[string]any); !ok {
		t.Fatalf("blocked_markets = %v, want {}", back["blocked_markets"])
	}
	if c.Filter.ThreeLeg != "include" {
		t.Fatalf("three_leg = %q, want include (configs stored before it existed)", c.Filter.ThreeLeg)
	}
}

func TestBotConfig_JSONRoundTrip_KeepsNullVsEmptyBookmakers(t *testing.T) {
	var c BotConfig
	_ = json.Unmarshal([]byte(`{"filter":{"bookmakers":[],"sports":null}}`), &c)
	if c.Filter.Bookmakers == nil || len(c.Filter.Bookmakers) != 0 {
		t.Fatalf("[] must decode to an empty, non-nil slice")
	}
	if c.Filter.Sports != nil {
		t.Fatalf("null must decode to nil")
	}
}

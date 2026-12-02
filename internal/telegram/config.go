package telegram

import (
	"errors"
	"fmt"
	"slices"

	"github.com/surebetter/api-gateway/internal/arbfilter"
)

// botMatchStates are the match_state values the Telegram bot takes ("" = all). arbfilter's only_stopped (and the legacy
// only_interrupted) are for the bots' auto mode only (set on the app's Bots › Auto page), never the Telegram bot's preset.
var botMatchStates = []string{"", "all", "hide_break", "hide_interrupted"}

// PresetRef names the frontend filter preset the bot follows.
type PresetRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Filter is the frontend FilterState as the bot applies it (arbfilter.Filter).
type Filter = arbfilter.Filter

// Bankroll mirrors the frontend BankrollSettings (arbfilter.Bankroll).
type Bankroll = arbfilter.Bankroll

// DefaultBankroll matches the frontend DEFAULT_BANKROLL; used for the test message when no config is stored.
var DefaultBankroll = Bankroll{Mode: "split", Total: 10000, MaxLeg: 3000, Currency: "CZK", Rounding: 1}

// BotConfig is stored in Redis (telegram:bot_config) and edited through PUT /api/telegram/config.
type BotConfig struct {
	Enabled  bool       `json:"enabled"`
	Preset   *PresetRef `json:"preset"`
	Filter   Filter     `json:"filter"`
	Bankroll Bankroll   `json:"bankroll"`
	// KeepMessages: an ended arb's message stays in the chat (edited to GONE) instead of being deleted. Switched
	// off again, every kept message is deleted (the live ones stay). A PUT without the field keeps the stored value.
	KeepMessages bool  `json:"keep_messages"`
	UpdatedAt    int64 `json:"updated_at"`
	UpdatedBy    int64 `json:"updated_by,omitempty"` // user id of the admin who saved it (0 = unknown); set by the server
}

// ValidationError marks a config the caller got wrong (HTTP 400), as opposed to a storage failure.
type ValidationError struct{ Err error }

func (e *ValidationError) Error() string { return e.Err.Error() }
func (e *ValidationError) Unwrap() error { return e.Err }

// Normalize fills the nil map so the stored JSON says {} like the frontend payload, and defaults a
// missing three_leg (configs stored before it existed) to "include", which keeps the frontend's
// "is the server copy up to date?" comparison exact.
func (c *BotConfig) Normalize() {
	if c.Filter.ThreeLeg == "" {
		c.Filter.ThreeLeg = "include"
	}
	if c.Filter.BlockedMarkets == nil {
		c.Filter.BlockedMarkets = map[string][]string{}
	}
}

// Validate checks an enabled config. A disabled config is always accepted (it may be empty).
func (c BotConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.Preset == nil || c.Preset.ID == "" {
		return errors.New("an enabled config needs a preset")
	}
	switch c.Filter.LiveState {
	case "all", "live", "prematch":
	default:
		return fmt.Errorf("filter.live_state %q: want all, live or prematch", c.Filter.LiveState)
	}
	if !slices.Contains(botMatchStates, c.Filter.MatchState) {
		return fmt.Errorf("filter.match_state %q: want all, hide_break or hide_interrupted", c.Filter.MatchState)
	}
	if c.Filter.ThreeLeg != "include" && c.Filter.ThreeLeg != "exclude" {
		return fmt.Errorf("filter.three_leg %q: want include or exclude", c.Filter.ThreeLeg)
	}
	if c.Filter.MinAgeSec < 0 {
		return errors.New("filter.min_age_sec must be >= 0")
	}
	b := c.Bankroll
	switch b.Mode {
	case "split":
		if b.Total <= 0 {
			return errors.New("bankroll.total must be > 0 in split mode")
		}
	case "maxleg":
		if b.MaxLeg <= 0 {
			return errors.New("bankroll.max_leg must be > 0 in maxleg mode")
		}
	default:
		return fmt.Errorf("bankroll.mode %q: want split or maxleg", b.Mode)
	}
	if b.Currency != "CZK" && b.Currency != "EUR" {
		return fmt.Errorf("bankroll.currency %q: want CZK or EUR", b.Currency)
	}
	if b.Rounding != 1 && b.Rounding != 10 && b.Rounding != 100 {
		return fmt.Errorf("bankroll.rounding %d: want 1, 10 or 100", b.Rounding)
	}
	return nil
}

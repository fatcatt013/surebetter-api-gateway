// Package arbfilter is the app's arb filter, re-pick and stake sizing ported to Go, shared by the
// Telegram arbs bot (internal/telegram) and the bots' automatic mode (cmd/gateway bot_auto*.go).
// Ports: filterArbs steps 2–7 (surebetter-frontend util/apply-filters.ts), repickArb (util/repick.ts)
// and computeStakes / losesAfterRounding (util/bankroll.ts). Keep each in step with the app.
package arbfilter

// Arb is the gateway's ArbOpportunity (cmd/gateway/main.go) reduced to the fields the filter, the
// re-pick, the stakes and the Telegram notifier read. The JSON tags are what the Telegram notifier
// persists (telegram:messages); the fields the Telegram path never sets are omitempty, so that JSON
// is unchanged.
type Arb struct {
	EventID         string  `json:"event_id"`
	Sport           string  `json:"sport"`
	MarketType      string  `json:"market_type"`
	Line            float64 `json:"line"`
	ProfitPct       float64 `json:"profit_pct"`
	Stakes          []Stake `json:"stakes"`
	DetectedAt      int64   `json:"detected_at"`
	FirstDetectedAt int64   `json:"first_detected_at"`
	LastChangedAt   int64   `json:"last_changed_at"`
	NameHome        string  `json:"name_home"`
	NameAway        string  `json:"name_away"`
	League          string  `json:"league"`
	MarketName      string  `json:"market_name"`
	StartTime       int64   `json:"start_time"`
	// MatchState, MatchStateText, MatchStateSince: the match's state ("running", "break", "interrupted",
	// "unknown"; "" = unknown), the book's own text and since when (ms) — the arb's (the engine's pick among the
	// stakes; Repick picks again among the re-picked stakes). Read by the filter's match_state step (with the
	// stakes' states).
	MatchState      string `json:"match_state,omitempty"`
	MatchStateText  string `json:"match_state_text,omitempty"`
	MatchStateSince int64  `json:"match_state_since,omitempty"`
	// ScoreCheck: do the legs' books agree on the score (the engine's score_check); nil = absent. Information only.
	ScoreCheck *ScoreCheck `json:"score_check,omitempty"`
	// GoalRecent: the engine's "after a goal" (goal.go); nil = not after a goal. A re-pick keeps it (its Behind
	// covers every book of the group). Read by the auto mode's skipAfterGoal option only.
	GoalRecent *GoalRecent `json:"goal_recent,omitempty"`
}

// ScoreCheck is the arb engine's ScoreCheck (provisional thresholds, display only): whether the legs' books disagree
// on the score; since (ms) is when the disagreeing reads stood side by side. The gateway's ScoreCheck is this type.
type ScoreCheck struct {
	Disagree    bool   `json:"disagree"`
	Since       *int64 `json:"since,omitempty"`
	Provisional bool   `json:"provisional"`
}

// Stake is one leg of an arb.
type Stake struct {
	Bookmaker   string  `json:"bookmaker"`
	OutcomeID   string  `json:"outcome_id"`
	Label       string  `json:"label"`
	DecimalOdds float64 `json:"decimal_odds"`
	StakePct    float64 `json:"stake_pct"` // percent, e.g. 49.03
	MatchURL    string  `json:"match_url"`
	MarketName  string  `json:"market_name"` // the bookmaker's own market label for this leg
	// SourceID, SourceMarketRef and FairOdds are what a bot order needs of the leg (the
	// bookmaker's selection id, its market container id, the consensus fair odds; nil = none).
	// The Telegram path leaves them empty.
	SourceID        string    `json:"source_id,omitempty"`
	SourceMarketRef string    `json:"source_market_ref,omitempty"`
	FairOdds        *float64  `json:"fair_odds,omitempty"`
	EvFairOdds      *float64  `json:"ev_fair_odds,omitempty"`
	EvBooks         *int      `json:"ev_books,omitempty"`
	Score           *LegScore `json:"score,omitempty"`
	// Alternatives: the other bookmakers' prices for this outcome, best first (the engine's
	// stakes[].alternatives). Read only by Repick; a re-picked arb carries none.
	Alternatives []Quote `json:"alternatives,omitempty"`
	// MatchState, MatchStateText, MatchStateSince: the match's state at this leg's bookmaker (see Arb).
	MatchState      string `json:"match_state,omitempty"`
	MatchStateText  string `json:"match_state_text,omitempty"`
	MatchStateSince int64  `json:"match_state_since,omitempty"`
}

// Quote is another bookmaker's price for a stake's outcome; the fields mean what Stake's do.
type Quote struct {
	Bookmaker       string    `json:"bookmaker"`
	Label           string    `json:"label"`
	DecimalOdds     float64   `json:"decimal_odds"`
	MatchURL        string    `json:"match_url"`
	MarketName      string    `json:"market_name"`
	SourceID        string    `json:"source_id,omitempty"`
	SourceMarketRef string    `json:"source_market_ref,omitempty"`
	FairOdds        *float64  `json:"fair_odds,omitempty"`
	EvFairOdds      *float64  `json:"ev_fair_odds,omitempty"`
	EvBooks         *int      `json:"ev_books,omitempty"`
	MatchState      string    `json:"match_state,omitempty"`
	MatchStateText  string    `json:"match_state_text,omitempty"`
	MatchStateSince int64     `json:"match_state_since,omitempty"`
	Score           *LegScore `json:"score,omitempty"`
}

// LegScore is the arb engine's LegScore: a book's score for a leg, oriented to the arb's name_home/name_away
// (period and clock_s omitted when unknown; read_at the ms epoch of the read). The gateway's LegScore is this type.
type LegScore struct {
	Home   int   `json:"home"`
	Away   int   `json:"away"`
	Period *int  `json:"period,omitempty"`
	ClockS *int  `json:"clock_s,omitempty"`
	ReadAt int64 `json:"read_at"`
}

// FirstSeen is the ms epoch the arb was first detected (first_detected_at, else detected_at, else 0).
func (a Arb) FirstSeen() int64 {
	if a.FirstDetectedAt != 0 {
		return a.FirstDetectedAt
	}
	return a.DetectedAt
}

// Filter is the app's FilterState as a server applies it (the Telegram bot's preset, the bots'
// auto settings). `markets` is pre-resolved by the app into BlockedMarkets (base sport → canonical
// market types it blocks); `sort` is dropped. A nil slice means "don't constrain"; an empty,
// non-nil Bookmakers slice keeps nothing (as in the UI).
type Filter struct {
	Bookmakers     []string            `json:"bookmakers"`
	Sports         []string            `json:"sports"`
	LiveState      string              `json:"live_state"`  // all | live | prematch
	MatchState     string              `json:"match_state"` // "" | all | hide_break | hide_interrupted | only_stopped | only_interrupted (the last two auto mode only)
	ProfitMin      *float64            `json:"profit_min"`
	ProfitMax      *float64            `json:"profit_max"`
	MinAgeSec      int                 `json:"min_age_sec"`
	ThreeLeg       string              `json:"three_leg"` // include | exclude: arbs with 3+ legs
	BlockedMarkets map[string][]string `json:"blocked_markets"`
}

// Bankroll mirrors the app's BankrollSettings (snake_case).
type Bankroll struct {
	Mode       string  `json:"mode"` // split | maxleg
	Total      float64 `json:"total"`
	MaxLeg     float64 `json:"max_leg"`
	Currency   string  `json:"currency"` // CZK | EUR
	AnchorBook *string `json:"anchor_book"`
	Rounding   int     `json:"rounding"` // 1 | 10 | 100
}

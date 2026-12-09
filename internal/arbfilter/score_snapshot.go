package arbfilter

import "encoding/json"

type snapLeg struct {
	Book      string    `json:"book"`
	OutcomeID string    `json:"outcome_id"`
	Odds      float64   `json:"odds"`
	FairOdds  *float64  `json:"fair_odds"`
	EvFair    *float64  `json:"ev_fair_odds"`
	EvBooks   *int      `json:"ev_books"`
	Score     *LegScore `json:"score"`
}

type snap struct {
	At         int64       `json:"at"`
	Profit     float64     `json:"profit"`
	ScoreCheck *ScoreCheck `json:"score_check"`
	GoalRecent *GoalRecent `json:"goal_recent,omitempty"`
	Legs       []snapLeg   `json:"legs"`
}

// HasScore: the arb carries a score_check, a goal_recent or at least one leg score.
func HasScore(a Arb) bool {
	if a.ScoreCheck != nil || a.GoalRecent != nil {
		return true
	}
	for _, s := range a.Stakes {
		if s.Score != nil {
			return true
		}
	}
	return false
}

// ScoreSnapshot is the arb's odds, fair odds and scores at time at (ms) as JSON for the score studies
// (telegram_sent_arbs.score_json, bot_orders.score_json, live_arb_log); "" when the arb carries no score data.
func ScoreSnapshot(a Arb, at int64) string {
	if !HasScore(a) {
		return ""
	}
	s := snap{At: at, Profit: a.ProfitPct, ScoreCheck: a.ScoreCheck, GoalRecent: a.GoalRecent, Legs: make([]snapLeg, len(a.Stakes))}
	for i, k := range a.Stakes {
		s.Legs[i] = snapLeg{k.Bookmaker, k.OutcomeID, k.DecimalOdds, k.FairOdds, k.EvFairOdds, k.EvBooks, k.Score}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	return string(b)
}

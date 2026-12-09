package arbfilter

import "slices"

// GoalRecent is the arb engine's goal_recent (live match stats, census 2026-12-09): the arb is "after a goal".
// Since is the earliest book's read_at (ms) of the event's newest score change, Until = Since + the engine's base
// window (30 s), Behind the books of the arb's group (stakes and alternatives) still showing another score, each
// only within its own lag cap. The engine sends it only while Until has not passed or Behind is not empty;
// omitted otherwise. Display and the auto mode's skipAfterGoal option only; the gateway's GoalRecent is this type.
type GoalRecent struct {
	Since  int64    `json:"since"`
	Until  int64    `json:"until"`
	Behind []string `json:"behind"`
}

// AfterGoal: a's goal_recent holds for its own stakes at nowMs — nowMs <= Until, or one of a's stake books is in
// Behind (a re-picked arb at books that left the behind book out is after a goal only for the base window).
func AfterGoal(a Arb, nowMs int64) bool {
	g := a.GoalRecent
	if g == nil {
		return false
	}
	if nowMs <= g.Until {
		return true
	}
	for _, s := range a.Stakes {
		if slices.Contains(g.Behind, s.Bookmaker) {
			return true
		}
	}
	return false
}

// GoalBehind is the stake books of a that are in its goal_recent's Behind, in stake order (nil without one).
func GoalBehind(a Arb) []string {
	if a.GoalRecent == nil {
		return nil
	}
	var out []string
	for _, s := range a.Stakes {
		if slices.Contains(a.GoalRecent.Behind, s.Bookmaker) && !slices.Contains(out, s.Bookmaker) {
			out = append(out, s.Bookmaker)
		}
	}
	return out
}

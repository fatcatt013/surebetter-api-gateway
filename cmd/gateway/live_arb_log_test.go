package main

import (
	"testing"
	"time"
)

func scoredArb(profit float64, disagree bool) ArbOpportunity {
	return ArbOpportunity{EventID: "e", Sport: "football-live", MarketType: "TOTAL", Line: 2.5, ProfitPct: profit,
		Stakes:     []StakeAllocation{{Bookmaker: "a", OutcomeID: "OVER", DecimalOdds: 2.1, Score: &LegScore{Home: 1}}, {Bookmaker: "b", OutcomeID: "UNDER", DecimalOdds: 2.1}},
		ScoreCheck: &ScoreCheck{Disagree: disagree}}
}

func TestLiveArbLog_TracksAndEnds(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newLiveArbLog(nil)
	l.now = func() time.Time { return now }
	l.observe("k", scoredArb(1, true), false, false)
	now = now.Add(5 * time.Second)
	l.observe("k", scoredArb(3, false), false, false)
	now = now.Add(5 * time.Second)
	l.observe("k", scoredArb(2, false), false, false)
	if len(l.ops) != 1 {
		t.Fatalf("one insert queued within 30 s, got %d", len(l.ops))
	}
	l.observe("k", scoredArb(2, false), true, false)
	if len(l.ops) != 2 || len(l.tracks) != 0 {
		t.Fatalf("ops %d tracks %d after removal", len(l.ops), len(l.tracks))
	}
	<-l.ops
	end := <-l.ops
	r := end.row
	if r.EndReason != "removed" || r.MaxProfit != 3 || r.FirstProfit != 1 || r.Updates != 3 || r.DisagreeMs != 5000 || r.Sport != "football" {
		t.Fatalf("row %+v", r)
	}
}

func TestLiveArbLog_SkipsNoScoreAndPrematch(t *testing.T) {
	l := newLiveArbLog(nil)
	a := scoredArb(1, false)
	a.ScoreCheck, a.Stakes[0].Score = nil, nil
	l.observe("k", a, false, false)
	p := scoredArb(1, false)
	p.Sport = "football"
	l.observe("p", p, false, false)
	if len(l.ops) != 0 || len(l.tracks) != 0 {
		t.Fatalf("ops %d tracks %d", len(l.ops), len(l.tracks))
	}
}

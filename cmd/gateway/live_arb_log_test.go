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
	if len(l.ops) != 1 || len(l.tracks) != 1 {
		t.Fatalf("the end waits for the rejoin window: ops %d tracks %d", len(l.ops), len(l.tracks))
	}
	removedAt := now
	now = now.Add(liveLogRejoin + time.Second)
	l.sweep()
	if len(l.ops) != 2 || len(l.tracks) != 0 {
		t.Fatalf("ops %d tracks %d after removal", len(l.ops), len(l.tracks))
	}
	<-l.ops
	end := <-l.ops
	r := end.row
	if r.EndedAt != removedAt.UnixMilli() {
		t.Fatalf("ended at %d, want the removal %d", r.EndedAt, removedAt.UnixMilli())
	}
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

func TestLiveArbLog_RedetectionWithinWindowContinuesRow(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newLiveArbLog(nil)
	l.now = func() time.Time { return now }
	l.observe("k", scoredArb(1, true), false, false)
	now = now.Add(5 * time.Second)
	l.observe("k", scoredArb(1, true), true, false)
	now = now.Add(20 * time.Second)
	l.observe("k", scoredArb(4, true), false, false) // back: same row, the 20 s gap not counted as disagreeing
	now = now.Add(5 * time.Second)
	l.observe("k", scoredArb(2, false), false, false)
	l.sweep()
	if len(l.tracks) != 1 || len(l.ops) != 2 { // the insert, then the 30 s write: one row (one seq)
		t.Fatalf("tracks %d ops %d", len(l.tracks), len(l.ops))
	}
	now = now.Add(time.Second)
	l.observe("k", scoredArb(2, false), true, false)
	now = now.Add(liveLogRejoin + time.Second)
	l.observe("k", scoredArb(3, false), false, false) // too late: the old row ends, a new one starts
	if len(l.ops) != 4 || len(l.tracks) != 1 {
		t.Fatalf("ops %d tracks %d", len(l.ops), len(l.tracks))
	}
	ops := []liveLogOp{<-l.ops, <-l.ops, <-l.ops, <-l.ops}
	if ops[0].seq != ops[1].seq || ops[1].seq != ops[2].seq || ops[3].seq == ops[2].seq {
		t.Fatalf("seqs %d %d %d %d", ops[0].seq, ops[1].seq, ops[2].seq, ops[3].seq)
	}
	// updates at 0, 25 and 30 s; disagreeing 25→30 s only (the gap while removed is not counted)
	if r := ops[2].row; r.EndReason != "removed" || r.MaxProfit != 4 || r.Updates != 3 || r.DisagreeMs != 5000 {
		t.Fatalf("row %+v", r)
	}
}

package arbfilter

import (
	"slices"
	"testing"
)

// Shared rounding vectors: the same table is in surebetter-frontend src/app/util/bankroll.spec.ts
// ("computeStakes rounding search (shared vectors)"); a change here needs the same change there. ProfitPct is 3.756.
func TestComputeStakes_RoundingVectors(t *testing.T) {
	cases := []struct {
		name     string
		odds     []float64
		pct      []float64 // nil: weights from 1/odds
		books    []string
		mode     string
		amount   float64 // total (split) or max leg (maxleg)
		anchor   string
		rounding int
		stakes   []float64
		profit   float64
		favIdx   int
	}{
		{"example 400 / 10", []float64{1.67, 2.75}, nil, []string{"betano", "synottip"}, "maxleg", 400, "", 10, []float64{380, 230}, 23, 0},
		{"example 2000 / 10", []float64{1.67, 2.75}, nil, []string{"betano", "synottip"}, "maxleg", 2000, "", 10, []float64{1990, 1210}, 123, 0},
		{"example 2000 / 100", []float64{1.67, 2.75}, nil, []string{"betano", "synottip"}, "maxleg", 2000, "", 100, []float64{1800, 1100}, 106, 0},
		{"3-leg max 500 / 10", []float64{2.6, 3.7, 3.4}, nil, []string{"tipsport", "betano", "fortuna"}, "maxleg", 500, "", 10, []float64{500, 350, 380}, 62, 0},
		{"3-leg split 1000 / 100", []float64{2.6, 3.7, 3.4}, nil, []string{"tipsport", "betano", "fortuna"}, "split", 1000, "", 100, []float64{400, 300, 300}, 20, -1},
		{"anchor on the longer odds", []float64{1.9, 2.2}, nil, []string{"tipsport", "betano"}, "maxleg", 1000, "betano", 100, []float64{700, 600}, 20, 1},
		{"lopsided 1.15 / 11", []float64{1.15, 11}, nil, []string{"tipsport", "betano"}, "maxleg", 1000, "", 10, []float64{950, 100}, 43, 0},
		{"near-equal 2.04 / 2.06", []float64{2.06, 2.04}, nil, []string{"tipsport", "betano"}, "maxleg", 1000, "", 10, []float64{990, 1000}, 49, 1},
		{"stake_pct off the odds", []float64{2.04, 2.06}, []float64{49.9, 50.1}, []string{"tipsport", "betano"}, "maxleg", 1000, "", 10, []float64{1000, 1000}, 40, 0},
		{"split 1000 / 10", []float64{1.67, 2.75}, nil, []string{"betano", "synottip"}, "split", 1000, "", 10, []float64{620, 380}, 35, -1},
		{"split 10000 / 10, 33.34 / 66.66", []float64{3, 1.5}, []float64{33.34, 66.66}, []string{"tipsport", "betano"}, "split", 10000, "", 10, []float64{3330, 6660}, 0, -1},
		{"max not a step multiple", []float64{1.8, 2.35}, nil, []string{"tipsport", "betano"}, "maxleg", 455, "", 10, []float64{430, 330}, 14, 0},
		{"stake_pct weights / 100", []float64{2.1, 2}, []float64{48.78, 51.22}, []string{"tipsport", "betano"}, "maxleg", 3000, "", 100, []float64{2400, 2500}, 100, 1},
		{"max below one step", []float64{1.67, 2.75}, nil, []string{"betano", "synottip"}, "maxleg", 90, "", 100, []float64{0, 0}, 0, -1},
		{"split below one step", []float64{2.05, 2.05}, nil, []string{"tipsport", "betano"}, "split", 5, "", 10, []float64{0, 0}, 0, -1},
		{"whole units unchanged", []float64{1.67, 2.75}, nil, []string{"betano", "synottip"}, "maxleg", 400, "", 1, []float64{400, 243}, 24, 0},
	}
	for _, c := range cases {
		a := Arb{ProfitPct: 3.756}
		for i, o := range c.odds {
			s := Stake{Bookmaker: c.books[i], DecimalOdds: o}
			if c.pct != nil {
				s.StakePct = c.pct[i]
			}
			a.Stakes = append(a.Stakes, s)
		}
		b := Bankroll{Mode: c.mode, Rounding: c.rounding}
		if c.mode == "split" {
			b.Total = c.amount
		} else {
			b.MaxLeg = c.amount
		}
		if c.anchor != "" {
			b.AnchorBook = &c.anchor
		}
		p := ComputeStakes(a, b)
		total := 0.0
		for _, s := range c.stakes {
			total += s
		}
		if !slices.Equal(p.Stakes, c.stakes) || p.Total != total || p.Profit != c.profit || p.FavIdx != c.favIdx {
			t.Errorf("%s: got %v total %v profit %v fav %d, want %v total %v profit %v fav %d", c.name, p.Stakes, p.Total, p.Profit, p.FavIdx, c.stakes, total, c.profit, c.favIdx)
		}
		if c.mode == "maxleg" && c.anchor == "" && slices.Max(p.Stakes) > c.amount {
			t.Errorf("%s: a leg above the max: %v", c.name, p.Stakes)
		}
		if c.mode == "split" && p.Total > c.amount {
			t.Errorf("%s: total %v above the bankroll %v", c.name, p.Total, c.amount)
		}
	}
}

// A rounded plan's profit and ROI come from its worst payout; LosesAfterRounding reads that profit.
func TestComputeStakes_RoundedProfitAndLoss(t *testing.T) {
	a := Arb{ProfitPct: 3.756, Stakes: []Stake{{Bookmaker: "betano", DecimalOdds: 1.67}, {Bookmaker: "synottip", DecimalOdds: 2.75}}}
	p := ComputeStakes(a, Bankroll{Mode: "maxleg", MaxLeg: 400, Rounding: 10})
	if p.Profit != 23 || p.ROI < 3.688 || p.ROI > 3.689 { // 380 × 1.67 = 634.6, 230 × 2.75 = 632.5 → 22.5 on 610
		t.Fatalf("plan %+v", p)
	}
	losing := Arb{Stakes: []Stake{{Bookmaker: "a", DecimalOdds: 1.8, StakePct: 55}, {Bookmaker: "b", DecimalOdds: 2.2, StakePct: 45}}}
	if !LosesAfterRounding(losing, Bankroll{Mode: "maxleg", MaxLeg: 3090, Rounding: 100}) {
		t.Fatal("a losing rounded plan must lose after rounding")
	}
	if LosesAfterRounding(a, Bankroll{Mode: "maxleg", MaxLeg: 400, Rounding: 10}) {
		t.Fatal("the example keeps its profit")
	}
}

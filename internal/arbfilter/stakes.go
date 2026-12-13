package arbfilter

import "math"

// Port of surebetter-frontend/src/app/util/bankroll.ts (computeStakes, losesAfterRounding).
// Keep the two in step: a change to one needs the same change in the other.

// StakePlan is computeStakes' result: per-leg stakes in whole units (index-aligned with Arb.Stakes).
type StakePlan struct {
	Stakes []float64
	Total  float64
	Profit float64 // guaranteed (worst-case) profit, whole units
	ROI    float64 // percent
	FavIdx int     // capped leg in maxleg mode, -1 in split
}

// JSRound is JavaScript's Math.round (halves toward +∞), unlike Go's math.Round.
func JSRound(x float64) float64 { return math.Floor(x + 0.5) }

// RoundingStep: 10 or 100 pass, anything else is 1.
func RoundingStep(r int) float64 {
	if r == 10 || r == 100 {
		return float64(r)
	}
	return 1
}

// ComputeStakes sizes an arb's legs against the bankroll exactly like the frontend. With rounding (10 / 100) it searches
// for the rounded stakes that keep the most money: in maxleg mode the capped leg at the max (rounded down) or up to
// RoundDownSteps steps below it, every other leg the step below or above its exact stake (> 0, never above the max
// except beside an anchor book's leg); in split mode every leg the step below or above total·w, never more than the
// total in all. The highest guaranteed profit wins (ties: higher ROI, larger total, the first found).
func ComputeStakes(a Arb, b Bankroll) StakePlan {
	n := len(a.Stakes)
	arbROI := a.ProfitPct
	zeros := StakePlan{Stakes: make([]float64, n), ROI: arbROI, FavIdx: -1}
	if n == 0 {
		return zeros
	}

	// Weights: prefer backend stake_pct; otherwise fall back to 1/odds ratios.
	w := make([]float64, n)
	pctSum, pctValid := 0.0, true
	for _, s := range a.Stakes {
		pctSum += s.StakePct
		if !(s.StakePct > 0) {
			pctValid = false
		}
	}
	if pctValid && pctSum > 0 {
		for i, s := range a.Stakes {
			w[i] = s.StakePct / 100
		}
	} else {
		sumInv := 0.0
		for i, s := range a.Stakes {
			if s.DecimalOdds > 0 {
				w[i] = 1 / s.DecimalOdds
			}
			sumInv += w[i]
		}
		if sumInv <= 0 {
			return zeros
		}
		for i := range w {
			w[i] /= sumInv
		}
	}
	for _, x := range w {
		if math.IsNaN(x) || math.IsInf(x, 0) || x <= 0 {
			return zeros
		}
	}

	fav := 0 // favourite = lowest odds
	for i := 1; i < n; i++ {
		if a.Stakes[i].DecimalOdds < a.Stakes[fav].DecimalOdds {
			fav = i
		}
	}

	step := RoundingStep(b.Rounding)
	odds := make([]float64, n)
	search := step > 1 // the rounding search needs every leg's odds; without them each leg rounds to the nearest step
	for i, s := range a.Stakes {
		odds[i] = s.DecimalOdds
		if !(s.DecimalOdds > 0) {
			search = false
		}
	}
	roundStake := func(x float64) float64 { return JSRound(x/step) * step }
	stakes := make([]float64, n)
	total := 0.0

	if b.Mode == "split" {
		if b.Total <= 0 {
			return zeros
		}
		fav = -1
		if search {
			cands := make([][]float64, n)
			for i := range cands {
				cands[i] = stepsAround(b.Total*w[i], step, math.Inf(1))
			}
			best := bestRounded(cands, odds, b.Total, nil)
			if best == nil {
				return zeros
			}
			return best.plan(fav)
		}
		for i := range stakes {
			stakes[i] = roundStake(b.Total * w[i])
			total += stakes[i]
		}
	} else {
		anchor := -1
		if b.AnchorBook != nil && *b.AnchorBook != "" {
			for i, s := range a.Stakes {
				if s.Bookmaker != *b.AnchorBook {
					continue
				}
				if anchor < 0 || s.DecimalOdds < a.Stakes[anchor].DecimalOdds {
					anchor = i
				}
			}
		}
		if anchor >= 0 {
			fav = anchor
		}
		var capStake float64
		if step > 1 {
			capStake = math.Floor(b.MaxLeg/step) * step // the max is a ceiling
		} else {
			capStake = JSRound(b.MaxLeg)
		}
		if capStake <= 0 {
			return zeros
		}
		if search {
			// the capped leg at the max or a few steps below it, the others around their exact stakes at that amount; no
			// leg above the max, except beside an anchor book's leg, which may have longer odds than the others
			limit := capStake
			if anchor >= 0 {
				limit = math.Inf(1)
			}
			var best *rounded
			for k := 0; k <= RoundDownSteps; k++ {
				f := capStake - float64(k)*step
				if f <= 0 {
					break
				}
				beff := f / w[fav]
				cands := make([][]float64, n)
				for i := range cands {
					if i == fav {
						cands[i] = []float64{f}
					} else {
						cands[i] = stepsAround(beff*w[i], step, limit)
					}
				}
				best = bestRounded(cands, odds, math.Inf(1), best)
			}
			if best == nil {
				return zeros
			}
			return best.plan(fav)
		}
		beff := capStake / w[fav]
		for i := range stakes {
			if i == fav {
				stakes[i] = capStake
			} else {
				stakes[i] = roundStake(beff * w[i])
			}
			total += stakes[i]
		}
	}

	// whole units (or, without odds, the nearest step): the legs pay out evenly, profit is the arb's ROI on the total
	return StakePlan{Stakes: stakes, Total: total, Profit: JSRound(total * arbROI / 100), ROI: arbROI, FavIdx: fav}
}

// RoundDownSteps: how many rounding steps below the max the capped leg may go when that keeps more money (ROUND_DOWN_STEPS).
const RoundDownSteps = 5

// rounded is a rounded combination: its stakes, total and worst payout.
type rounded struct {
	stakes       []float64
	total, worst float64
}

func (r *rounded) plan(fav int) StakePlan {
	return StakePlan{Stakes: r.stakes, Total: r.total, Profit: JSRound(r.worst - r.total), ROI: (r.worst - r.total) / r.total * 100, FavIdx: fav}
}

// roundEps is the rounding search's float slack: a stake a hair off a step is on it; profits that close are equal.
const roundEps = 1e-9

// stepsAround: the step below and the step above x (one value when x is on a step), leaving out 0 and anything
// above limit.
func stepsAround(x, step, limit float64) []float64 {
	lo := math.Floor(x/step+roundEps) * step
	hi := math.Ceil(x/step-roundEps) * step
	vals := []float64{lo, hi}
	if hi == lo {
		vals = vals[:1]
	}
	out := make([]float64, 0, 2)
	for _, s := range vals {
		if s > 0 && s <= limit {
			out = append(out, s)
		}
	}
	return out
}

// bestRounded: the best combination of one candidate per leg whose total is at most maxTotal, starting from best
// (nil: none): the highest guaranteed profit (worst payout − total), then the higher ROI, then the larger total; a tie
// keeps the earlier. Combinations go in order, the last leg's candidates fastest. Nil when nothing fits and best was nil.
func bestRounded(cands [][]float64, odds []float64, maxTotal float64, best *rounded) *rounded {
	for _, c := range cands {
		if len(c) == 0 {
			return best
		}
	}
	idx := make([]int, len(cands))
	for {
		stakes := make([]float64, len(cands))
		total, worst := 0.0, math.Inf(1)
		for i, j := range idx {
			stakes[i] = cands[i][j]
			total += stakes[i]
			worst = math.Min(worst, stakes[i]*odds[i])
		}
		if total <= maxTotal+roundEps && (best == nil || betterRounded(worst, total, best)) {
			best = &rounded{stakes: stakes, total: total, worst: worst}
		}
		i := len(cands) - 1
		for i >= 0 {
			idx[i]++
			if idx[i] < len(cands[i]) {
				break
			}
			idx[i] = 0
			i--
		}
		if i < 0 {
			return best
		}
	}
}

// betterRounded: stakes totalling total with this worst payout beat b: more profit, then higher ROI, then more staked.
func betterRounded(worst, total float64, b *rounded) bool {
	p, bp := worst-total, b.worst-b.total
	if p > bp+roundEps {
		return true
	}
	if p < bp-roundEps {
		return false
	}
	r, br := p/total, bp/b.total
	if r > br+roundEps {
		return true
	}
	if r < br-roundEps {
		return false
	}
	return total > b.total+roundEps
}

// LosesAfterRounding: stake rounding (10/100) leaves the arb losing money. Always false with rounding off.
func LosesAfterRounding(a Arb, b Bankroll) bool {
	return RoundingStep(b.Rounding) > 1 && ComputeStakes(a, b).Profit < 0
}

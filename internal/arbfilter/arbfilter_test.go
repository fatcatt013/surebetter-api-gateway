package arbfilter

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

const nowMs = int64(1_800_000_000_000)

func f64(v float64) *float64 { return &v }

func twoLegs(sport, market string, profit float64) Arb {
	return Arb{Sport: sport, MarketType: market, ProfitPct: profit, FirstDetectedAt: nowMs - 60_000,
		Stakes: []Stake{{Bookmaker: "tipsport", DecimalOdds: 2.1, StakePct: 50}, {Bookmaker: "fortuna", DecimalOdds: 2.1, StakePct: 50}}}
}

func openFilter() Filter { return Filter{LiveState: "all", ThreeLeg: "include"} }

// Reject names the first step that fails, in the app's order.
func TestReject_StepsInOrder(t *testing.T) {
	a := twoLegs("tennis-live", "TOTAL_GAMES", 3)
	three := a
	three.Stakes = append(slices.Clone(a.Stakes), Stake{Bookmaker: "betano", DecimalOdds: 9})
	cases := []struct {
		name string
		arb  Arb
		f    func(*Filter)
		want string
	}{
		{"passes", a, func(*Filter) {}, ""},
		{"three legs excluded", three, func(f *Filter) { f.ThreeLeg = "exclude"; f.LiveState = "prematch" }, StepThreeLeg},
		{"live state", a, func(f *Filter) {
			f.LiveState = "prematch"
			f.MatchState = "only_interrupted"
		}, StepLiveState},
		{"match state", a, func(f *Filter) { f.MatchState = "only_interrupted"; f.Sports = []string{"football"} }, StepMatchState},
		{"match state only stopped", a, func(f *Filter) { f.MatchState = "only_stopped"; f.Sports = []string{"football"} }, StepMatchState},
		{"sport", a, func(f *Filter) {
			f.Sports = []string{"football"}
			f.BlockedMarkets = map[string][]string{"tennis": {"TOTAL_GAMES"}}
		}, StepSport},
		{"market", a, func(f *Filter) {
			f.BlockedMarkets = map[string][]string{"tennis": {"TOTAL_GAMES"}}
			f.ProfitMin = f64(5)
		}, StepMarket},
		{"profit min", a, func(f *Filter) { f.ProfitMin = f64(5); f.ProfitMax = f64(1) }, StepProfitMin},
		{"profit max", a, func(f *Filter) { f.ProfitMax = f64(1); f.MinAgeSec = 3600 }, StepProfitMax},
		{"min age", a, func(f *Filter) { f.MinAgeSec = 61 }, StepMinAge},
		{"old enough", a, func(f *Filter) { f.MinAgeSec = 60 }, ""},
	}
	for _, c := range cases {
		f := openFilter()
		c.f(&f)
		if got := Reject(c.arb, f, nowMs); got != c.want {
			t.Errorf("%s: Reject = %q, want %q", c.name, got, c.want)
		}
	}
}

// The match_state step, as the app's passesMatchState: the arb's own state or any stake's (never an alternative's).
func TestReject_MatchState(t *testing.T) {
	arb := func(arbState, leg0, leg1, alt string) Arb {
		a := twoLegs("tennis-live", "TOTAL_GAMES", 3)
		a.MatchState = arbState
		a.Stakes[0].MatchState, a.Stakes[1].MatchState = leg0, leg1
		a.Stakes[1].Alternatives = []Quote{{Bookmaker: "betano", DecimalOdds: 2.0, MatchState: alt}}
		return a
	}
	arbs := map[string]Arb{
		"running":           arb("running", "running", "running", ""),
		"arb interrupted":   arb("interrupted", "", "", ""),
		"leg interrupted":   arb("running", "running", "interrupted", ""),
		"arb break":         arb("break", "", "", ""),
		"leg break":         arb("", "break", "", ""),
		"unknown":           arb("", "", "", ""),
		"unknown words":     arb("unknown", "unknown", "", ""),
		"alt interrupted":   arb("running", "running", "running", "interrupted"),
		"alt break":         arb("", "", "", "break"),
		"break+interrupted": arb("break", "break", "interrupted", ""),
	}
	// The arbs each mode rejects; every other arb passes.
	rejects := map[string][]string{
		"":                 nil,
		"all":              nil,
		"bogus":            nil,
		"hide_break":       {"arb break", "leg break", "break+interrupted"},
		"hide_interrupted": {"arb interrupted", "leg interrupted", "break+interrupted"},
		"only_interrupted": {"running", "arb break", "leg break", "unknown", "unknown words", "alt interrupted", "alt break"},
		"only_stopped":     {"running", "unknown", "unknown words", "alt interrupted", "alt break"},
	}
	for mode, rejected := range rejects {
		for name, a := range arbs {
			f := openFilter()
			f.MatchState = mode
			want := ""
			if slices.Contains(rejected, name) {
				want = StepMatchState
			}
			if got := Reject(a, f, nowMs); got != want {
				t.Errorf("mode %q, arb %q: Reject = %q, want %q", mode, name, got, want)
			}
		}
	}
}

// A leg taken from an alternative carries that quote's selection id, market ref, link, label and fair odds.
func TestRepick_KeepsTheQuotesSourceIDsAndFairOdds(t *testing.T) {
	a := Arb{ProfitPct: 1, Stakes: []Stake{
		{Bookmaker: "tipsport", OutcomeID: "OVER", Label: "Over", DecimalOdds: 2.1, StakePct: 48, MatchURL: "t/m", SourceID: "t-1", SourceMarketRef: "tm", FairOdds: f64(2.0)},
		{Bookmaker: "kingsbet", OutcomeID: "UNDER", Label: "Under K", DecimalOdds: 2.2, StakePct: 52, MatchURL: "k/m", SourceID: "k-1",
			Alternatives: []Quote{{Bookmaker: "fortuna", Label: "Under F", DecimalOdds: 2.05, MatchURL: "f/m", MarketName: "Počet", SourceID: "f-9", SourceMarketRef: "fm", FairOdds: f64(1.98), EvFairOdds: f64(1.97), EvBooks: iptr(1)}}},
	}}
	r, ok := ForBookList(a, []string{"tipsport", "fortuna"})
	if !ok {
		t.Fatal("tipsport + fortuna price both outcomes at a profit")
	}
	u := r.Stakes[1]
	if u.Bookmaker != "fortuna" || u.SourceID != "f-9" || u.SourceMarketRef != "fm" || u.MatchURL != "f/m" || u.Label != "Under F" ||
		u.MarketName != "Počet" || u.OutcomeID != "UNDER" || u.FairOdds == nil || *u.FairOdds != 1.98 ||
		u.EvFairOdds == nil || *u.EvFairOdds != 1.97 || u.EvBooks == nil || *u.EvBooks != 1 {
		t.Fatalf("re-picked leg = %+v", u)
	}
	if o := r.Stakes[0]; o.SourceID != "t-1" || o.SourceMarketRef != "tm" || o.FairOdds == nil || *o.FairOdds != 2.0 {
		t.Fatalf("kept leg lost its fields: %+v", o)
	}
	if _, ok := ForBookList(a, []string{"tipsport"}); ok {
		t.Fatal("tipsport alone has no UNDER price")
	}
}

// A leg taken from an alternative carries that quote's match state, a kept leg its own; the re-picked arb's state is
// picked again among its stakes (MatchStateOf), an arb nothing re-picked keeps the engine's.
func TestRepick_KeepsEachQuotesMatchState(t *testing.T) {
	a := Arb{ProfitPct: 1, MatchState: "break", MatchStateText: "Přestávka", MatchStateSince: 300, Stakes: []Stake{
		{Bookmaker: "tipsport", OutcomeID: "OVER", DecimalOdds: 2.1, MatchState: "running", MatchStateText: "2. poločas", MatchStateSince: 200},
		{Bookmaker: "kingsbet", OutcomeID: "UNDER", DecimalOdds: 2.2, MatchState: "break", MatchStateText: "Přestávka", MatchStateSince: 300,
			Alternatives: []Quote{{Bookmaker: "fortuna", DecimalOdds: 2.05, MatchState: "interrupted", MatchStateText: "Přerušeno", MatchStateSince: 100}}},
	}}
	r, ok := ForBookList(a, []string{"tipsport", "fortuna"})
	if !ok {
		t.Fatal("tipsport + fortuna price both outcomes at a profit")
	}
	if u := r.Stakes[1]; u.Bookmaker != "fortuna" || u.MatchState != "interrupted" || u.MatchStateText != "Přerušeno" || u.MatchStateSince != 100 {
		t.Fatalf("re-picked leg = %+v", u)
	}
	if o := r.Stakes[0]; o.MatchState != "running" || o.MatchStateText != "2. poločas" || o.MatchStateSince != 200 {
		t.Fatalf("kept leg = %+v", o)
	}
	if r.MatchState != "running" || r.MatchStateText != "2. poločas" || r.MatchStateSince != 200 {
		t.Fatalf("re-picked arb state = %q %q %d, want tipsport's (the latest known)", r.MatchState, r.MatchStateText, r.MatchStateSince)
	}
	if same, _ := Repick(a, []string{"tipsport", "kingsbet"}); same.MatchState != "break" || same.MatchStateSince != 300 {
		t.Fatalf("nothing re-picked: the arb keeps its state, got %q %d", same.MatchState, same.MatchStateSince)
	}
}

func TestMatchStateOf_TheEnginesRule(t *testing.T) {
	cases := []struct {
		name   string
		stakes []Stake
		want   string
		since  int64
	}{
		{"all unknown", []Stake{{MatchState: "unknown", MatchStateSince: 9}, {}}, "", 0},
		{"latest known", []Stake{{MatchState: "running", MatchStateSince: 5}, {MatchState: "unknown", MatchStateSince: 9}, {MatchState: "break", MatchStateSince: 7}}, "break", 7},
		{"tie: the bookmaker first by name, whatever the order", []Stake{{Bookmaker: "tipsport", MatchState: "running", MatchStateSince: 7}, {Bookmaker: "betano", MatchState: "break", MatchStateSince: 7}}, "break", 7},
		{"tie, other order", []Stake{{Bookmaker: "betano", MatchState: "break", MatchStateSince: 7}, {Bookmaker: "tipsport", MatchState: "running", MatchStateSince: 7}}, "break", 7},
		{"known without since", []Stake{{}, {MatchState: "interrupted"}}, "interrupted", 0},
	}
	for _, c := range cases {
		if got, _, since := MatchStateOf(c.stakes); got != c.want || since != c.since {
			t.Errorf("%s: %q %d, want %q %d", c.name, got, since, c.want, c.since)
		}
	}
}

// ComputeStakes gives the app's stakes for the shared vectors (surebetter-common
// docs/superpowers/plans/2026-11-14-stake-vectors.json, made by the app's computeStakes; copied byte for byte).
func TestComputeStakes_SharedVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/stake-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Cases []struct {
			Odds     []float64 `json:"odds"`
			Books    []string  `json:"books"`
			Bankroll struct {
				Mode       string  `json:"mode"`
				Total      float64 `json:"total"`
				MaxLeg     float64 `json:"maxLeg"`
				AnchorBook *string `json:"anchorBook"`
				Rounding   int     `json:"rounding"`
			} `json:"bankroll"`
			Stakes []float64 `json:"stakes"`
			Total  float64   `json:"total"`
			FavIdx int       `json:"favIdx"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || len(v.Cases) == 0 {
		t.Fatalf("vectors: %v (%d cases)", err, len(v.Cases))
	}
	for i, c := range v.Cases {
		a := Arb{}
		for j, o := range c.Odds {
			a.Stakes = append(a.Stakes, Stake{Bookmaker: c.Books[j], DecimalOdds: o})
		}
		b := Bankroll{Mode: c.Bankroll.Mode, Total: c.Bankroll.Total, MaxLeg: c.Bankroll.MaxLeg, AnchorBook: c.Bankroll.AnchorBook, Rounding: c.Bankroll.Rounding}
		p := ComputeStakes(a, b)
		if !slices.Equal(p.Stakes, c.Stakes) || p.Total != c.Total || p.FavIdx != c.FavIdx {
			t.Fatalf("case %d %+v: got %v total %v fav %d, want %v total %v fav %d", i, c, p.Stakes, p.Total, p.FavIdx, c.Stakes, c.Total, c.FavIdx)
		}
	}
}

func iptr(n int) *int { return &n }

// A re-picked leg taken from an alternative keeps that book's score; the leg's own score goes with a kept stake.
func TestRepick_CarriesTheAlternativesScore(t *testing.T) {
	a := Arb{ProfitPct: 1, Stakes: []Stake{
		{Bookmaker: "tipsport", OutcomeID: "OVER", Label: "Over", DecimalOdds: 2.1, StakePct: 48, Score: &LegScore{Home: 1, Away: 0, ReadAt: 1}},
		{Bookmaker: "kingsbet", OutcomeID: "UNDER", Label: "Under K", DecimalOdds: 2.2, StakePct: 52, Score: &LegScore{Home: 0, Away: 0, ReadAt: 2},
			Alternatives: []Quote{{Bookmaker: "fortuna", Label: "Under F", DecimalOdds: 2.25, Score: &LegScore{Home: 2, Away: 0, Period: iptr(3), ReadAt: 9}}}},
	}}
	r, ok := ForBookList(a, []string{"tipsport", "fortuna"})
	if !ok {
		t.Fatal("re-pick failed")
	}
	u := r.Stakes[1]
	if u.Bookmaker != "fortuna" || u.Score == nil || u.Score.Home != 2 || u.Score.Period == nil || *u.Score.Period != 3 || u.Score.ReadAt != 9 {
		t.Fatalf("re-picked leg score = %+v", u.Score)
	}
	if o := r.Stakes[0]; o.Score == nil || o.Score.Home != 1 || o.Score.ReadAt != 1 {
		t.Fatalf("kept leg score = %+v", o.Score)
	}
}

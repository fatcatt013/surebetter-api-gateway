package telegram

import (
	"strings"
	"testing"
	"time"
)

func prague(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// sampleNow: 2026-11-04 14:32:43 Prague (CET). SampleArb puts first detection 38s earlier (14:32:05)
// and the start at 14:30:00.
func sampleNow(t *testing.T) time.Time {
	return time.Date(2026, 11, 4, 14, 32, 43, 0, prague(t))
}

func newTestRenderer(t *testing.T) *Renderer {
	t.Helper()
	r, err := NewRenderer("Europe/Prague")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const goldenLive = `🟢 <b>+296 CZK</b> · <i>+2.96%</i> · 🎾 Tenis · 🔴 LIVE
<b>Cody Benton — Kai-Luca Ampaw</b>
<i>ITF M25 Monastir</i> · začal 14:30
━━━━━━━━━━━━━━━━━━━━━━
<blockquote>🟧 <b>Betano</b> · <i>Handicap (gamy)</i> · @ <b>2.10</b>
<b><u>Cody Benton +3.5</u></b>
Vklad <b>4 903 CZK</b> · <a href="https://www.betano.cz/">otevřít ↗</a></blockquote>
<blockquote>🟦 <b>Tipsport</b> · <i>Handicap na gamy</i> · @ <b>2.02</b>
<b><u>Kai-Luca Ampaw -3.5</u></b>
Vklad <b>5 097 CZK</b> · <a href="https://www.tipsport.cz/">otevřít ↗</a></blockquote>
━━━━━━━━━━━━━━━━━━━━━━
💰 10 000 CZK → 10 296 CZK (<b>+296 CZK</b>)
⏱ nalezen 14:32:05 · předvolba: <i>Live tennis &gt;2%</i>`

func TestRender_LiveGolden(t *testing.T) {
	now := sampleNow(t)
	got := newTestRenderer(t).Render(View{Arb: SampleArb(now), Bankroll: DefaultBankroll, PresetName: "Live tennis >2%", Now: now})
	if got != goldenLive {
		t.Fatalf("live render mismatch.\n--- got ---\n%s\n--- want ---\n%s", got, goldenLive)
	}
}

func TestRender_GoneGolden(t *testing.T) {
	now := sampleNow(t)
	a := SampleArb(now)
	goneAt := time.UnixMilli(a.FirstDetectedAt).Add(2*time.Minute + 14*time.Second)
	got := newTestRenderer(t).Render(View{Arb: a, Bankroll: DefaultBankroll, PresetName: "Live tennis >2%", Now: goneAt, Gone: true, GoneAt: goneAt, PeakProfit: 3.10})
	wantHead := "❌ <b>ZMIZEL</b> po 2 min 14 s · <s>+2.96%</s> (max. +3.10%)\n<b>Cody Benton — Kai-Luca Ampaw</b>\n"
	if !strings.HasPrefix(got, wantHead) {
		t.Fatalf("gone head mismatch:\n%s", got)
	}
	if !strings.Contains(got, "@ <s>2.10</s>\n") || !strings.Contains(got, "Vklad <s>4 903 CZK</s> · <a href=\"https://www.betano.cz/\">otevřít ↗</a>") {
		t.Fatalf("gone leg must strike odds and stake:\n%s", got)
	}
}

func TestRender_TestPrefixPrematchEscapingNoURL(t *testing.T) {
	now := sampleNow(t)
	a := SampleArb(now)
	a.Sport = "football"
	a.MarketType = "TOTAL_GOALS"
	a.MarketName = "Total goals"
	a.Line = 2.5
	a.NameHome = "Brighton & Hove <Albion>"
	a.StartTime = now.Add(26 * time.Hour).UnixMilli()
	a.Stakes = append([]Stake(nil), a.Stakes...)
	a.Stakes[1].MatchURL = ""
	a.Stakes[1].MarketName = ""
	got := newTestRenderer(t).Render(View{Arb: a, Bankroll: DefaultBankroll, Now: now, Test: true})
	for _, want := range []string{
		"🧪 TEST · 🟢 <b>+296 CZK</b> · <i>+2.96%</i> · ⚽ Fotbal · 🕒 PREMATCH",
		"<b>Brighton &amp; Hove &lt;Albion&gt; — Kai-Luca Ampaw</b>",
		"· začíná 5. 11. 16:32",
		"🟦 <b>Tipsport</b> · <i>Total goals 2.5</i> · @ <b>2.02</b>", // no leg market name → the arb's market
		"Vklad <b>5 097 CZK</b></blockquote>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "předvolba:") {
		t.Errorf("no preset name → no preset part:\n%s", got)
	}
}

func TestRender_NegativeProfitAndEUR(t *testing.T) {
	now := sampleNow(t)
	a := SampleArb(now)
	a.ProfitPct = 0
	a.Stakes = []Stake{{Bookmaker: "betano", Label: "A", DecimalOdds: 3, StakePct: 33.19}, {Bookmaker: "fortuna", Label: "B", DecimalOdds: 1.49, StakePct: 66.81}}
	bk := Bankroll{Mode: "split", Total: 10000, Currency: "EUR", Rounding: 10}
	got := newTestRenderer(t).Render(View{Arb: a, Bankroll: bk, Now: now})
	for _, want := range []string{"🟠 <b>-47 EUR</b> · <i>-0.47%</i>", "💰 10 000 EUR → 9 953 EUR (<b>-47 EUR</b>)", "🟨 <b>Fortuna</b> · <i>Game handicap ±3.5</i>", "<b><u>B</u></b>"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestStripLineSuffix(t *testing.T) {
	for _, c := range []struct {
		name string
		line float64
		want string
	}{
		{"Počet gamů v zápasu 22.5 ", 22.5, "Počet gamů v zápasu"},
		{"Handicap -1,5", 1.5, "Handicap"},
		{"Handicap 2.5", 1.5, "Handicap 2.5"}, // another number is kept
		{"Vítěz zápasu", 0, "Vítěz zápasu"},
		{"", 3.5, ""},
	} {
		if got := stripLineSuffix(c.name, c.line); got != c.want {
			t.Errorf("stripLineSuffix(%q, %v) = %q, want %q", c.name, c.line, got, c.want)
		}
	}
}

func TestFormatHelpers(t *testing.T) {
	if groupNumber(1234567) != "1 234 567" || groupNumber(-10) != "-10" || groupNumber(999) != "999" {
		t.Fatal("groupNumber")
	}
	for d, want := range map[time.Duration]string{45 * time.Second: "45 s", 134 * time.Second: "2 min 14 s", 63 * time.Minute: "1 h 03 min"} {
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", d, got, want)
		}
	}
	if bookmakerName("sazkabet") != "SazkaBet" || bookmakerName("newbook") != "Newbook" {
		t.Fatal("bookmakerName")
	}
	if e, l := sportMeta("table-tennis-live"); e != "🏓" || l != "Stolní tenis" {
		t.Fatal("sportMeta known")
	}
	if e, l := sportMeta("handball"); e != "🏅" || l != "Handball" {
		t.Fatal("sportMeta fallback")
	}
}

func TestSportMeta_AmericanFootballIsNotFootball(t *testing.T) {
	for _, s := range []string{"american-football", "american-football-live"} {
		if e, l := sportMeta(s); e != "🏈" || l != "Americký fotbal" {
			t.Errorf("sportMeta(%q) = (%q, %q), want (🏈, Americký fotbal)", s, e, l)
		}
	}
	if e, l := sportMeta("football-live"); e != "⚽" || l != "Fotbal" {
		t.Errorf("sportMeta(football-live) = (%q, %q)", e, l)
	}
	if b := BaseSport("american-football-live"); b != "american-football" {
		t.Errorf("BaseSport(american-football-live) = %q", b)
	}
}

// The american-football handicaps and totals reach the generic HANDICAP / TOTAL_ rules; the
// draw-no-bet period results carry no line.
func TestMarketLabel_AmericanFootballTypes(t *testing.T) {
	for _, c := range []struct {
		typ  string
		line float64
		want string
	}{
		{"ASIAN_HANDICAP", -3.5, "X ±3.5"},
		{"HALF_1_HANDICAP", 2.5, "X ±2.5"},
		{"QUARTER_3_HANDICAP", -0.5, "X ±0.5"},
		{"TOTAL_POINTS", 47.5, "X 47.5"},
		{"TOTAL_POINTS_QUARTER_2", 10.5, "X 10.5"},
		{"TEAM_TOTAL_POINTS_HALF_1", 13.5, "X 13.5"},
		{"HALF_1_DNB", 0, "X"},
		{"QUARTER_1_DNB", 0, "X"},
		{"QUARTER_2_WINNER", 0, "X"},
		{"MATCH_WINNER_REG", 0, "X"},
	} {
		if got := marketLabel(Arb{MarketName: "X", MarketType: c.typ, Line: c.line}); got != c.want {
			t.Errorf("marketLabel(%s, %v) = %q, want %q", c.typ, c.line, got, c.want)
		}
	}
}

func TestSportMeta_EsportsShowsTheGame(t *testing.T) {
	for sport, want := range map[string]string{
		"esports-cs2":           "E-sporty · CS2",
		"esports-cs2-live":      "E-sporty · CS2",
		"esports-dota2":         "E-sporty · Dota 2",
		"esports-lol-live":      "E-sporty · LoL",
		"esports-efootball":     "E-sporty · eFootball",
		"esports-mlbb":          "E-sporty · MLBB",
		"esports-mlbb-live":     "E-sporty · MLBB",
		"esports-crossfire":     "E-sporty · CrossFire",
		"esports-rocket-league": "E-sporty · Rocket League",
		"esports":               "E-sporty",
	} {
		if e, l := sportMeta(sport); e != "🎮" || l != want {
			t.Errorf("sportMeta(%q) = (%q, %q), want (🎮, %q)", sport, e, l, want)
		}
	}
	if g := esportsGame("football"); g != "" {
		t.Errorf("esportsGame(football) = %q, want empty", g)
	}
}

// The esports handicaps and totals reach the generic HANDICAP / TOTAL_ rules, so they show their line.
func TestMarketLabel_EsportsTypes(t *testing.T) {
	for _, c := range []struct {
		typ  string
		line float64
		want string
	}{
		{"MAP_HANDICAP", -1.5, "X ±1.5"},
		{"ROUND_HANDICAP_MAP_1", 4.5, "X ±4.5"},
		{"KILL_HANDICAP_MAP_5", -7.5, "X ±7.5"},
		{"TOTAL_MAPS", 2.5, "X 2.5"},
		{"TOTAL_ROUNDS_MAP_2", 26.5, "X 26.5"},
		{"TOTAL_KILLS_MAP_3", 28.5, "X 28.5"},
		{"MAP_1_WINNER", 0, "X"},
		{"MAP_2_WINNER_3WAY", 0, "X"},
	} {
		if got := marketLabel(Arb{MarketName: "X", MarketType: c.typ, Line: c.line}); got != c.want {
			t.Errorf("marketLabel(%s, %v) = %q, want %q", c.typ, c.line, got, c.want)
		}
	}
}

func TestRender_EsportsHeadCarriesGameTag(t *testing.T) {
	now := sampleNow(t)
	a := SampleArb(now)
	a.Sport, a.EventID = "esports-cs2-live", "esports-cs2-live:sample"
	got := newTestRenderer(t).Render(View{Arb: a, Bankroll: DefaultBankroll, PresetName: "x", Now: now})
	head := strings.SplitN(got, "\n", 2)[0]
	if want := "🟢 <b>+296 CZK</b> · <i>+2.96%</i> · 🎮 E-sporty · CS2 · 🔴 LIVE"; head != want {
		t.Fatalf("head = %q, want %q", head, want)
	}
}

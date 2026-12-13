package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/surebetter/api-gateway/internal/accounts"
	"github.com/surebetter/api-gateway/internal/telegram"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/telegram-cs.golden")

// Every fixed alert title and every login result's detail has its Czech text, so a new English one cannot reach
// Telegram untranslated without failing here.
func TestAlertCS_EveryTitleHasCzech(t *testing.T) {
	titles := []string{titleOutcomeUnknown, titleStuck, titleAgentOffline, titleAgentBack, titleAutoPaused, titleCodeNeeded, titleOneLegPlaced, titleBetLeftOpen, titleCashoutUnknown}
	for _, v := range orderResultTitles {
		titles = append(titles, v)
	}
	for _, v := range windowProblemTitles {
		titles = append(titles, v)
	}
	for _, v := range loginAlertTexts {
		titles = append(titles, v.title)
		if _, ok := detailPartsCS[v.what]; !ok {
			t.Errorf("login detail %q has no Czech text", v.what)
		}
	}
	for _, title := range titles {
		if _, ok := alertTitlesCS[title]; !ok {
			t.Errorf("alert title %q has no Czech text", title)
		}
	}
	for _, reason := range []string{"Paused", "Over the leg limit", "Over the order limit", "Over the day limit", "Cancelled",
		"No result from the agent", "agent restarted", "Gateway restarted", reasonConfirmedLate, reasonNotPlacedLate} {
		if _, ok := detailPartsCS[reason]; !ok {
			t.Errorf("order reason %q has no Czech text", reason)
		}
	}
}

// Unknown parts (names, the agent's own reasons) stay as they came; a part only matches as a whole.
func TestAlertCS_LeavesUnknownPartsAlone(t *testing.T) {
	for in, want := range map[string]string{
		"Tipsport 1 (Home PC) · Session expired":               "Tipsport 1 (Home PC) · Session expired",
		"Order 8d10c2aa · Paused":                              "Příkaz 8d10c2aa · pozastaveno",
		"Bots paused by the owner":                             "Bots paused by the owner",
		"Order of the day":                                     "Order of the day",
		"Fortuna stake on the ticket 1 250 Kč, typed 125 Kč":   "Fortuna: na tiketu 1 250 Kč, zadáno 125 Kč",
		"Confirmed late · Fortuna ticket found in the history": "Potvrzeno dodatečně · Fortuna ticket found in the history",
		"": "",
	} {
		if got := alertDetailCS(in); got != want {
			t.Errorf("alertDetailCS(%q) = %q, want %q", in, got, want)
		}
	}
	if got := alertTitleCS("Something new"); got != "Something new" {
		t.Errorf("unknown title translated: %q", got)
	}
}

// TestTelegramTexts_Golden renders every kind of Telegram message once into testdata/telegram-cs.golden, the one place
// to review the Czech texts (go test ./cmd/gateway -run TestTelegramTexts_Golden -update rewrites it).
func TestTelegramTexts_Golden(t *testing.T) {
	var b strings.Builder
	section := func(name, text string) {
		if n := utf8.RuneCountInString(text); n > 4096 {
			t.Errorf("%s: %d characters, over Telegram's 4096", name, n)
		}
		b.WriteString("── " + name + " ──\n" + text + "\n\n")
	}

	// The arb posts (HTML) to the group.
	r, err := telegram.NewRenderer("Europe/Prague")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 4, 14, 32, 43, 0, prague)
	arb := telegram.SampleArb(now)
	section("arb: live", r.Render(telegram.View{Arb: arb, Bankroll: telegram.DefaultBankroll, PresetName: "Live tenis >2%", Now: now}))
	changed := arb
	changed.LastChangedAt = now.Add(-5 * time.Second).UnixMilli()
	section("arb: odds changed (edit)", r.Render(telegram.View{Arb: changed, Bankroll: telegram.DefaultBankroll, Now: now}))
	goneAt := time.UnixMilli(arb.FirstDetectedAt).Add(2*time.Minute + 14*time.Second)
	section("arb: gone (edit)", r.Render(telegram.View{Arb: arb, Bankroll: telegram.DefaultBankroll, PresetName: "Live tenis >2%",
		Now: goneAt, Gone: true, GoneAt: goneAt, PeakProfit: 3.10}))
	long := arb
	long.Sport, long.EventID, long.MarketType, long.Line, long.ProfitPct = "football", "football:sample", "MATCH_WINNER_REG", 0, 1.42
	long.NameHome, long.NameAway = "Borussia Mönchengladbach U19", "Brighton & Hove Albion U21"
	long.League, long.StartTime = "UEFA Youth League · Skupina H", now.Add(26*time.Hour).UnixMilli()
	long.Stakes = []telegram.Stake{
		{Bookmaker: "fortuna", Label: "Borussia Mönchengladbach U19", DecimalOdds: 2.9, StakePct: 34.97, MarketName: "Zápas", MatchURL: "https://www.ifortuna.cz/"},
		{Bookmaker: "tipsport", Label: "Remíza", DecimalOdds: 3.6, StakePct: 28.17, MarketName: "Výsledek zápasu", MatchURL: "https://www.tipsport.cz/"},
		{Bookmaker: "sazkabet", Label: "Brighton & Hove Albion U21", DecimalOdds: 2.75, StakePct: 36.86, MarketName: "Výsledek zápasu (1X2)", MatchURL: "https://www.sazka.cz/"},
	}
	section("arb: test message, prematch tomorrow, three legs", r.Render(telegram.View{Arb: long, Bankroll: telegram.DefaultBankroll,
		PresetName: "Všechno", Now: now, Test: true}))
	long.Sport = "esports-cs2-live"
	section("arb: esports head", strings.SplitN(r.Render(telegram.View{Arb: long, Bankroll: telegram.DefaultBankroll, Now: now}), "\n", 2)[0])

	// The bot alerts to a user's private chat (plain text).
	at := time.Date(2026, 11, 23, 14, 32, 0, 0, prague).UnixMilli()
	const app = "https://sb.example"
	alerts := []struct {
		name string
		a    botAlert
	}{
		{"attention: outcome unknown (paused the bots)", botAlert{Severity: severityAttention, OrderID: "8d10c2aa00000000", Title: titleOutcomeUnknown,
			Detail: joinDetail("Order 8d10c2aa", "Tipsport 1, Betano 1 (Home PC)", "No result from the agent", "Bots paused")}},
		{"attention: outcome unknown after a gateway restart", botAlert{Severity: severityAttention, OrderID: "8d10c2aa00000000", Title: titleOutcomeUnknown,
			Detail: joinDetail("Order 8d10c2aa", "Home PC", "Gateway restarted")}},
		{"attention: one leg placed (the other proven not placed late)", botAlert{Severity: severityAttention, OrderID: "c55ebaf600000000", Title: titleOneLegPlaced,
			Detail: joinDetail("Order c55ebaf6", "Sparta – Slavia", "Fortuna 1, Tipsport 1 (Home PC)", reasonNotPlacedLate, "Tipsport: not in the bet history (3 reads over 6 min, the history reaches past the press)", hintLateCashout)}},
		{"attention: bet left open (no cashout taken)", botAlert{Severity: severityAttention, OrderID: "c55ebaf600000000", Title: titleBetLeftOpen,
			Detail: joinDetail("Order c55ebaf6", "Sparta – Slavia", "Fortuna 1, Tipsport 1 (Home PC)", "Fortuna placed alone: no cashout taken in 15 min, the bet stays open")}},
		{"attention: cashout outcome unknown (pressed, not confirmed)", botAlert{Severity: severityAttention, OrderID: "c55ebaf600000000", Title: titleCashoutUnknown,
			Detail: joinDetail("Order c55ebaf6", "Sparta – Slavia", "Fortuna 1, Tipsport 1 (Home PC)", "Fortuna cashout pressed: cashout not confirmed · check Fortuna")}},
		{"attention: stuck order", botAlert{Severity: severityAttention, OrderID: "8d10c2aa00000000", Title: titleStuck,
			Detail: joinDetail("Order 8d10c2aa", "Tipsport 1, Betano 1 (Home PC)")}},
		{"attention: auto paused (dry run)", botAlert{Severity: severityAttention, OrderID: "8d10c2aa00000000", Title: titleAutoPaused,
			Detail: joinDetail("One leg placed · order 8d10c2aa", "Dry run")}},
		{"attention: auto paused (streak)", botAlert{Severity: severityAttention, Title: titleAutoPaused, Detail: "5 orders in a row stopped"}},
		{"attention: log in needed", botAlert{Severity: severityAttention, AgentID: 12, WindowID: "betano-1", Title: loginAlertTexts["restricted"].title,
			Detail: joinDetail("Betano 1 (Home PC)", loginAlertTexts["restricted"].what, "Betano logins stopped")}},
		{"attention: login refused", botAlert{Severity: severityAttention, AgentID: 12, WindowID: "tipsport-6", Title: loginAlertTexts["wrong_password"].title,
			Detail: joinDetail("Tipsport 6 (Home PC)", loginAlertTexts["wrong_password"].what)}},
		{"attention: SMS code needed", botAlert{Severity: severityAttention, AgentID: 12, WindowID: "fortuna-2", Title: titleCodeNeeded,
			Detail: "Fortuna 2 (Home PC)"}},
		{"attention: proxy safety close", botAlert{Severity: severityAttention, AgentID: 12, WindowID: "betano-2",
			Title: accounts.ProxySafetyTitlePrefix + "Betano 2 closed", Detail: joinDetail("Proxy home shows the real IP", "order 8d10c2aa")}},
		{"window: logged out", botAlert{Severity: severityProblem, AgentID: 12, WindowID: "tipsport-1", Title: windowProblemTitles["logged_out"],
			Detail: joinDetail("Tipsport 1 (Home PC)", "Session expired")}},
		{"window: blocked", botAlert{Severity: severityProblem, AgentID: 12, WindowID: "tipsport-1", Title: windowProblemTitles["blocked"],
			Detail: "Tipsport 1 (Home PC)"}},
		{"window: down", botAlert{Severity: severityProblem, AgentID: 12, WindowID: "tipsport-1", Title: windowProblemTitles["down"],
			Detail: "Tipsport 1 (Home PC)"}},
		{"window: error page", botAlert{Severity: severityProblem, AgentID: 12, WindowID: "tipsport-1",
			Title:  windowAlertTitle("down", "Tipsport 1", "Tipsport error page · ID C1-77 · since 14:05"),
			Detail: joinDetail("Tipsport 1 (Home PC)", "Tipsport error page · ID C1-77 · since 14:05")}},
		{"agent: offline", botAlert{Severity: severityProblem, AgentID: 12, Title: titleAgentOffline, Detail: "Home PC"}},
		{"agent: back", botAlert{Severity: severityInfo, AgentID: 12, Title: titleAgentBack, Detail: "Agent 12"}},
		{"order: placed", botAlert{Severity: severityInfo, OrderID: "c1c1c1c1deadbeef", Title: orderResultTitles["placed"],
			Detail: joinDetail("Order c1c1c1c1", "Sparta Praha – Slavia Praha", "Tipsport 1, Betano 1 (Home PC)")}},
		{"order: cashed out", botAlert{Severity: severityInfo, OrderID: "c1c1c1c1deadbeef", Title: orderResultTitles["cashed_out"],
			Detail: joinDetail("Order c1c1c1c1", "Sparta Praha – Slavia Praha", "Tipsport 1, Betano 1 (Home PC)", "Odds dropped on Betano")}},
		{"order: cashed out confirmed (stuck mode)", botAlert{Severity: severityInfo, OrderID: "196aa0a605716a3f", Title: orderResultTitles["cashed_out"],
			Detail: joinDetail("Order 196aa0a6", "Sparta Praha – Slavia Praha", "Tipsport 1, Fortuna 1 (Home PC)",
				"Tipsport cashed out 400 → 384 Kč", "Fortuna not placed", "loss −16 Kč", "Fortuna rejected the ticket: odds changed 2.26 → 2.19")}},
		{"order: stopped", botAlert{Severity: severityInfo, OrderID: "c1c1c1c1deadbeef", Title: orderResultTitles["stopped"],
			Detail: joinDetail("Order c1c1c1c1", "Sparta Praha – Slavia Praha", "Tipsport 1, Betano 1 (Home PC)", "Cancelled")}},
		{"order: stake differs", botAlert{Severity: severityAttention, OrderID: "c1c1c1c1deadbeef", Title: "Stake differs on Fortuna and Tipsport",
			Detail: joinDetail("Order c1c1c1c1", "Sparta Praha – Slavia Praha", "Fortuna 1, Tipsport 1 (Home PC)",
				"Fortuna stake on the ticket 250 Kč, typed 25 Kč", "Tipsport stake on the ticket 1 000 Kč, typed 100 Kč")}},
		{"balance: not enough money", botAlert{Kind: alertBalance, Severity: severityProblem, AgentID: 12, WindowID: "betano-1",
			Title: "Not enough money at Betano (13 207 Kč)", Detail: joinDetail("Betano 1 (Home PC)", "limit 15 000 Kč")}},
	}
	for _, x := range alerts {
		x.a.CreatedAt = at
		section("alert "+x.name, alertText(x.a, app, prague))
	}

	// The Send test of the app's Telegram row, and the linker's answers in a private chat.
	section("send test", telegramTestText+"\n"+app+"/app/bots/settings")
	for i, name := range []string{"connected", "link expired", "save failed", "any other message"} {
		section("link: "+name, telegram.LinkAnswers()[i])
	}

	got := b.String()
	path := filepath.Join("testdata", "telegram-cs.golden")
	if *updateGolden {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("the Telegram texts changed; review and rewrite with -update.\n--- got ---\n%s", got)
	}
}

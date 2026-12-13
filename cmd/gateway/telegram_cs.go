package main

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// Telegram texts are Czech; the app, its API and the stored alerts stay English. An alert is translated only on its way
// to Telegram (alertText): its title as a whole, its detail part by part (the parts joinDetail joined with " · "). What
// the gateway did not write itself stays as it came: agent and window names, match names, bookmaker names, and the
// agent's own reasons (an unknown part is left as it is).

// alertTitlesCS: the fixed alert titles in Czech. Every title constant and every value of orderResultTitles,
// windowProblemTitles and loginAlertTexts needs an entry (TestAlertCS_EveryTitleHasCzech).
var alertTitlesCS = map[string]string{
	titleOutcomeUnknown: "Stav sázky neznámý",
	titleStuck:          "Příkaz se zasekl",
	titleAgentOffline:   "Agent je offline",
	titleAgentBack:      "Agent je zpět online",
	titleAutoPaused:     "Automatický režim pozastaven",
	titleCodeNeeded:     "Je potřeba SMS kód",
	"Placed":            "Vsazeno",
	"Cashed out":        "Cashout",
	"Stopped":           "Zastaveno",
	"Logged out":        "Odhlášeno",
	"Blocked":           "Zablokováno",
	"Window down":       "Okno nefunguje",
	"Log in needed":     "Je potřeba se přihlásit",
	"Login refused":     "Přihlášení odmítnuto",
	titleOneLegPlaced:   "Vsazena jen jedna strana",
	titleBetLeftOpen:    "Sázka zůstala otevřená",
	titleCashoutUnknown: "Cashout nepotvrzen",
}

// outcomeUnknownHintCS follows an outcome unknown alert's line.
const outcomeUnknownHintCS = " — než to zkusíš znovu, zkontroluj tiket u sázkové kanceláře"

// telegramTestText is the Send test message (POST /api/me/telegram/test).
const telegramTestText = "🧪 Test · Sem budou chodit upozornění SureBetter botů"

var (
	reStakeDiffers   = regexp.MustCompile(`^Stake differs on (.+)$`)
	reNotEnoughMoney = regexp.MustCompile(`^Not enough money at (.+) \(([0-9  ]+ Kč)\)$`)
	reErrorPage      = regexp.MustCompile(`^(.+): error page$`)
	reProxySafety    = regexp.MustCompile(`^` + regexp.QuoteMeta(accounts.ProxySafetyTitlePrefix) + `(.+) closed$`)
)

// alertTitleCS is an alert title in Czech; one it does not know stays as it is.
func alertTitleCS(title string) string {
	if cs, ok := alertTitlesCS[title]; ok {
		return cs
	}
	if m := reStakeDiffers.FindStringSubmatch(title); m != nil { // "Stake differs on Fortuna and Tipsport"
		return "Jiný vklad na tiketu: " + strings.ReplaceAll(m[1], " and ", " a ")
	}
	if m := reNotEnoughMoney.FindStringSubmatch(title); m != nil { // "Not enough money at Betano (13 207 Kč)"
		return "Nízký zůstatek: " + m[1] + " (" + m[2] + ")"
	}
	if m := reProxySafety.FindStringSubmatch(title); m != nil { // "Proxy safety: Betano 2 closed"
		return "Ochrana proxy: " + m[1] + " zavřeno"
	}
	if m := reErrorPage.FindStringSubmatch(title); m != nil { // "Tipsport 1: error page"
		return m[1] + ": chybová stránka"
	}
	return title
}

// detailPartsCS: the detail parts the gateway writes, in Czech (login results, order reasons it decides, the auto
// pause reasons and the notes it adds).
var detailPartsCS = map[string]string{
	// loginAlertTexts' "what"
	"code asked":           "požaduje kód",
	"captcha":              "captcha",
	"unexpected page":      "neočekávaná stránka",
	"access restricted":    "přístup omezen",
	"logged out too often": "příliš častá odhlášení",
	"wrong password":       "špatné heslo",
	"account blocked":      "účet zablokován",
	// the notes the alerts add
	"Bots paused": "boti pozastaveni",
	"Dry run":     "zkušební režim",
	// the order end reasons the gateway decides
	"Paused":                   "pozastaveno",
	"Cancelled":                "zrušeno",
	"No result from the agent": "agent neposlal výsledek",
	"agent restarted":          "agent se restartoval",
	"Gateway restarted":        "gateway se restartovala",
	"Over the day limit":       "nad denním limitem",
	"Over the leg limit":       "nad limitem sázky",
	"Over the order limit":     "nad limitem příkazu",
	reasonConfirmedLate:        "potvrzeno dodatečně",
	reasonNotPlacedLate:        "dodatečně ověřeno: nevsazeno",
	hintLateCashout:            "bot se zhruba do 15 min pokusí vsazenou sázku vyplatit (cashout); označení příkazu jako zkontrolovaného nebo ruční nastavení nohy to zastaví",
	// the auto pause reasons (with "order <id>" after them)
	"Outcome unknown": "stav sázky neznámý",
	"One leg placed":  "vsazena jen jedna strana",
	"Stuck order":     "příkaz se zasekl",
}

var (
	reOrderPart     = regexp.MustCompile(`^([Oo])rder ([0-9a-f]{1,16})$`)
	reStreakPart    = regexp.MustCompile(`^([0-9]+) orders in a row stopped$`)
	reLoginsStopped = regexp.MustCompile(`^(.+) logins stopped$`)
	reLimitPart     = regexp.MustCompile(`^limit ([0-9  ]+ Kč)$`)
	// the agent's stake mismatch (botStakeMismatchText): "Fortuna stake on the ticket 250 Kč, typed 25 Kč"
	reStakeMismatch = regexp.MustCompile(`^(.+)` + regexp.QuoteMeta(botStakeMismatchText) + `([0-9  ]+ Kč), typed ([0-9  ]+ Kč)$`)
	// a confirmed cashout's summary (cashoutSummary): "Tipsport cashed out 400 → 384 Kč", "Fortuna not placed",
	// "loss −16 Kč", "profit +20 Kč"
	reCashedOutPart = regexp.MustCompile(`^` + bookAlternation() + ` cashed out ([0-9  .]+) → ([0-9  .]+ Kč)$`)
	reNotPlacedPart = regexp.MustCompile(`^` + bookAlternation() + ` not placed$`)
	reLossPart      = regexp.MustCompile(`^loss (−[0-9  .]+ Kč)$`)
	reProfitPart    = regexp.MustCompile(`^profit (\+[0-9  .]+ Kč)$`)
	// the agent's refusals at Place (bot legReason): "Fortuna rejected the ticket: odds changed 2.26 → 2.19",
	// "Fortuna refused the bet: Tiket nebyl vsazen"
	reOddsChanged = regexp.MustCompile(`^` + bookAlternation() + ` rejected the ticket: odds changed ([0-9.]+ → [0-9.]+)$`)
	reRefusedBet  = regexp.MustCompile(`^` + bookAlternation() + ` refused the bet: (.+)$`)
)

// bookAlternation is a regexp group of the bookmakers' display names (bookLabels): the parts above name only a book.
func bookAlternation() string {
	names := make([]string, 0, len(bookLabels))
	for _, l := range bookLabels {
		names = append(names, regexp.QuoteMeta(l))
	}
	slices.Sort(names)
	return `(` + strings.Join(names, "|") + `)`
}

// alertDetailCS is an alert detail in Czech, part by part; a part it does not know stays as it is.
func alertDetailCS(detail string) string {
	if detail == "" {
		return ""
	}
	parts := strings.Split(detail, " · ")
	for i, p := range parts {
		parts[i] = detailPartCS(p)
	}
	if parts[0] != strings.Split(detail, " · ")[0] { // a translated first part starts with a capital, as the English did
		r, n := utf8.DecodeRuneInString(parts[0])
		parts[0] = string(unicode.ToUpper(r)) + parts[0][n:]
	}
	return strings.Join(parts, " · ")
}

func detailPartCS(p string) string {
	if cs, ok := detailPartsCS[p]; ok {
		return cs
	}
	if m := reOrderPart.FindStringSubmatch(p); m != nil { // "Order 8d10c2aa", "order 8d10c2aa"
		if m[1] == "O" {
			return "Příkaz " + m[2]
		}
		return "příkaz " + m[2]
	}
	if m := reStreakPart.FindStringSubmatch(p); m != nil { // "5 orders in a row stopped"
		return m[1] + " příkazů za sebou zastaveno"
	}
	if m := reLimitPart.FindStringSubmatch(p); m != nil { // "limit 15 000 Kč"
		return "limit " + m[1]
	}
	if m := reLoginsStopped.FindStringSubmatch(p); m != nil { // "Betano logins stopped"
		return m[1] + ": přihlašování zastaveno"
	}
	if m := reStakeMismatch.FindStringSubmatch(p); m != nil {
		return m[1] + ": na tiketu " + m[2] + ", zadáno " + m[3]
	}
	if m := reCashedOutPart.FindStringSubmatch(p); m != nil { // "Tipsport cashed out 400 → 384 Kč"
		return m[1] + " vyplaceno " + m[2] + " → " + m[3]
	}
	if m := reNotPlacedPart.FindStringSubmatch(p); m != nil { // "Fortuna not placed"
		return m[1] + " nevsazeno"
	}
	if m := reLossPart.FindStringSubmatch(p); m != nil { // "loss −16 Kč"
		return "ztráta " + m[1]
	}
	if m := reProfitPart.FindStringSubmatch(p); m != nil { // "profit +20 Kč"
		return "zisk " + m[1]
	}
	if p == "result 0 Kč" {
		return "výsledek 0 Kč"
	}
	if m := reOddsChanged.FindStringSubmatch(p); m != nil { // "Fortuna rejected the ticket: odds changed 2.26 → 2.19"
		return m[1] + ": tiket odmítnut, kurz se změnil " + m[2]
	}
	if m := reRefusedBet.FindStringSubmatch(p); m != nil { // "Fortuna refused the bet: Tiket nebyl vsazen"
		return m[1] + ": sázka odmítnuta: " + m[2]
	}
	return p
}

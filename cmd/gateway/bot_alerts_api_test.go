package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

func insertAlert(t *testing.T, svc *accounts.Service, id string, userID int64, kind, severity string, created int64) {
	t.Helper()
	if err := svc.InsertBotAlert(accounts.BotAlertRow{ID: id, UserID: userID, Kind: kind, Severity: severity, Title: "T " + id,
		CreatedAt: created}); err != nil {
		t.Fatal(err)
	}
}

type alertsBody struct {
	Alerts []botAlert `json:"alerts"`
	Open   int        `json:"open"`
}

func TestBotAlertsAPI_ListDismissAndTellTheApp(t *testing.T) {
	srv, svc, _ := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	other := userIDOf(t, svc, newUser(t, svc, "o@example.com", accounts.RoleUser))
	insertAlert(t, svc, "a1", uid, "window", "problem", 100)
	insertAlert(t, svc, "a2", uid, "order", "info", 200)
	insertAlert(t, svc, "a3", uid, "attention", "attention", 300)
	insertAlert(t, svc, "b1", other, "window", "problem", 400)
	list := func(query string) alertsBody {
		t.Helper()
		s, b := request(t, srv, "GET", "/api/me/bot/alerts"+query, token, "", nil)
		var got alertsBody
		if s != 200 || json.Unmarshal([]byte(b), &got) != nil {
			t.Fatalf("GET alerts%s: %d %s", query, s, b)
		}
		return got
	}
	ids := func(b alertsBody) string {
		var out []string
		for _, a := range b.Alerts {
			out = append(out, a.ID)
		}
		return strings.Join(out, ",")
	}
	if got := list(""); ids(got) != "a3,a2,a1" || got.Open != 2 {
		t.Fatalf("list: %s open %d", ids(got), got.Open)
	}
	if got := list("?limit=1"); ids(got) != "a3" || got.Open != 2 {
		t.Fatalf("limit 1: %s open %d", ids(got), got.Open)
	}
	for _, q := range []string{"?limit=0", "?limit=201", "?limit=x"} {
		if s, b := request(t, srv, "GET", "/api/me/bot/alerts"+q, token, "", nil); s != 400 || !strings.Contains(b, `"bad_query"`) {
			t.Fatalf("%s: %d %s", q, s, b)
		}
	}

	app := appSocket(t, srv, token)
	s, b := request(t, srv, "POST", "/api/me/bot/alerts/a1/dismiss", token, `{}`, nil)
	var dismissed botAlert
	if s != 200 || json.Unmarshal([]byte(b), &dismissed) != nil || dismissed.ID != "a1" || dismissed.DismissedAt == 0 {
		t.Fatalf("dismiss: %d %s", s, b)
	}
	if m := readJSON(t, app); m["type"] != "alert" || m["alert"].(map[string]any)["id"] != "a1" || m["alert"].(map[string]any)["dismissedAt"] == float64(0) {
		t.Fatalf("app got %v", m)
	}
	if s, b := request(t, srv, "POST", "/api/me/bot/alerts/b1/dismiss", token, `{}`, nil); s != 404 || !strings.Contains(b, `"unknown_alert"`) {
		t.Fatalf("another user's alert: %d %s", s, b)
	}
	if got := list(""); ids(got) != "a3,a2" || got.Open != 1 {
		t.Fatalf("after dismiss: %s open %d", ids(got), got.Open)
	}
	if s, b := request(t, srv, "POST", "/api/me/bot/alerts/dismiss-all", token, `{}`, nil); s != 200 || strings.TrimSpace(b) != `{"dismissed":2}` {
		t.Fatalf("dismiss all: %d %s", s, b)
	}
	for i := 0; i < 2; i++ {
		if m := readJSON(t, app); m["type"] != "alert" {
			t.Fatalf("app got %v", m)
		}
	}
	if got := list(""); len(got.Alerts) != 0 || got.Open != 0 {
		t.Fatalf("after dismiss all: %+v", got)
	}
	if s, _ := request(t, srv, "GET", "/api/me/bot/alerts", "", "", bearer(newCode(t, srv, token, "bot"))); s != 403 {
		t.Fatalf("bot code: %d", s)
	}
}

func TestBotAlertsAPI_Settings(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	bots.alerts = newAlertEngine(time.Now())
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	defaults := `{"attention":{"app":true,"telegram":true},"window":{"app":true,"telegram":true},"agent":{"app":true,"telegram":false},"order":{"app":true,"telegram":false},"balance":{"app":true,"telegram":true,"limits":{}}}`
	if s, b := request(t, srv, "GET", "/api/me/bot/alert-settings", token, "", nil); s != 200 || strings.TrimSpace(b) != defaults {
		t.Fatalf("defaults: %d %s", s, b)
	}
	put := `{"attention":{"app":true,"telegram":false},"window":{"app":false,"telegram":true},"agent":{"app":true,"telegram":true},"order":{"app":true,"telegram":true}}`
	stored := strings.TrimSuffix(put, "}") + `,"balance":{"app":true,"telegram":true,"limits":{}}}`
	if s, b := request(t, srv, "PUT", "/api/me/bot/alert-settings", token, put, nil); s != 200 || strings.TrimSpace(b) != stored {
		t.Fatalf("put: %d %s", s, b)
	}
	if s, b := request(t, srv, "GET", "/api/me/bot/alert-settings", token, "", nil); s != 200 || strings.TrimSpace(b) != stored {
		t.Fatalf("after put: %d %s", s, b)
	}
	bots.mu.Lock()
	cached := bots.alerts.settings[uid]
	bots.mu.Unlock()
	if !cached.Order.Telegram || cached.Window.App {
		t.Fatalf("engine cache: %+v", cached)
	}
	for name, body := range map[string]string{
		"a kind missing":   `{"attention":{"app":true,"telegram":true},"window":{"app":true,"telegram":true},"agent":{"app":true,"telegram":false}}`,
		"a switch missing": `{"attention":{"app":true},"window":{"app":true,"telegram":true},"agent":{"app":true,"telegram":false},"order":{"app":true,"telegram":false}}`,
		"not a boolean":    `{"attention":{"app":"yes","telegram":true},"window":{"app":true,"telegram":true},"agent":{"app":true,"telegram":false},"order":{"app":true,"telegram":false}}`,
		"not JSON":         `{`,
	} {
		if s, b := request(t, srv, "PUT", "/api/me/bot/alert-settings", token, body, nil); s != 400 || !strings.Contains(b, `"bad_alert_settings"`) {
			t.Fatalf("%s: %d %s", name, s, b)
		}
	}
}

func TestBotAlertsAPI_BalanceSettings(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	bots.alerts = newAlertEngine(time.Now())
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	four := `"attention":{"app":true,"telegram":true},"window":{"app":true,"telegram":true},"agent":{"app":true,"telegram":false},"order":{"app":true,"telegram":false}`
	put := `{` + four + `,"balance":{"app":false,"telegram":true,"limits":{"betano":15000,"tipsport":5000}}}`
	if s, b := request(t, srv, "PUT", "/api/me/bot/alert-settings", token, put, nil); s != 200 || strings.TrimSpace(b) != put {
		t.Fatalf("put: %d %s", s, b)
	}
	bots.mu.Lock()
	cached := bots.alerts.settings[uid]
	bots.mu.Unlock()
	if cached.Balance.App || !cached.Balance.Telegram || cached.Balance.Limits["betano"] != 15000 || len(cached.Balance.Limits) != 2 {
		t.Fatalf("engine cache: %+v", cached.Balance)
	}
	// An app from before the balance kind PUTs the four kinds only: the stored balance part stays.
	older := `{"attention":{"app":false,"telegram":true},"window":{"app":true,"telegram":true},"agent":{"app":true,"telegram":false},"order":{"app":true,"telegram":false}}`
	want := strings.TrimSuffix(older, "}") + `,"balance":{"app":false,"telegram":true,"limits":{"betano":15000,"tipsport":5000}}}`
	if s, b := request(t, srv, "PUT", "/api/me/bot/alert-settings", token, older, nil); s != 200 || strings.TrimSpace(b) != want {
		t.Fatalf("older app: %d %s", s, b)
	}
	if s, b := request(t, srv, "GET", "/api/me/bot/alert-settings", token, "", nil); s != 200 || strings.TrimSpace(b) != want {
		t.Fatalf("after the older app: %d %s", s, b)
	}
	cleared := `{` + four + `,"balance":{"app":true,"telegram":true,"limits":{}}}`
	if s, b := request(t, srv, "PUT", "/api/me/bot/alert-settings", token, cleared, nil); s != 200 || strings.TrimSpace(b) != cleared {
		t.Fatalf("cleared: %d %s", s, b)
	}
	tooMany := map[string]int{}
	for i := 0; i < 21; i++ {
		tooMany[fmt.Sprintf("book%d", i)] = 100
	}
	many, _ := json.Marshal(tooMany)
	for name, bal := range map[string]string{
		"no limits":        `{"app":true,"telegram":true}`,
		"limits null":      `{"app":true,"telegram":true,"limits":null}`,
		"a switch missing": `{"app":true,"limits":{}}`,
		"not whole":        `{"app":true,"telegram":true,"limits":{"betano":100.5}}`,
		"zero":             `{"app":true,"telegram":true,"limits":{"betano":0}}`,
		"too big":          `{"app":true,"telegram":true,"limits":{"betano":10000001}}`,
		"bad book":         `{"app":true,"telegram":true,"limits":{"Betano!":100}}`,
		"a string":         `{"app":true,"telegram":true,"limits":{"betano":"100"}}`,
		"21 books":         `{"app":true,"telegram":true,"limits":` + string(many) + `}`,
	} {
		body := `{` + four + `,"balance":` + bal + `}`
		if s, b := request(t, srv, "PUT", "/api/me/bot/alert-settings", token, body, nil); s != 400 || !strings.Contains(b, `"bad_alert_settings"`) {
			t.Fatalf("%s: %d %s", name, s, b)
		}
	}
	if s, b := request(t, srv, "PUT", "/api/me/bot/alert-settings", token, `{`+four+`,"balance":{"app":true,"telegram":true,"limits":{"betano":10000000}}}`, nil); s != 200 {
		t.Fatalf("the most: %d %s", s, b)
	}
}

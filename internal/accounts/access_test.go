package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const allKeys = "[arbs_prematch arbs_live value_bets extension telegram_alerts bots statistics]"

func TestAccess_FollowsTheCurrentSubscription(t *testing.T) {
	s, clk, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	check := func(want Entitlements, what string) {
		t.Helper()
		if got, err := s.Entitlements(p.UserID); err != nil || got != want {
			t.Fatalf("%s: %v (err %v), want %v", what, got.Keys(), err, want.Keys())
		}
	}
	check(EntAll, "free pro")
	setPlanForTest(t, s, p.UserID, "prematch", nil)
	check(EntArbsPrematch|EntValueBets|EntExtension|EntTelegramAlerts, "prematch")
	until := clk.now().Add(time.Hour).UnixMilli()
	setPlanForTest(t, s, p.UserID, "live", &until)
	check(EntArbsPrematch|EntArbsLive|EntValueBets|EntExtension|EntTelegramAlerts, "live for an hour")
	clk.advance(2 * time.Hour)
	check(0, "free time over")
	setPlanForTest(t, s, p.UserID, "", nil)
	check(0, "no plan")
	if got, err := s.Entitlements(999); err != nil || got != 0 {
		t.Fatalf("unknown user: %v %v", got, err)
	}
}

func TestHTTP_MeCarriesEntitlementsAndStaffRole(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	c := newClient()
	inv, _ := s.CreateInvite(0, RoleAdmin)
	code, b := a.call(c, "POST", "/api/auth/register", map[string]string{"code": inv.Code, "email": "a@example.com", "password": testPassword}, nil)
	if m := obj(t, b); code != 200 || m["role"] != "admin" || m["staff_role"] != "admin" || fmt.Sprint(m["entitlements"]) != allKeys {
		t.Fatalf("register: %d %s", code, b)
	}
	if code, b := a.call(c, "GET", "/api/auth/me", nil, nil); obj(t, b)["staff_role"] != "admin" || fmt.Sprint(obj(t, b)["entitlements"]) != allKeys {
		t.Fatalf("me: %d %s", code, b)
	}
	p, token := mustUser(t, s, "u@example.com", RoleUser)
	ck := map[string]string{"Cookie": CookieName + "=" + token}
	code, b = a.call(newClient(), "GET", "/api/auth/me", nil, ck)
	if m := obj(t, b); code != 200 || m["role"] != "user" || m["onboarded"] != false || fmt.Sprint(m["entitlements"]) != allKeys {
		t.Fatalf("user me: %d %s", code, b)
	}
	if _, ok := obj(t, b)["staff_role"]; ok {
		t.Fatalf("a customer has no staff_role: %s", b)
	}
	setPlanForTest(t, s, p.UserID, "", nil)
	if code, b := a.call(newClient(), "GET", "/api/auth/me", nil, ck); code != 200 || fmt.Sprint(obj(t, b)["entitlements"]) != "[]" {
		t.Fatalf("me without a plan: %d %s", code, b)
	}
	code, b = a.call(newClient(), "POST", "/api/auth/login", map[string]string{"email": "u@example.com", "password": testPassword}, nil)
	if code != 200 || fmt.Sprint(obj(t, b)["entitlements"]) != "[]" {
		t.Fatalf("login without a plan: %d %s", code, b)
	}
}

func TestCodes_FollowThePlan(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	p, token := mustUser(t, s, "u@example.com", RoleUser)
	ck := map[string]string{"Cookie": CookieName + "=" + token}
	create := func(kind string) (int, NewExtCode) {
		t.Helper()
		code, b := a.call(newClient(), "POST", "/api/me/extension-codes", map[string]string{"kind": kind}, ck)
		var c NewExtCode
		json.Unmarshal(b, &c)
		return code, c
	}
	if code, _ := create(KindExtension); code != 201 {
		t.Fatalf("pro: extension code %d", code)
	}
	code, bot := create(KindBot)
	if code != 201 {
		t.Fatalf("pro: bot code %d", code)
	}
	setPlanForTest(t, s, p.UserID, "live", nil) // extension, no bots
	if code, b := a.call(newClient(), "POST", "/api/me/extension-codes", map[string]string{"kind": KindBot}, ck); code != 403 || obj(t, b)["error"] != "plan_required" {
		t.Fatalf("live: bot code %d %s", code, b)
	}
	code, ext := create(KindExtension)
	if code != 201 {
		t.Fatalf("live: extension code %d", code)
	}
	// A bot code still authenticates: its surfaces check bots themselves (cmd/gateway).
	if _, ok, err := s.AuthenticateCode(bot.Code); !ok || err != nil {
		t.Fatalf("bot code without bots: %v %v", ok, err)
	}
	tk := s.IssueTicket(Principal{UserID: p.UserID, CodeID: ext.ID, CodeKind: KindExtension})
	botPrincipal := Principal{UserID: p.UserID, CodeID: bot.ID, CodeKind: KindBot}
	botTk := s.IssueTicket(botPrincipal)
	setPlanForTest(t, s, p.UserID, "", nil)
	if !s.StillValid(botPrincipal) {
		t.Fatal("a bot code stopped being valid without a plan")
	}
	if got, ok := s.RedeemTicket(botTk); !ok || got.CodeID != bot.ID {
		t.Fatalf("a bot ticket did not redeem without a plan: %v %v", got, ok)
	}
	if s.StillValid(Principal{UserID: p.UserID, CodeID: ext.ID, CodeKind: KindExtension}) {
		t.Fatal("an extension code stayed valid without extension")
	}
	if _, ok, err := s.AuthenticateCode(ext.Code); ok || !errors.Is(err, ErrPlanRequired) {
		t.Fatalf("extension code without extension: %v %v", ok, err)
	}
	for _, path := range []string{"/api/auth/me", "/api/me/state"} {
		if code, b := a.call(newClient(), "GET", path, nil, map[string]string{"Authorization": "Bearer " + ext.Code}); code != 403 ||
			obj(t, b)["error"] != "plan_required" {
			t.Fatalf("%s with the extension code: %d %s", path, code, b)
		}
	}
	if code, _ := a.call(newClient(), "GET", "/api/auth/me", nil, map[string]string{"Authorization": "Bearer SBX-AAAA-BBBB-CCCC"}); code != 401 {
		t.Fatalf("an unknown code: %d", code)
	}
	if _, ok, err := s.RedeemTicketErr(tk); ok || !errors.Is(err, ErrPlanRequired) {
		t.Fatalf("an extension ticket without extension: %v %v", ok, err)
	}
	if code, b := a.call(newClient(), "POST", "/api/me/extension-codes", map[string]string{"kind": KindExtension}, ck); code != 403 || obj(t, b)["error"] != "plan_required" {
		t.Fatalf("no plan: extension code %d %s", code, b)
	}
}

func TestRequireEntitlement(t *testing.T) {
	s, _, _ := newTestService(t)
	srv := httptest.NewServer(s.RequireEntitlement(EntStatistics, s.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"user": principal(r).UserID})
	}))))
	t.Cleanup(srv.Close)
	get := func(hdr map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", srv.URL, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	p, token := mustUser(t, s, "u@example.com", RoleUser)
	ck := map[string]string{"Cookie": CookieName + "=" + token}
	if code, b := get(ck); code != 200 || !strings.Contains(b, fmt.Sprintf(`"user":%d`, p.UserID)) {
		t.Fatalf("pro: %d %s", code, b)
	}
	if code, b := get(nil); code != 401 || !strings.Contains(b, "unauthorized") {
		t.Fatalf("anonymous goes to the inner check: %d %s", code, b)
	}
	ext, err := s.CreateCode(p.UserID, "", KindExtension)
	if err != nil {
		t.Fatal(err)
	}
	if code, b := get(map[string]string{"Authorization": "Bearer " + ext.Code}); code != 403 || !strings.Contains(b, "session_required") {
		t.Fatalf("pro extension code reaches the inner session check: %d %s", code, b)
	}
	setPlanForTest(t, s, p.UserID, "prematch", nil)
	if code, b := get(ck); code != 403 || !strings.Contains(b, "plan_required") {
		t.Fatalf("prematch: %d %s", code, b)
	}
}

// A failed entitlement read never refuses a bot code (it needs none); an extension code fails closed.
func TestBotCode_IgnoresAccessReadError(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "botread@example.com", RoleUser)
	bot, err := s.CreateCode(p.UserID, "bot", KindBot)
	if err != nil {
		t.Fatal(err)
	}
	ext, err := s.CreateCode(p.UserID, "ext", KindExtension)
	if err != nil {
		t.Fatal(err)
	}
	botP := Principal{UserID: p.UserID, CodeID: bot.ID, CodeKind: KindBot}
	extP := Principal{UserID: p.UserID, CodeID: ext.ID, CodeKind: KindExtension}
	botTk, extTk := s.IssueTicket(botP), s.IssueTicket(extP)
	// Only the access query reads settings (grace_days); the code lookup does not.
	if _, err := s.db.Exec(`ALTER TABLE settings RENAME TO settings_gone`); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.AuthenticateCode(bot.Code)
	if err != nil || !ok || got.CodeID != bot.ID || got.Ent != 0 || got.StaffRole != "" {
		t.Fatalf("bot code authenticate: %+v %v %v", got, ok, err)
	}
	if !s.StillValid(botP) {
		t.Fatal("bot code not valid on an access read error")
	}
	if got, ok := s.RedeemTicket(botTk); !ok || got.CodeID != bot.ID || got.Ent != 0 {
		t.Fatalf("bot ticket: %+v %v", got, ok)
	}
	if _, ok, err := s.AuthenticateCode(ext.Code); ok || err == nil {
		t.Fatalf("extension code must fail closed: %v %v", ok, err)
	}
	if s.StillValid(extP) {
		t.Fatal("extension code valid on an access read error")
	}
	if _, ok := s.RedeemTicket(extTk); ok {
		t.Fatal("extension ticket redeemed on an access read error")
	}
}

package accounts

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var linkInMail = regexp.MustCompile(`/app/reset\?code=([0-9a-f]{64})`)

func lastLink(t *testing.T, s *Service, email string) string {
	t.Helper()
	var body string
	if err := s.db.QueryRow(`SELECT body_text FROM email_log WHERE to_email = ? AND kind = 'reset_link' ORDER BY id DESC LIMIT 1`, email).Scan(&body); err != nil {
		t.Fatalf("no reset mail to %s: %v", email, err)
	}
	m := linkInMail.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no link in %q", body)
	}
	return m[1]
}

func TestForgot_AlwaysTheSameAnswerOneLink(t *testing.T) {
	s, clk, _ := newTestService(t)
	s.SetAppURL("https://app.example/")
	mustUser(t, s, "f@example.com", RoleUser)
	d, _ := mustUser(t, s, "off@example.com", RoleUser)
	s.SetDisabled(0, d.UserID, true)
	for _, e := range []string{"nobody@example.com", "not an email", "off@example.com", "F@example.com"} {
		if wait, err := s.Forgot("7.7.7.7", e); err != nil || wait != codeCooldown {
			t.Fatalf("%s: %v %v", e, wait, err)
		}
	}
	s.waitBackground() // the link is made after the answer
	if mailCount(t, s, "f@example.com") != 1 || mailCount(t, s, "off@example.com") != 0 || mailCount(t, s, "nobody@example.com") != 0 {
		t.Fatal("only the enabled verified account gets a link")
	}
	var body string
	s.db.QueryRow(`SELECT body_text FROM email_log WHERE to_email = 'f@example.com'`).Scan(&body)
	if !strings.Contains(body, "https://app.example/app/reset?code=") || !strings.Contains(body, "60 minut") {
		t.Fatalf("mail: %q", body)
	}
	s.Forgot("7.7.7.7", "f@example.com")
	s.waitBackground()
	if mailCount(t, s, "f@example.com") != 1 {
		t.Fatal("a second link within the minute")
	}
	clk.advance(time.Minute)
	s.Forgot("7.7.7.7", "f@example.com")
	s.waitBackground()
	if mailCount(t, s, "f@example.com") != 2 {
		t.Fatal("no new link after a minute")
	}
}

func TestResetLink_CheckUseAndExpire(t *testing.T) {
	s, clk, rec := newTestService(t)
	admin, _ := mustUser(t, s, "admin@example.com", RoleAdmin)
	p, _ := mustUser(t, s, "f@example.com", RoleUser)
	staffCode, err := s.CreateReset(admin.UserID, p.UserID)
	if err != nil {
		t.Fatal(err)
	}
	s.Login("8.8.8.8", "f@example.com", testPassword)
	s.Forgot("7.7.7.7", "f@example.com")
	s.waitBackground()
	tok := lastLink(t, s, "f@example.com")
	if chk, err := s.CheckResetLink("7.7.7.7", tok); err != nil || !chk.Valid || chk.Email != "f@example.com" {
		t.Fatalf("check: %+v %v", chk, err)
	}
	np, token, err := s.ResetWithLink(ClientInfo{IP: "7.7.7.7"}, tok, "a new password 42")
	if err != nil || token == "" || np.UserID != p.UserID || !slices.Contains(rec.users, p.UserID) {
		t.Fatalf("reset: %+v %v", np, err)
	}
	var sessions int
	s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id = ?`, p.UserID).Scan(&sessions)
	if sessions != 1 {
		t.Fatalf("every other session ends: %d left", sessions)
	}
	if chk, _ := s.CheckResetLink("7.7.7.7", tok); chk.Valid || chk.Reason != "used" || chk.Email != "" { // no address (review 2, C1)
		t.Fatalf("used: %+v", chk)
	}
	if _, _, err := s.ResetWithLink(ClientInfo{IP: "7.7.7.7"}, tok, "another password 43"); !errors.Is(err, ErrResetUsed) {
		t.Fatalf("used again: %v", err)
	}
	if _, ok, _ := s.CheckReset("7.7.7.7", staffCode.Code); ok {
		t.Fatal("the staff code survived the reset")
	}
	if _, _, err := s.Login("7.7.7.7", "f@example.com", "a new password 42"); err != nil {
		t.Fatalf("log in with the new password: %v", err)
	}
	clk.advance(time.Minute)
	s.Forgot("7.7.7.7", "f@example.com")
	s.waitBackground()
	tok2 := lastLink(t, s, "f@example.com")
	clk.advance(61 * time.Minute)
	if chk, _ := s.CheckResetLink("7.7.7.7", tok2); chk.Reason != "expired" || chk.Email != "" {
		t.Fatalf("expired: %+v", chk)
	}
	if _, _, err := s.ResetWithLink(ClientInfo{IP: "7.7.7.7"}, tok2, "a new password 44"); !errors.Is(err, ErrResetExpired) {
		t.Fatalf("expired use: %v", err)
	}
	if chk, _ := s.CheckResetLink("7.7.7.7", strings.Repeat("ab", 32)); chk.Valid || chk.Reason != "unknown" || chk.Email != "" {
		t.Fatalf("unknown: %+v", chk)
	}
}

func TestHTTP_ForgotAndResetByLink(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	mustUser(t, s, "f@example.com", RoleUser)
	c := newClient()
	if code, b := a.call(c, "POST", "/api/auth/forgot", map[string]string{"email": "f@example.com"}, nil); code != 200 ||
		obj(t, b)["sent"] != true || obj(t, b)["resend_after"] != float64(60) {
		t.Fatalf("forgot: %d %s", code, b)
	}
	s.waitBackground()
	tok := lastLink(t, s, "f@example.com")
	if code, b := a.call(c, "POST", "/api/auth/reset/check", map[string]string{"code": tok}, nil); code != 200 || obj(t, b)["valid"] != true {
		t.Fatalf("check: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/auth/reset", map[string]string{"code": tok, "password": "a new password 42"}, nil); code != 200 ||
		obj(t, b)["email"] != "f@example.com" {
		t.Fatalf("reset: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/auth/reset", map[string]string{"code": tok, "password": "a new password 43"}, nil); code != 400 ||
		obj(t, b)["error"] != "reset_used" {
		t.Fatalf("again: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/auth/reset/check", map[string]string{"code": tok}, nil); code != 200 ||
		obj(t, b)["valid"] != false || obj(t, b)["reason"] != "used" {
		t.Fatalf("check used: %d %s", code, b)
	}
}

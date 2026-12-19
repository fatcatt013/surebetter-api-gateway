package accounts

import (
	"errors"
	"strings"
	"testing"
)

// M3: an emailed token typed or pasted in upper case is still a link token.
func TestHTTP_ResetLinkTokenInUpperCase(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	mustUser(t, s, "f@example.com", RoleUser)
	s.Forgot("7.7.7.7", "f@example.com")
	s.waitBackground()
	tok := strings.ToUpper(lastLink(t, s, "f@example.com"))
	c := newClient()
	if code, b := a.call(c, "POST", "/api/auth/reset/check", map[string]string{"code": tok}, nil); code != 200 || obj(t, b)["valid"] != true {
		t.Fatalf("check: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/auth/reset", map[string]string{"code": tok, "password": "a new password 42"}, nil); code != 200 {
		t.Fatalf("reset: %d %s", code, b)
	}
}

// M4: a staff reset code also voids the account's open emailed links.
func TestReset_StaffCodeVoidsOpenLinks(t *testing.T) {
	s, _, _ := newTestService(t)
	admin, _ := mustUser(t, s, "admin@example.com", RoleAdmin)
	u, _ := mustUser(t, s, "f@example.com", RoleUser)
	s.Forgot("7.7.7.7", "f@example.com")
	s.waitBackground()
	tok := lastLink(t, s, "f@example.com")
	r, err := s.CreateReset(admin.UserID, u.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResetPassword("1.1.1.1", r.Code, "a brand new password"); err != nil {
		t.Fatal(err)
	}
	if chk, err := s.CheckResetLink("7.7.7.7", tok); err != nil || chk.Valid {
		t.Fatalf("the emailed link survived the staff code: %+v %v", chk, err)
	}
}

// M4: a staff code proves no ownership of the mailbox: refused for an unverified account, issued or used.
func TestReset_StaffCodeRefusedForAnUnverifiedAccount(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	admin, _ := mustUser(t, s, "admin@example.com", RoleAdmin)
	if _, err := s.Signup("1.1.1.1", validSignup("pending@example.com")); err != nil {
		t.Fatal(err)
	}
	var uid int64
	s.db.QueryRow(`SELECT id FROM users WHERE email = 'pending@example.com'`).Scan(&uid)
	if _, err := s.CreateReset(admin.UserID, uid); !errors.Is(err, ErrUserUnverified) {
		t.Fatalf("issue for an unverified account: %v", err)
	}
	const code = "ABCD-EFGH-JKLM" // a code issued before the rule, or by a direct write
	if _, err := s.db.Exec(`INSERT INTO reset_codes (user_id, code_hash, hint, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		uid, hashSecret(normalizeCode(code)), hint(code), admin.UserID, s.nowMs(), s.nowMs()+ResetTTL.Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.CheckReset("2.2.2.2", code); err != nil || ok {
		t.Fatalf("check: %v %v", ok, err)
	}
	if _, _, err := s.ResetPassword("2.2.2.2", code, "a brand new password"); !errors.Is(err, ErrResetInvalid) {
		t.Fatalf("use: %v", err)
	}
}

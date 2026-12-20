package accounts

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// unprovenAccount signs up (email off) and then switches email on: the account is unproven, with a session and secrets.
func unprovenAccount(t *testing.T) (*Service, *fakeClock, *recConns, int64, string) {
	t.Helper()
	s, clk, rec := newTestService(t)
	s.SetMailer(OffMailer{})
	openSignups(t, s)
	_, tok, err := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("victim@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	uid := mustUserID(t, s, "victim@example.com")
	s.SetMailer(LogMailer{})
	return s, clk, rec, uid, tok
}

func TestC2_OffSignupAndChangeEmailMarkUnproven(t *testing.T) {
	s, clk := offService(t)
	if _, _, err := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com")); err != nil {
		t.Fatal(err)
	}
	uid := mustUserID(t, s, "u@example.com")
	var unproven, seen *int64
	s.db.QueryRow(`SELECT email_unproven_at, last_seen_at FROM users WHERE id = ?`, uid).Scan(&unproven, &seen)
	if unproven == nil || seen == nil {
		t.Fatalf("unproven %v seen %v", unproven, seen)
	}
	s.db.Exec(`UPDATE users SET email_unproven_at = NULL, email_verified_at = 5 WHERE id = ?`, uid)
	clk.advance(time.Minute)
	p := Principal{UserID: uid, Email: "u@example.com", Role: RoleUser}
	if _, err := s.ChangeEmailNow(p, "9.9.9.9", "new@example.com", testPassword); err != nil {
		t.Fatal(err)
	}
	s.db.QueryRow(`SELECT email_unproven_at FROM users WHERE id = ?`, uid).Scan(&unproven)
	if unproven == nil {
		t.Fatal("change email at once left the account proven")
	}
}

// Email back on: a stranger's re-sign-up must not overwrite an email-off account.
func TestPoC_EmailBackOnResignupOverwritesPassword(t *testing.T) {
	s, _, _, _, tok := unprovenAccount(t)
	if _, err := s.Signup("3.3.3.3", SignupInput{Email: "victim@example.com", Password: "stranger-Strong-pass-1", Adult: true, AcceptTerms: true}); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("resignup: %v", err)
	}
	if _, _, err := s.Login("1.1.1.1", "victim@example.com", testPassword); err != nil {
		t.Fatalf("victim login: %v", err)
	}
	if _, ok, _ := s.AuthenticateSession(tok); !ok {
		t.Fatal("victim session ended")
	}
}

func TestC2_UnprovenIsTakenForInviteAndEmailChange(t *testing.T) {
	s, _, _, _, _ := unprovenAccount(t)
	inv, _ := s.CreateInvite(0, RoleUser)
	if _, _, err := s.Register("2.2.2.2", inv.Code, "victim@example.com", "attacker-Strong-pass-1"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("invite: %v", err)
	}
	p, _ := mustUser(t, s, "me@example.com", RoleUser)
	if _, err := s.ChangeEmailStart(p, "3.3.3.3", "victim@example.com", testPassword); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("change start: %v", err)
	}
	// a code already out for that address: the holder turned unproven meanwhile, release must not happen
	s.db.Exec(`UPDATE users SET email_unproven_at = NULL WHERE email = 'victim@example.com'`)
	if _, err := s.ChangeEmailStart(p, "3.3.3.3", "victim@example.com", testPassword); err != nil {
		t.Fatalf("classic pending holder: %v", err)
	}
	s.db.Exec(`UPDATE users SET email_unproven_at = 1 WHERE email = 'victim@example.com'`)
	if _, err := s.ChangeEmailVerify(p, "3.3.3.3", lastCode(t, s, "victim@example.com")); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("verify: %v", err)
	}
	var del *int64
	s.db.QueryRow(`SELECT deleted_at FROM users WHERE email = 'victim@example.com'`).Scan(&del)
	if del != nil {
		t.Fatal("unproven account released")
	}
}

func TestC2_UnprovenLogsInClassicUnverifiedDoesNot(t *testing.T) {
	s, _, _, _, _ := unprovenAccount(t)
	if _, tok, err := s.Login("5.5.5.5", "victim@example.com", testPassword); err != nil || tok == "" {
		t.Fatalf("unproven login: %v", err)
	}
	if _, err := s.Signup("1.1.1.9", validSignup("classic@example.com")); err != nil {
		t.Fatal(err)
	}
	var un *UnverifiedError
	if _, _, err := s.Login("5.5.5.6", "classic@example.com", testPassword); !errors.As(err, &un) {
		t.Fatalf("classic: %v", err)
	}
}

func TestC2_ForgotResetsUnprovenAndRevokesAccess(t *testing.T) {
	s, _, rec, uid, tok := unprovenAccount(t)
	s.SetAppURL("https://app.example")
	seedExtra := seedSecrets(t, s, uid, "victim@example.com")
	_ = seedExtra
	if _, err := s.Forgot("7.7.7.7", "victim@example.com"); err != nil {
		t.Fatal(err)
	}
	s.waitBackground()
	link := lastLink(t, s, "victim@example.com")
	p, newTok, err := s.ResetWithLink(ClientInfo{IP: "7.7.7.7"}, link, "fresh-Strong-pass-123")
	if err != nil || newTok == "" {
		t.Fatalf("reset: %v", err)
	}
	var verified, unproven *int64
	s.db.QueryRow(`SELECT email_verified_at, email_unproven_at FROM users WHERE id = ?`, uid).Scan(&verified, &unproven)
	if verified == nil || unproven != nil {
		t.Fatalf("verified %v unproven %v", verified, unproven)
	}
	if _, ok, _ := s.AuthenticateSession(tok); ok {
		t.Error("old session survives")
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM sessions WHERE user_id = ?`, uid); n != 1 {
		t.Errorf("sessions %d, want the new one", n)
	}
	for name, q := range map[string]string{
		"codes":    `SELECT COUNT(*) FROM extension_codes WHERE user_id = ? AND revoked_at IS NULL`,
		"telegram": `SELECT COUNT(*) FROM telegram_links WHERE user_id = ?`,
	} {
		if n := countRows(t, s, q, uid); n != 0 {
			t.Errorf("%s left %d", name, n)
		}
	}
	// the old holder's bot logins and proxies go too (review I-2)
	if countRows(t, s, `SELECT COUNT(*) FROM bot_logins WHERE user_id = ?`, uid) != 0 || countRows(t, s, `SELECT COUNT(*) FROM bot_proxies WHERE user_id = ?`, uid) != 0 {
		t.Error("bot logins or proxies kept")
	}
	s.tickets.mu.Lock()
	for _, tk := range s.tickets.m {
		if tk.p.UserID == uid {
			t.Error("ticket survives")
		}
	}
	s.tickets.mu.Unlock()
	rec.mu.Lock()
	if len(rec.users) == 0 || len(rec.codes) != 2 {
		t.Errorf("sockets: users %v codes %v", rec.users, rec.codes)
	}
	rec.mu.Unlock()
	_ = p
	if _, _, err := s.Login("1.1.1.1", "victim@example.com", "fresh-Strong-pass-123"); err != nil {
		t.Fatal(err)
	}
}

func TestC2_StaffResetAllowedForUnprovenOnly(t *testing.T) {
	s, _, _, uid, _ := unprovenAccount(t)
	adm, _ := mustUser(t, s, "adm@example.com", RoleAdmin)
	r, err := s.CreateReset(adm.UserID, uid)
	if err != nil {
		t.Fatalf("unproven: %v", err)
	}
	if _, ok, err := s.CheckReset("2.2.2.2", r.Code); err != nil || !ok {
		t.Fatalf("check: %v %v", ok, err)
	}
	s.Signup("1.1.1.9", validSignup("classic@example.com"))
	if _, err := s.CreateReset(adm.UserID, mustUserID(t, s, "classic@example.com")); !errors.Is(err, ErrUserUnverified) {
		t.Fatalf("classic: %v", err)
	}
}

func TestC2_SignedInVerifyCodeFlow(t *testing.T) {
	s, clk, rec, uid, tok := unprovenAccount(t)
	p, ok, _ := s.AuthenticateSession(tok)
	if !ok {
		t.Fatal("no session")
	}
	other, _, err := s.Login("5.5.5.5", "victim@example.com", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	_ = other
	_, otherTok, _ := s.Login("5.5.5.6", "victim@example.com", testPassword)
	if _, err := s.CreateCode(uid, "x", KindBot); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Me(p); !v.EmailUnproven || v.EmailVerified {
		t.Fatalf("me: %+v", v)
	}
	res, err := s.SendVerifyCode(p)
	if err != nil || res.Email != "victim@example.com" || res.ResendAfter != 60 || res.ExpiresIn != 900 {
		t.Fatalf("send: %+v %v", res, err)
	}
	var soon *TooSoonError
	if _, err := s.SendVerifyCode(p); !errors.As(err, &soon) {
		t.Fatalf("too soon: %v", err)
	}
	code := lastCode(t, s, "victim@example.com")
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	var cw *CodeWrongError
	if _, err := s.VerifyMe(p, "1.1.1.1", wrong); !errors.As(err, &cw) || cw.AttemptsLeft != 4 {
		t.Fatalf("wrong: %v", err)
	}
	got, err := s.VerifyMe(p, "1.1.1.1", code)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.Email != "victim@example.com" {
		t.Fatalf("principal %+v", got)
	}
	if v, _ := s.Me(p); v.EmailUnproven || !v.EmailVerified {
		t.Fatalf("me after: %+v", v)
	}
	if _, ok, _ := s.AuthenticateSession(tok); !ok {
		t.Error("current session ended")
	}
	if _, ok, _ := s.AuthenticateSession(otherTok); ok {
		t.Error("other session survives")
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM extension_codes WHERE user_id = ? AND revoked_at IS NULL`, uid); n != 0 {
		t.Errorf("codes left %d", n)
	}
	rec.mu.Lock()
	if len(rec.codes) != 1 || len(rec.sessions) < 1 {
		t.Errorf("sockets closed: codes %v sessions %v", rec.codes, rec.sessions)
	}
	rec.mu.Unlock()
	if _, err := s.SendVerifyCode(p); !errors.Is(err, ErrAlreadyVerified) {
		t.Fatalf("already: %v", err)
	}
	if _, err := s.VerifyMe(p, "1.1.1.1", code); !errors.Is(err, ErrAlreadyVerified) {
		t.Fatalf("already verify: %v", err)
	}
	_ = clk
}

func TestC2_SignedInVerifyLocksAfterFiveAndExpires(t *testing.T) {
	s, clk, _, _, tok := unprovenAccount(t)
	p, _, _ := s.AuthenticateSession(tok)
	if _, err := s.SendVerifyCode(p); err != nil {
		t.Fatal(err)
	}
	code := lastCode(t, s, "victim@example.com")
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for i := 0; i < 4; i++ {
		s.VerifyMe(p, "1.1.1.1", wrong)
	}
	if _, err := s.VerifyMe(p, "1.1.1.1", wrong); !errors.Is(err, ErrCodeLocked) {
		t.Fatalf("fifth: %v", err)
	}
	if _, err := s.VerifyMe(p, "1.1.1.1", code); !errors.Is(err, ErrCodeLocked) {
		t.Fatalf("right code after lock: %v", err)
	}
	clk.advance(2 * time.Minute)
	if _, err := s.SendVerifyCode(p); err != nil {
		t.Fatal(err)
	}
	clk.advance(16 * time.Minute)
	if _, err := s.VerifyMe(p, "1.1.1.1", lastCode(t, s, "victim@example.com")); !errors.Is(err, ErrCodeExpired) {
		t.Fatalf("expired: %v", err)
	}
}

func TestC2_VerifyRoutesOffAnswer503(t *testing.T) {
	s, _ := offService(t)
	if _, _, err := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com")); err != nil {
		t.Fatal(err)
	}
	p := Principal{UserID: mustUserID(t, s, "u@example.com"), Email: "u@example.com"}
	if _, err := s.SendVerifyCode(p); !errors.Is(err, ErrEmailOff) {
		t.Fatalf("send: %v", err)
	}
	if _, err := s.VerifyMe(p, "1.1.1.1", "123456"); !errors.Is(err, ErrEmailOff) {
		t.Fatalf("verify: %v", err)
	}
}

func TestC2_VerifyRoutesHTTP(t *testing.T) {
	s, _, _, _, _ := unprovenAccount(t)
	a := newAPI(t, s)
	c := newClient()
	if code, b := a.call(c, "POST", "/api/auth/login", map[string]string{"email": "victim@example.com", "password": testPassword}, nil); code != 200 {
		t.Fatalf("login %d %s", code, b)
	}
	code, b := a.call(c, "POST", "/api/me/verify/send", map[string]string{}, nil)
	if code != 200 || obj(t, b)["email"] != "victim@example.com" || obj(t, b)["resend_after"] != float64(60) || obj(t, b)["expires_in"] != float64(900) {
		t.Fatalf("send %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/me/verify/send", map[string]string{}, nil); code != 429 || obj(t, b)["error"] != "too_soon" {
		t.Fatalf("too soon %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/me/verify", map[string]string{"code": "000000"}, nil); code != 400 || obj(t, b)["error"] != "code_wrong" {
		t.Fatalf("wrong %d %s", code, b)
	}
	code, b = a.call(c, "POST", "/api/me/verify", map[string]string{"code": lastCode(t, s, "victim@example.com")}, nil)
	var me map[string]any
	json.Unmarshal(b, &me)
	if code != 200 || me["email_verified"] != true || me["email_unproven"] != false {
		t.Fatalf("verify %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/me/verify/send", map[string]string{}, nil); code != 409 || obj(t, b)["error"] != "already_verified" {
		t.Fatalf("already %d %s", code, b)
	}
}

func TestC2_AdminCustomersCarryEmailVerifiedAndFunnelHidesVerifiedWhileOff(t *testing.T) {
	s, _ := offService(t)
	s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com"))
	uid := mustUserID(t, s, "u@example.com")
	page, err := s.ListCustomers(CustomerFilter{})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].EmailVerified {
		t.Fatalf("list: %+v %v", page, err)
	}
	b, _ := json.Marshal(page.Rows[0])
	var m map[string]any
	json.Unmarshal(b, &m)
	if v, ok := m["email_verified"]; !ok || v != false {
		t.Fatalf("row json: %s", b)
	}
	d, err := s.Customer(uid)
	if err != nil || d.EmailVerified {
		t.Fatalf("detail: %v", err)
	}
	s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE id = ?`, uid)
	if d, _ := s.Customer(uid); !d.EmailVerified {
		t.Fatal("detail not verified")
	}
	o, _ := s.Overview("")
	jb, _ := json.Marshal(o)
	var om struct{ Funnel map[string]any }
	json.Unmarshal(jb, &om)
	if v, ok := om.Funnel["verified"]; !ok || v != nil {
		t.Fatalf("off funnel: %s", jb)
	}
	s.SetMailer(LogMailer{})
	o, _ = s.Overview("")
	jb, _ = json.Marshal(o)
	json.Unmarshal(jb, &om)
	if om.Funnel["verified"] != float64(1) {
		t.Fatalf("on funnel: %s", jb)
	}
}

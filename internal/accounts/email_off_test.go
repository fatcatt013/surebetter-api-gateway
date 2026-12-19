package accounts

import (
	"errors"
	"testing"
	"time"
)

// offService is a service with sign-ups open and the email provider off.
func offService(t *testing.T) (*Service, *fakeClock) {
	t.Helper()
	s, clk, _ := newTestService(t)
	s.SetMailer(OffMailer{})
	openSignups(t, s)
	return s, clk
}

func emailLogRows(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM email_log`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEmailOff_SignupSignsInWithoutACode(t *testing.T) {
	s, _ := offService(t)
	if s.EmailEnabled() {
		t.Fatal("email enabled")
	}
	res, tok, err := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com"))
	if err != nil || !res.SignedIn || tok == "" || res.User == nil || res.User.Email != "u@example.com" || res.User.EmailVerified ||
		res.User.EmailEnabled {
		t.Fatalf("signup: %+v %q %v", res, tok, err)
	}
	if _, ok, err := s.AuthenticateSession(tok); err != nil || !ok {
		t.Fatalf("session: %v", err)
	}
	var codes, acc int
	s.db.QueryRow(`SELECT COUNT(*) FROM email_codes`).Scan(&codes)
	s.db.QueryRow(`SELECT COUNT(*) FROM terms_acceptances`).Scan(&acc)
	if codes != 0 || acc != 2 || emailLogRows(t, s) != 0 {
		t.Fatalf("codes %d acceptances %d mails %d", codes, acc, emailLogRows(t, s))
	}
	// Taken, verified or not: no takeover without a mailbox proof.
	if _, _, err := s.SignupFrom(ClientInfo{IP: "1.1.1.2"}, validSignup("u@example.com")); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("unverified repeat: %v", err)
	}
	s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE email = 'u@example.com'`)
	if _, _, err := s.SignupFrom(ClientInfo{IP: "1.1.1.3"}, validSignup("u@example.com")); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("verified repeat: %v", err)
	}
}

func TestEmailOn_SignupDoesNotSignIn(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	res, tok, err := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com"))
	if err != nil || res.SignedIn || res.User != nil || tok != "" || res.ResendAfter != 60 {
		t.Fatalf("%+v %q %v", res, tok, err)
	}
}

func TestEmailOff_LimitsStillApply(t *testing.T) {
	s, _ := offService(t)
	for i := 0; i < 10; i++ {
		if _, _, err := s.SignupFrom(ClientInfo{IP: "5.5.5.5"}, validSignup("u"+string(rune('a'+i))+"@example.com")); err != nil {
			t.Fatal(err)
		}
	}
	var locked *LockedError
	if _, _, err := s.SignupFrom(ClientInfo{IP: "5.5.5.5"}, validSignup("z@example.com")); !errors.As(err, &locked) {
		t.Fatalf("ip limit: %v", err)
	}
}

func TestEmailOff_UnverifiedAccountLogsIn(t *testing.T) {
	s, _ := offService(t)
	s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com"))
	if p, tok, err := s.Login("6.6.6.6", "u@example.com", testPassword); err != nil || tok == "" || p.Email != "u@example.com" {
		t.Fatalf("login: %v", err)
	}
	if emailLogRows(t, s) != 0 {
		t.Fatal("a mail was queued")
	}
}

func TestEmailOff_RoutesThatOnlySendAnswerEmailOff(t *testing.T) {
	s, _ := offService(t)
	if _, err := s.Forgot("1.1.1.1", "u@example.com"); !errors.Is(err, ErrEmailOff) {
		t.Fatalf("forgot: %v", err)
	}
	if _, err := s.ResendCode("1.1.1.1", "u@example.com"); !errors.Is(err, ErrEmailOff) {
		t.Fatalf("resend: %v", err)
	}
	if _, err := s.SendTestMail(Actor{ID: 1, Email: "o@example.com", Role: StaffOwner}); !errors.Is(err, ErrEmailOff) {
		t.Fatalf("test mail: %v", err)
	}
	p, _ := mustUser(t, s, "w@example.com", RoleUser)
	if _, err := s.ChangeEmailVerify(p, "1.1.1.1", "123456"); !errors.Is(err, ErrEmailOff) {
		t.Fatalf("verify change: %v", err)
	}
	if emailLogRows(t, s) != 0 {
		t.Fatal("a mail was queued")
	}
}

func TestEmailOff_ChangeEmailAtOnce(t *testing.T) {
	s, clk := offService(t)
	res, _, _ := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com"))
	_ = res
	var uid int64
	s.db.QueryRow(`SELECT id FROM users WHERE email = 'u@example.com'`).Scan(&uid)
	p := Principal{UserID: uid, Email: "u@example.com", Role: RoleUser}
	// a reset link mailed earlier to the old address is void after the change
	now := s.nowMs()
	s.db.Exec(`INSERT INTO reset_links (user_id, token_hash, ip, created_at, expires_at, email) VALUES (?, 'h', '', ?, ?, 'u@example.com')`, uid, now, now+3600000)
	s.SignupFrom(ClientInfo{IP: "1.1.1.2"}, validSignup("taken@example.com"))

	if _, err := s.ChangeEmailNow(p, "9.9.9.9", "new@example.com", "wrong password!"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := s.ChangeEmailNow(p, "9.9.9.9", "u@example.com", testPassword); err == nil {
		t.Fatal("same address accepted")
	} else if fe := (*FieldError)(nil); !errors.As(err, &fe) {
		t.Fatalf("same address: %v", err)
	}
	if _, err := s.ChangeEmailNow(p, "9.9.9.9", "taken@example.com", testPassword); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("pending sign-up holds the address: %v", err)
	}
	if _, err := s.ChangeEmailNow(p, "9.9.9.9", "nonsense", testPassword); !errors.Is(err, ErrInvalidEmail) {
		t.Fatalf("invalid: %v", err)
	}
	got, err := s.ChangeEmailNow(p, "9.9.9.9", "New@Example.com", testPassword)
	if err != nil || got.Email != "new@example.com" {
		t.Fatalf("change: %+v %v", got, err)
	}
	var email string
	var verified *int64
	var linkExp int64
	s.db.QueryRow(`SELECT email, email_verified_at FROM users WHERE id = ?`, uid).Scan(&email, &verified)
	s.db.QueryRow(`SELECT expires_at FROM reset_links WHERE user_id = ?`, uid).Scan(&linkExp)
	if email != "new@example.com" || verified != nil || linkExp > s.nowMs() || emailLogRows(t, s) != 0 {
		t.Fatalf("email %q verified %v linkExp %d", email, verified, linkExp)
	}
	// cooldown: a second change within the minute is too soon, then fine
	p.Email = got.Email
	var soon *TooSoonError
	if _, err := s.ChangeEmailNow(p, "9.9.9.9", "third@example.com", testPassword); !errors.As(err, &soon) {
		t.Fatalf("cooldown: %v", err)
	}
	clk.advance(time.Minute)
	if _, err := s.ChangeEmailNow(p, "9.9.9.9", "third@example.com", testPassword); err != nil {
		t.Fatalf("after the minute: %v", err)
	}
}

func TestEmailOff_StaffResetWorksForUnverifiedAccounts(t *testing.T) {
	s, _ := offService(t)
	s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("u@example.com"))
	var uid int64
	s.db.QueryRow(`SELECT id FROM users WHERE email = 'u@example.com'`).Scan(&uid)
	adm, _ := mustUser(t, s, "adm@example.com", RoleAdmin)
	r, err := s.CreateReset(adm.UserID, uid)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, ok, err := s.CheckReset("2.2.2.2", r.Code); err != nil || !ok {
		t.Fatalf("check: %v %v", ok, err)
	}
	if _, _, err := s.ResetPasswordFrom(ClientInfo{IP: "2.2.2.2"}, r.Code, "another long password"); err != nil {
		t.Fatalf("reset: %v", err)
	}
	// with email on, a classic unverified (never unproven) account stays refused; an unproven one is allowed
	s.SetMailer(&fakeMailer{})
	if _, err := s.CreateReset(adm.UserID, uid); err != nil {
		t.Fatalf("email on, unproven: %v", err)
	}
	s.db.Exec(`UPDATE users SET email_unproven_at = NULL WHERE id = ?`, uid)
	if _, err := s.CreateReset(adm.UserID, uid); !errors.Is(err, ErrUserUnverified) {
		t.Fatalf("email on, classic: %v", err)
	}
}

func TestEmailOff_AdminCardAndOverview(t *testing.T) {
	s, _ := offService(t)
	st, err := s.EmailStatus()
	if err != nil || st.Provider != "off" || st.Status != "off" {
		t.Fatalf("%+v %v", st, err)
	}
	// even with old failed rows of the same provider name, off raises nothing
	insertMailAs(t, s, "off", "failed", "x", s.nowMs())
	rows, err := s.attention(s.nowMs())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Kind == "email_bounces" {
			t.Fatalf("attention: %+v", r)
		}
	}
}

func TestEmailOff_PublicPlansAndMeSayIt(t *testing.T) {
	s, _, _ := newTestService(t)
	if pp, _ := s.PublicPlans(); !pp.EmailEnabled {
		t.Fatal("log: email_enabled false")
	}
	s2, _ := offService(t)
	if pp, _ := s2.PublicPlans(); pp.EmailEnabled {
		t.Fatal("off: email_enabled true")
	}
}

func TestHTTP_EmailOffSignupSetsTheCookie(t *testing.T) {
	s, _ := offService(t)
	a := newAPI(t, s)
	c := newClient()
	body := map[string]any{"email": "h@example.com", "password": testPassword, "adult": true, "accept_terms": true, "plan": "live"}
	code, b := a.call(c, "POST", "/api/auth/signup", body, nil)
	m := obj(t, b)
	if code != 201 || m["signed_in"] != true || m["email"] != "h@example.com" || m["plan"].(map[string]any)["slug"] != "live" ||
		m["user"].(map[string]any)["email_verified"] != false || m["user"].(map[string]any)["email_enabled"] != false {
		t.Fatalf("signup: %d %s", code, b)
	}
	if _, has := m["resend_after"]; has {
		t.Fatalf("a code timer in %s", b)
	}
	if code, b := a.call(c, "GET", "/api/auth/me", nil, nil); code != 200 || obj(t, b)["email_enabled"] != false {
		t.Fatalf("me: %d %s", code, b)
	}
	if code, b := a.call(newClient(), "POST", "/api/auth/signup", body, nil); code != 409 || obj(t, b)["error"] != "email_taken" {
		t.Fatalf("repeat: %d %s", code, b)
	}
	if code, b := a.call(newClient(), "POST", "/api/auth/forgot", map[string]string{"email": "h@example.com"}, nil); code != 503 || obj(t, b)["error"] != "email_off" {
		t.Fatalf("forgot: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/me/email", map[string]string{"email": "n@example.com", "password": testPassword}, nil); code != 200 ||
		obj(t, b)["changed"] != true || obj(t, b)["email"] != "n@example.com" || obj(t, b)["user"].(map[string]any)["email"] != "n@example.com" {
		t.Fatalf("change email: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/me/email/verify", map[string]string{"code": "123456"}, nil); code != 503 || obj(t, b)["error"] != "email_off" {
		t.Fatalf("verify: %d %s", code, b)
	}
	if code, b := a.call(newClient(), "GET", "/api/auth/me", nil, nil); code != 401 {
		t.Fatalf("anon me: %d %s", code, b)
	}
}

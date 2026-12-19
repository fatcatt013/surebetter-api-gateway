package accounts

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

// openSignups switches sign-ups to Open and publishes Terms v3 and Privacy v2.
func openSignups(t *testing.T, s *Service) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE settings SET value = '"open"' WHERE key = 'signup_mode'`); err != nil {
		t.Fatal(err)
	}
	for _, v := range [][2]string{{"terms", "3"}, {"privacy", "2"}} {
		if _, err := s.PublishTerms(Actor{Email: "o@example.com", Role: StaffOwner}, v[0], v[1], ""); err != nil {
			t.Fatal(err)
		}
	}
}

var codeInMail = regexp.MustCompile(`\n([0-9]{6})\n`)

// lastCode is the 6-digit code of the newest mail to email (the mailer does not run in tests: bodies stay).
func lastCode(t *testing.T, s *Service, email string) string {
	t.Helper()
	var body string
	if err := s.db.QueryRow(`SELECT body_text FROM email_log WHERE to_email = ? ORDER BY id DESC LIMIT 1`, email).Scan(&body); err != nil {
		t.Fatalf("no mail to %s: %v", email, err)
	}
	m := codeInMail.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no code in %q", body)
	}
	return m[1]
}

func mailCount(t *testing.T, s *Service, email string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM email_log WHERE to_email = ?`, email).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func validSignup(email string) SignupInput {
	return SignupInput{Email: email, Password: testPassword, Adult: true, AcceptTerms: true}
}

func TestSignup_ClosedUnpublishedAndBadInput(t *testing.T) {
	s, _, _ := newTestService(t)
	if _, err := s.Signup("1.1.1.1", validSignup("n@example.com")); !errors.Is(err, ErrSignupsClosed) {
		t.Fatalf("invite only: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE settings SET value = '"open"' WHERE key = 'signup_mode'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Signup("1.1.1.1", validSignup("n@example.com")); !errors.Is(err, ErrTermsUnpublished) {
		t.Fatalf("no terms: %v", err)
	}
	openSignups(t, s)
	for field, change := range map[string]func(*SignupInput){
		"adult":        func(in *SignupInput) { in.Adult = false },
		"accept_terms": func(in *SignupInput) { in.AcceptTerms = false },
		"plan":         func(in *SignupInput) { in.Plan = "nope" },
		"period":       func(in *SignupInput) { in.Plan, in.Period = "live", "weekly" },
	} {
		in := validSignup("n@example.com")
		change(&in)
		var fe *FieldError
		if _, err := s.Signup("1.1.1.1", in); !errors.As(err, &fe) || fe.Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	if _, err := s.Signup("1.1.1.1", validSignup("not-an-email")); !errors.Is(err, ErrInvalidEmail) {
		t.Errorf("email: %v", err)
	}
	weak := validSignup("n@example.com")
	weak.Password = "short"
	if _, err := s.Signup("1.1.1.1", weak); !errors.Is(err, ErrWeakPassword) {
		t.Errorf("password: %v", err)
	}
	mustUser(t, s, "taken@example.com", RoleUser)
	if _, err := s.Signup("1.1.1.1", validSignup("Taken@example.com")); !errors.Is(err, ErrEmailTaken) {
		t.Errorf("a verified account: %v", err)
	}
}

func TestSignup_CreatesAnUnverifiedAccountAndSendsACode(t *testing.T) {
	s, clk, _ := newTestService(t)
	openSignups(t, s)
	in := validSignup(" New@Example.com ")
	in.Plan, in.Period = "live", "quarterly"
	res, err := s.Signup("1.1.1.1", in)
	if err != nil || res.Email != "new@example.com" || res.ResendAfter != 60 || res.ExpiresIn != 900 || res.Plan == nil ||
		res.Plan.Slug != "live" || res.Plan.Period != "quarterly" {
		t.Fatalf("sign up: %+v %v", res, err)
	}
	var uid int64
	var verified sql.NullInt64
	var plan sql.NullString
	if err := s.db.QueryRow(`SELECT id, email_verified_at, signup_plan FROM users WHERE email = 'new@example.com'`).
		Scan(&uid, &verified, &plan); err != nil || verified.Valid || plan.String != "live:quarterly" {
		t.Fatalf("user: %v %v %v", verified, plan, err)
	}
	var terms, subs int
	s.db.QueryRow(`SELECT COUNT(*) FROM terms_acceptances WHERE user_id = ?`, uid).Scan(&terms)
	s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ?`, uid).Scan(&subs)
	if terms != 2 || subs != 0 {
		t.Fatalf("terms %d subscriptions %d", terms, subs)
	}
	code := lastCode(t, s, "new@example.com")
	var hash string
	s.db.QueryRow(`SELECT code_hash FROM email_codes WHERE user_id = ?`, uid).Scan(&hash)
	if hash == "" || strings.Contains(hash, code) {
		t.Fatalf("the code is not stored hashed: %q", hash)
	}

	clk.advance(20 * time.Second) // signing up again within the minute: refused, nothing changes (security review C1)
	again := validSignup("new@example.com")
	again.Password = "another password 1"
	var soon *TooSoonError
	if _, err := s.Signup("1.1.1.1", again); !errors.As(err, &soon) || soon.RetryAfter != 40*time.Second || mailCount(t, s, "new@example.com") != 1 {
		t.Fatalf("again at once: %v", err)
	}
	var stillPlan sql.NullString
	var hashNow string
	s.db.QueryRow(`SELECT signup_plan, password_hash FROM users WHERE id = ?`, uid).Scan(&stillPlan, &hashNow)
	if stillPlan.String != "live:quarterly" || !verifyPassword(testPassword, hashNow) {
		t.Fatalf("a refused re-sign-up changed the account: %v", stillPlan)
	}
	clk.advance(time.Minute)
	if _, err := s.Signup("1.1.1.1", again); err != nil || mailCount(t, s, "new@example.com") != 2 {
		t.Fatalf("again after a minute: %v", err)
	}
	var open int
	s.db.QueryRow(`SELECT COUNT(*) FROM email_codes WHERE user_id = ? AND superseded_at IS NULL`, uid).Scan(&open)
	if open != 1 {
		t.Fatalf("open codes: %d", open)
	}
	if err := s.db.QueryRow(`SELECT signup_plan FROM users WHERE id = ?`, uid).Scan(&plan); err != nil || plan.Valid {
		t.Fatalf("the plan was not replaced: %v", plan)
	}
}

func TestSignup_FiveCodesAnHour(t *testing.T) {
	s, clk, _ := newTestService(t)
	openSignups(t, s)
	for i := 0; i < 5; i++ {
		if _, err := s.Signup("1.1.1.1", validSignup("h@example.com")); err != nil {
			t.Fatalf("code %d: %v", i+1, err)
		}
		clk.advance(61 * time.Second)
	}
	var soon *TooSoonError
	if _, err := s.Signup("1.1.1.1", validSignup("h@example.com")); !errors.As(err, &soon) || soon.RetryAfter <= 0 || soon.RetryAfter > time.Hour {
		t.Fatalf("a sixth code within the hour: %v", err)
	}
}

func TestVerify_WrongLockedExpiredThenSignedIn(t *testing.T) {
	s, clk, _ := newTestService(t)
	openSignups(t, s)
	if _, err := s.Signup("1.1.1.1", validSignup("v@example.com")); err != nil {
		t.Fatal(err)
	}
	ip := ClientInfo{IP: "5.5.5.5"}
	code := lastCode(t, s, "v@example.com")
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	var cw *CodeWrongError
	if _, _, err := s.VerifyEmail(ip, "v@example.com", wrong, testPassword); !errors.As(err, &cw) || cw.AttemptsLeft != 4 {
		t.Fatalf("first wrong: %v", err)
	}
	for i := 0; i < 3; i++ {
		s.VerifyEmail(ip, "v@example.com", wrong, testPassword)
	}
	if _, _, err := s.VerifyEmail(ip, "v@example.com", wrong, testPassword); !errors.Is(err, ErrCodeLocked) {
		t.Fatalf("fifth wrong: %v", err)
	}
	if _, _, err := s.VerifyEmail(ip, "v@example.com", code, testPassword); !errors.Is(err, ErrCodeLocked) {
		t.Fatalf("the right code after five wrong: %v", err)
	}
	clk.advance(time.Minute)
	if d, err := s.ResendCode("5.5.5.5", "v@example.com"); err != nil || d != codeCooldown {
		t.Fatalf("resend: %v %v", d, err)
	}
	code = lastCode(t, s, "v@example.com")
	clk.advance(16 * time.Minute)
	if _, _, err := s.VerifyEmail(ip, "v@example.com", code, testPassword); !errors.Is(err, ErrCodeExpired) {
		t.Fatalf("after 16 min: %v", err)
	}
	s.ResendCode("5.5.5.5", "v@example.com")
	code = lastCode(t, s, "v@example.com")
	p, token, err := s.VerifyEmail(ClientInfo{IP: "5.5.5.5", UserAgent: chromeUA}, " V@example.com ", code, testPassword)
	if err != nil || token == "" || p.Email != "v@example.com" || p.SessionID == 0 {
		t.Fatalf("verify: %+v %v", p, err)
	}
	if _, _, err := s.VerifyEmail(ip, "v@example.com", code, testPassword); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("again (a verified email answers like an unusable code): %v", err)
	}
	if _, _, err := s.Login("5.5.5.5", "v@example.com", testPassword); err != nil {
		t.Fatalf("log in after verifying: %v", err)
	}
	if _, _, err := s.VerifyEmail(ip, "nobody@example.com", code, testPassword); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("an unknown email: %v", err)
	}
}

func TestLogin_UnverifiedGetsACodeNotASession(t *testing.T) {
	s, clk, _ := newTestService(t)
	openSignups(t, s)
	s.Signup("1.1.1.1", validSignup("u@example.com"))
	var unv *UnverifiedError
	if _, _, err := s.Login("6.6.6.6", "u@example.com", testPassword); !errors.As(err, &unv) || unv.Email != "u@example.com" ||
		unv.ResendAfter <= 0 || mailCount(t, s, "u@example.com") != 1 {
		t.Fatalf("within the minute: %v", err)
	}
	clk.advance(time.Minute)
	if _, _, err := s.Login("6.6.6.6", "u@example.com", testPassword); !errors.As(err, &unv) || mailCount(t, s, "u@example.com") != 2 {
		t.Fatalf("after a minute: %v", err)
	}
	if _, _, err := s.Login("6.6.6.6", "u@example.com", "wrong password"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("a wrong password: %v", err)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM sessions s JOIN users u ON u.id = s.user_id WHERE u.email = 'u@example.com'`).Scan(&n)
	if n != 0 {
		t.Fatalf("sessions: %d", n)
	}
	if d, err := s.ResendCode("6.6.6.6", "nobody@example.com"); err != nil || d != codeCooldown {
		t.Fatalf("resend to an unknown address: %v %v", d, err)
	}
}

func TestHTTP_SignupVerifyLogin(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	c := newClient()
	body := map[string]any{"email": "h@example.com", "password": testPassword, "adult": true, "accept_terms": true, "plan": "live"}
	if code, b := a.call(c, "POST", "/api/auth/signup", body, nil); code != 403 || obj(t, b)["error"] != "signups_closed" {
		t.Fatalf("closed: %d %s", code, b)
	}
	openSignups(t, s)
	code, b := a.call(c, "POST", "/api/auth/signup", body, nil)
	if m := obj(t, b); code != 201 || m["resend_after"] != float64(60) || m["plan"].(map[string]any)["slug"] != "live" {
		t.Fatalf("signup: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/auth/verify", map[string]string{"email": "h@example.com", "code": "12345x", "password": testPassword}, nil); code != 400 ||
		obj(t, b)["error"] != "code_wrong" || obj(t, b)["attempts_left"] != float64(4) {
		t.Fatalf("wrong: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/auth/login", map[string]string{"email": "h@example.com", "password": testPassword}, nil); code != 403 ||
		obj(t, b)["error"] != "email_unverified" || obj(t, b)["email"] != "h@example.com" {
		t.Fatalf("login unverified: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/auth/verify", map[string]string{"email": "h@example.com", "code": lastCode(t, s, "h@example.com"), "password": testPassword}, nil); code != 200 ||
		obj(t, b)["email"] != "h@example.com" {
		t.Fatalf("verify: %d %s", code, b)
	}
	if code, _ := a.call(c, "GET", "/api/auth/me", nil, nil); code != 200 {
		t.Fatalf("signed in after verify: %d", code)
	}
	if code, b := a.call(c, "POST", "/api/auth/verify/resend", map[string]string{"email": "nobody@example.com"}, nil); code != 200 ||
		obj(t, b)["resend_after"] != float64(60) {
		t.Fatalf("resend: %d %s", code, b)
	}
}

func TestRegister_InviteRecordsTermsWhenAccepted(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s) // publishes Terms and Privacy; the sign-up mode does not matter for invites
	inv, _ := s.CreateInvite(0, RoleUser)
	var fe *FieldError
	in := RegisterInput{Code: inv.Code, Email: "i@example.com", Password: testPassword, AcceptTerms: true}
	if _, _, err := s.RegisterFrom(ClientInfo{IP: "1.2.3.4"}, in); !errors.As(err, &fe) || fe.Field != "adult" {
		t.Fatalf("terms without 18+: %v", err)
	}
	in.Adult = true
	p, _, err := s.RegisterFrom(ClientInfo{IP: "1.2.3.4"}, in)
	if err != nil {
		t.Fatal(err)
	}
	var terms, subs int
	s.db.QueryRow(`SELECT COUNT(*) FROM terms_acceptances WHERE user_id = ?`, p.UserID).Scan(&terms)
	s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND state = 'free' AND ended_at IS NULL`, p.UserID).Scan(&subs)
	if terms != 2 || subs != 1 {
		t.Fatalf("terms %d free subscriptions %d", terms, subs)
	}
	old, _ := s.CreateInvite(0, RoleUser) // today's frontend sends neither field
	p2, _, err := s.Register("1.2.3.4", old.Code, "j@example.com", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	s.db.QueryRow(`SELECT COUNT(*) FROM terms_acceptances WHERE user_id = ?`, p2.UserID).Scan(&terms)
	if terms != 0 {
		t.Fatalf("an old client recorded terms: %d", terms)
	}
}

func TestHTTP_InviteCheckShowsTheGift(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	inv, _ := s.CreateInvite(0, RoleUser)
	code, b := a.call(newClient(), "POST", "/api/auth/invite/check", map[string]string{"code": inv.Code}, nil)
	m := obj(t, b)
	if code != 200 || m["valid"] != true || m["plan"] != "Pro" || m["free"] != "forever" || m["free_until"] != nil {
		t.Fatalf("check: %d %s", code, b)
	}
}

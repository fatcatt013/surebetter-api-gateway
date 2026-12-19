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

	clk.advance(20 * time.Second) // signing up again within the minute: no new mail, the countdown goes on
	again := validSignup("new@example.com")
	again.Password = "another password 1"
	if res, err := s.Signup("1.1.1.1", again); err != nil || res.ResendAfter != 40 || res.Plan != nil || mailCount(t, s, "new@example.com") != 1 {
		t.Fatalf("again at once: %+v %v", res, err)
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

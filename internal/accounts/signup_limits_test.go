package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// I4: a taken email answers 409 before any hash, and every sign-up counts on the IP limit, so one IP cannot run
// unlimited argon2 hashes.
func TestSignup_TakenAnswersBeforeTheHashAndCountsOnTheIP(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	mustUser(t, s, "taken@example.com", RoleUser)
	before := argonRuns.Load()
	for i := 0; i < 10; i++ {
		if _, err := s.Signup("3.3.3.3", validSignup("taken@example.com")); !errors.Is(err, ErrEmailTaken) {
			t.Fatalf("sign-up %d: %v", i+1, err)
		}
	}
	if n := argonRuns.Load() - before; n != 0 {
		t.Fatalf("409 email_taken ran %d argon2 hashes", n)
	}
	var locked *LockedError
	if _, err := s.Signup("3.3.3.3", validSignup("fresh@example.com")); !errors.As(err, &locked) {
		t.Fatalf("the 11th sign-up from one IP within the hour: %v", err)
	}
}

// I4: parallel sign-ups from one IP hash at most 10 times.
func TestSignup_ParallelFromOneIPStopAtTen(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	var through atomic.Int64
	before := argonRuns.Load()
	parallel(30, func(i int) {
		_, err := s.Signup("4.4.4.4", validSignup(fmt.Sprintf("p%d@example.com", i)))
		var locked *LockedError
		if !errors.As(err, &locked) {
			through.Add(1)
		}
	})
	if n, h := through.Load(), argonRuns.Load()-before; n > 10 || h > 10 {
		t.Fatalf("30 parallel sign-ups from one IP: %d got past the limit, %d hashes (want at most 10)", n, h)
	}
}

// I4 + C1: a re-sign-up within the cooldown answers too_soon before any hash.
func TestSignup_TooSoonAnswersBeforeTheHash(t *testing.T) {
	s, clk, _ := newTestService(t)
	openSignups(t, s)
	if _, err := s.Signup("5.5.5.5", validSignup("w@example.com")); err != nil {
		t.Fatal(err)
	}
	clk.advance(30 * time.Second)
	before := argonRuns.Load()
	var soon *TooSoonError
	if _, err := s.Signup("5.5.5.6", validSignup("w@example.com")); !errors.As(err, &soon) || soon.RetryAfter != 30*time.Second {
		t.Fatalf("within the minute: %v", err)
	}
	if n := argonRuns.Load() - before; n != 0 {
		t.Fatalf("too_soon ran %d argon2 hashes", n)
	}
}

// M5: simultaneous first sign-ups of one new email: one creates it, the others answer like a re-sign-up within the
// cooldown (too_soon), never email_taken.
func TestSignup_SimultaneousFirstSignupsOfOneEmail(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	var created, soon, other atomic.Int64
	parallel(8, func(i int) {
		_, err := s.Signup(fmt.Sprintf("6.6.6.%d", i), validSignup("same@example.com"))
		var ts *TooSoonError
		switch {
		case err == nil:
			created.Add(1)
		case errors.As(err, &ts):
			soon.Add(1)
		default:
			other.Add(1)
			t.Errorf("sign-up %d: %v", i, err)
		}
	})
	if created.Load() != 1 || soon.Load() != 7 || mailCount(t, s, "same@example.com") != 1 {
		t.Fatalf("created %d, too_soon %d, other %d, mails %d", created.Load(), soon.Load(), other.Load(), mailCount(t, s, "same@example.com"))
	}
}

// M1: resend answers the same 60 s whatever the email's state, and every request counts on the IP.
func TestResend_AlwaysSixtyAndCountedPerIP(t *testing.T) {
	s, clk, _ := newTestService(t)
	openSignups(t, s)
	if _, err := s.Signup("1.1.1.1", validSignup("r@example.com")); err != nil {
		t.Fatal(err)
	}
	clk.advance(20 * time.Second)
	if d, err := s.ResendCode("8.8.8.1", "r@example.com"); err != nil || d != codeCooldown || mailCount(t, s, "r@example.com") != 1 {
		t.Fatalf("within the cooldown: %v %v", d, err)
	}
	for i := 0; i < 4; i++ { // the hourly cap (5 codes)
		clk.advance(61 * time.Second)
		s.ResendCode("8.8.8.1", "r@example.com")
	}
	clk.advance(61 * time.Second)
	if d, err := s.ResendCode("8.8.8.1", "r@example.com"); err != nil || d != codeCooldown || mailCount(t, s, "r@example.com") != 5 {
		t.Fatalf("past the hourly cap: %v %v (mails %d)", d, err, mailCount(t, s, "r@example.com"))
	}
	for i := 0; i < 20; i++ {
		if d, err := s.ResendCode("8.8.8.2", fmt.Sprintf("nobody%d@example.com", i)); err != nil || d != codeCooldown {
			t.Fatalf("resend %d: %v %v", i+1, d, err)
		}
	}
	var locked *LockedError
	if _, err := s.ResendCode("8.8.8.2", "nobody@example.com"); !errors.As(err, &locked) {
		t.Fatalf("the 21st resend from one IP: %v", err)
	}
}

// I5: an abandoned unverified sign-up does not block an invite registration of its email: the invite takes the row
// over (new password, verified, the invite's gift) and voids its open codes. Verified or disabled rows stay 409.
func TestRegister_InviteTakesOverAnUnverifiedAccount(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	in := validSignup("pending@example.com")
	in.Password = "abandoned password 1"
	in.Plan = "live"
	if _, err := s.Signup("1.1.1.1", in); err != nil {
		t.Fatal(err)
	}
	code := lastCode(t, s, "pending@example.com")
	var pendingID int64
	s.db.QueryRow(`SELECT id FROM users WHERE email = 'pending@example.com'`).Scan(&pendingID)
	inv, _ := s.CreateInvite(0, RoleUser)
	p, token, err := s.Register("2.2.2.2", inv.Code, "pending@example.com", testPassword)
	if err != nil || token == "" || p.UserID != pendingID {
		t.Fatalf("register over the pending row: %+v %v", p, err)
	}
	var verified, plan sql.NullString
	var subs, openCodes int
	s.db.QueryRow(`SELECT email_verified_at, signup_plan FROM users WHERE id = ?`, pendingID).Scan(&verified, &plan)
	s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND state = 'free' AND ended_at IS NULL`, pendingID).Scan(&subs)
	s.db.QueryRow(`SELECT COUNT(*) FROM email_codes WHERE user_id = ? AND used_at IS NULL AND superseded_at IS NULL`, pendingID).Scan(&openCodes)
	if !verified.Valid || plan.Valid || subs != 1 || openCodes != 0 {
		t.Fatalf("verified %v, plan %v, free subscriptions %d, open codes %d", verified, plan, subs, openCodes)
	}
	if _, _, err := s.VerifyEmail(ClientInfo{IP: "3.3.3.3"}, "pending@example.com", code, "abandoned password 1"); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("the old code: %v", err)
	}
	if _, _, err := s.Login("3.3.3.3", "pending@example.com", "abandoned password 1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("the abandoned password: %v", err)
	}
	if _, _, err := s.Login("3.3.3.3", "pending@example.com", testPassword); err != nil {
		t.Fatalf("the invite's password: %v", err)
	}
	inv2, _ := s.CreateInvite(0, RoleUser)
	if _, _, err := s.Register("2.2.2.2", inv2.Code, "pending@example.com", testPassword); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("a verified account: %v", err)
	}
	off, _ := mustUser(t, s, "off@example.com", RoleUser)
	s.SetDisabled(0, off.UserID, true)
	if _, err := s.db.Exec(`UPDATE users SET email_verified_at = NULL WHERE id = ?`, off.UserID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Register("2.2.2.2", inv2.Code, "off@example.com", testPassword); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("a disabled account: %v", err)
	}
}

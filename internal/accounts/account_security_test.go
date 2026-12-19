package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// C1 (review 2): a reset link mailed to the old address stops working once the email changes, and reset/check never
// shows the new address through it.
func TestResetLink_DeadAfterAnEmailChange(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "old@example.com", RoleUser)
	s.Forgot("7.7.7.7", "old@example.com")
	s.waitBackground()
	tok := lastLink(t, s, "old@example.com") // whoever reads the old mailbox has it
	if _, err := s.ChangeEmailStart(p, "9.9.9.9", "new@example.com", testPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeEmailVerify(p, "9.9.9.9", lastCode(t, s, "new@example.com")); err != nil {
		t.Fatal(err)
	}
	if chk, err := s.CheckResetLink("7.7.7.7", tok); err != nil || chk.Valid || chk.Email != "" {
		t.Fatalf("check after the email change: %+v %v", chk, err)
	}
	if _, _, err := s.ResetWithLink(ClientInfo{IP: "7.7.7.7"}, tok, "attacker password 1"); err == nil {
		t.Fatal("the old link set a password after the email change")
	}
	if _, _, err := s.Login("8.8.8.8", "new@example.com", testPassword); err != nil {
		t.Fatalf("the owner's password: %v", err)
	}
}

// C1 (review 2): a link is only good for the address it was mailed to, even if nothing voided it.
func TestResetLink_OnlyForTheAddressItWentTo(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "old@example.com", RoleUser)
	s.Forgot("7.7.7.7", "old@example.com")
	s.waitBackground()
	tok := lastLink(t, s, "old@example.com")
	if _, err := s.db.Exec(`UPDATE users SET email = 'moved@example.com' WHERE id = ?`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if chk, err := s.CheckResetLink("7.7.7.7", tok); err != nil || chk.Valid || chk.Email != "" {
		t.Fatalf("check: %+v %v", chk, err)
	}
	if _, _, err := s.ResetWithLink(ClientInfo{IP: "7.7.7.7"}, tok, "attacker password 1"); !errors.Is(err, ErrResetInvalid) {
		t.Fatalf("use: %v", err)
	}
}

// I1 (review 2): wrong current passwords count on the IP's lock key, so an IPv6 /64 locks like a login does.
func TestConfirmPassword_WrongPasswordsLockTheIPv6Network(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "c@example.com", RoleUser)
	for i := 1; i <= 5; i++ {
		if err := s.ChangePassword(p, fmt.Sprintf("2001:db8::%d", i), "not my password", "a new password 42"); !errors.Is(err, ErrWrongPassword) {
			t.Fatalf("wrong %d: %v", i, err)
		}
	}
	var locked *LockedError
	if err := s.ChangePassword(p, "2001:db8::99", testPassword, "a new password 42"); !errors.As(err, &locked) {
		t.Fatalf("from the same /64 after 5 wrong: %v", err)
	}
}

// I1 (review 2): a stolen session cannot guess the password by rotating IPs: 10 wrong current passwords an hour lock
// the account's password checks (change password, change email, delete) for 15 min, answered like the login lock.
func TestConfirmPassword_TenWrongAnHourLockTheAccount(t *testing.T) {
	s, clk, _ := newTestService(t)
	p, _ := mustUser(t, s, "c@example.com", RoleUser)
	for i := 1; i <= 10; i++ {
		if err := s.ChangePassword(p, fmt.Sprintf("10.0.%d.1", i), "not my password", "a new password 42"); !errors.Is(err, ErrWrongPassword) {
			t.Fatalf("wrong %d: %v", i, err)
		}
	}
	var locked *LockedError
	if err := s.ChangePassword(p, "10.1.0.1", testPassword, "a new password 42"); !errors.As(err, &locked) || locked.RetryAfter != 15*time.Minute {
		t.Fatalf("change password after 10 wrong: %v", err)
	}
	if _, err := s.ChangeEmailStart(p, "10.1.0.2", "new@example.com", testPassword); !errors.As(err, &locked) {
		t.Fatalf("change email after 10 wrong: %v", err)
	}
	if err := s.DeleteAccount(p, "10.1.0.3", testPassword); !errors.As(err, &locked) {
		t.Fatalf("delete after 10 wrong: %v", err)
	}
	clk.advance(15 * time.Minute)
	if err := s.ChangePassword(p, "10.1.0.4", testPassword, "a new password 42"); err != nil {
		t.Fatalf("after the lock: %v", err)
	}
	for i := 0; i < 15; i++ { // right passwords are not failures
		if err := s.ChangePassword(p, "10.1.0.5", "a new password 42", "a new password 42"); err != nil {
			t.Fatalf("right password %d: %v", i+1, err)
		}
	}
}

// I2 (review 2): nobody can register a deleted account's placeholder address (the whole .invalid TLD is refused), and
// the placeholder carries a random part, so a deletion never collides with an existing row.
func TestDeleteAccount_PlaceholderCannotBeTaken(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	p, _ := mustUser(t, s, "d@example.com", RoleUser)
	squat := fmt.Sprintf("deleted-%d@deleted.invalid", p.UserID)
	for _, e := range []string{squat, "someone@example.INVALID"} {
		if _, err := s.Signup("1.1.1.1", validSignup(e)); !errors.Is(err, ErrInvalidEmail) {
			t.Fatalf("sign up as %s: %v", e, err)
		}
		inv, _ := s.CreateInvite(0, RoleUser)
		if _, _, err := s.Register("1.1.1.2", inv.Code, e, testPassword); !errors.Is(err, ErrInvalidEmail) {
			t.Fatalf("register as %s: %v", e, err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO users (email, password_hash, role, created_at) VALUES (?, '!', 'user', 1)`, squat); err != nil {
		t.Fatal(err) // a row from before the rule
	}
	if err := s.DeleteAccount(p, "1.1.1.3", testPassword); err != nil {
		t.Fatalf("delete with the old placeholder taken: %v", err)
	}
	var email string
	s.db.QueryRow(`SELECT email FROM users WHERE id = ?`, p.UserID).Scan(&email)
	if !regexp.MustCompile(fmt.Sprintf(`^deleted-%d-[0-9a-f]{12}@deleted\.invalid$`, p.UserID)).MatchString(email) {
		t.Fatalf("placeholder: %q", email)
	}
}

// I3 (review 2): asking for a code to another address within the minute answers too_soon (nothing sent, the open code
// stays); after it a new code goes to the new address; the answer always names the address the open code went to.
func TestHTTP_ChangeEmailToAnotherAddressWithinTheMinute(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := newAPI(t, s)
	_, tok := mustUser(t, s, "old@example.com", RoleUser)
	ck := map[string]string{"Cookie": CookieName + "=" + tok}
	start := func(email string) (int, map[string]any) {
		code, b := a.call(newClient(), "POST", "/api/me/email", map[string]string{"email": email, "password": testPassword}, ck)
		return code, obj(t, b)
	}
	if code, m := start("a@example.com"); code != 200 || m["email"] != "a@example.com" {
		t.Fatalf("to a: %d %v", code, m)
	}
	clk.advance(20 * time.Second)
	if code, m := start("b@example.com"); code != 429 || m["error"] != "too_soon" || m["resend_after"] != float64(40) || mailCount(t, s, "b@example.com") != 0 {
		t.Fatalf("to b within the minute: %d %v", code, m)
	}
	if code, m := start("A@example.com"); code != 200 || m["email"] != "a@example.com" || m["resend_after"] != float64(40) || mailCount(t, s, "a@example.com") != 1 {
		t.Fatalf("to a again within the minute: %d %v", code, m)
	}
	clk.advance(41 * time.Second)
	if code, m := start("b@example.com"); code != 200 || m["email"] != "b@example.com" || mailCount(t, s, "b@example.com") != 1 {
		t.Fatalf("to b after the minute: %d %v", code, m)
	}
	var open int
	var to string
	s.db.QueryRow(`SELECT COUNT(*), MAX(email) FROM email_codes WHERE purpose = 'email_change' AND used_at IS NULL AND superseded_at IS NULL`).Scan(&open, &to)
	if open != 1 || to != "b@example.com" {
		t.Fatalf("open codes %d to %s", open, to)
	}
}

// I4 (review 2): a pending (unverified) sign-up does not block an email change: the address counts as free at start,
// and the verify takes it over, releasing the stale row (soft-deleted under a placeholder) in the same transaction.
func TestChangeEmail_TakesOverAPendingSignup(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	p, _ := mustUser(t, s, "old@example.com", RoleUser)
	pending := validSignup("pending@example.com")
	pending.Password = "pending password 1"
	if _, err := s.Signup("1.1.1.1", pending); err != nil {
		t.Fatal(err)
	}
	signupCode := lastCode(t, s, "pending@example.com")
	var pendingID int64
	s.db.QueryRow(`SELECT id FROM users WHERE email = 'pending@example.com'`).Scan(&pendingID)
	if _, err := s.ChangeEmailStart(p, "9.9.9.9", "pending@example.com", testPassword); err != nil {
		t.Fatalf("start to a pending address: %v", err)
	}
	np, err := s.ChangeEmailVerify(p, "9.9.9.9", lastCode(t, s, "pending@example.com"))
	if err != nil || np.Email != "pending@example.com" {
		t.Fatalf("verify: %+v %v", np, err)
	}
	var email string
	var deletedAt sql.NullInt64
	var openCodes int
	s.db.QueryRow(`SELECT email, deleted_at FROM users WHERE id = ?`, pendingID).Scan(&email, &deletedAt)
	s.db.QueryRow(`SELECT COUNT(*) FROM email_codes WHERE user_id = ? AND used_at IS NULL AND superseded_at IS NULL`, pendingID).Scan(&openCodes)
	if !strings.HasSuffix(email, "@deleted.invalid") || !deletedAt.Valid || openCodes != 0 {
		t.Fatalf("the stale row: %q %v, open codes %d", email, deletedAt, openCodes)
	}
	if _, _, err := s.VerifyEmail(ClientInfo{IP: "2.2.2.2"}, "pending@example.com", signupCode, "pending password 1"); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("the pending sign-up's code: %v", err)
	}
	if _, _, err := s.Login("2.2.2.2", "pending@example.com", testPassword); err != nil {
		t.Fatalf("log in with the new address: %v", err)
	}
}

// I4 (review 2): email_taken answers at the start count per account and per IP (10 an hour), so the step cannot be
// used to list registered emails.
func TestChangeEmail_TakenAnswersAreLimited(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "a@example.com", RoleUser)
	q, _ := mustUser(t, s, "b@example.com", RoleUser)
	for i := 0; i < 10; i++ {
		mustUser(t, s, fmt.Sprintf("t%d@example.com", i), RoleUser)
		if _, err := s.ChangeEmailStart(p, "9.9.9.9", fmt.Sprintf("t%d@example.com", i), testPassword); !errors.Is(err, ErrEmailTaken) {
			t.Fatalf("taken %d: %v", i, err)
		}
	}
	var locked *LockedError
	if _, err := s.ChangeEmailStart(p, "9.9.9.8", "free@example.com", testPassword); !errors.As(err, &locked) {
		t.Fatalf("the account after 10 taken: %v", err)
	}
	if _, err := s.ChangeEmailStart(q, "9.9.9.9", "free@example.com", testPassword); !errors.As(err, &locked) {
		t.Fatalf("the IP after 10 taken: %v", err)
	}
	if _, err := s.ChangeEmailStart(q, "9.9.9.7", "free@example.com", testPassword); err != nil {
		t.Fatalf("another account from another IP: %v", err)
	}
}

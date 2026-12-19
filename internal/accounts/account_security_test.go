package accounts

import (
	"errors"
	"fmt"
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

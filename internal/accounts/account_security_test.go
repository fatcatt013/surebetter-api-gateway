package accounts

import (
	"errors"
	"testing"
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

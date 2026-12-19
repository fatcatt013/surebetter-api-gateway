package accounts

import (
	"errors"
	"testing"
)

// M-3: a deleted account gets no staff reset code and an old code of it is no longer usable.
func TestStaffReset_RefusesDeletedAccounts(t *testing.T) {
	s, _, _ := newTestService(t)
	admin, _ := staffUser(t, s, "admin@example.com", StaffAdmin)
	u, _ := mustUser(t, s, "gone@example.com", RoleUser)
	if _, err := s.db.Exec(`UPDATE users SET email_verified_at = ? WHERE id = ?`, s.nowMs(), u.UserID); err != nil {
		t.Fatal(err)
	}
	code, err := s.CreateReset(admin, u.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE users SET deleted_at = ? WHERE id = ?`, s.nowMs(), u.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateReset(admin, u.UserID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateReset for a deleted account: %v", err)
	}
	if _, _, _, ok, err := s.resetByCode(s.db, code.Code); err != nil || ok {
		t.Fatalf("resetByCode for a deleted account: ok %v err %v", ok, err)
	}
	if _, _, err := s.ResetPassword("3.3.3.3", code.Code, "a brand new password"); !errors.Is(err, ErrResetInvalid) {
		t.Fatalf("ResetPassword with a deleted account's code: %v", err)
	}
}

// M-5: a Telegram link code issued shortly before deletion cannot re-create the link.
func TestSetTelegramLink_RefusesADeletedAccount(t *testing.T) {
	s, _, _ := newTestService(t)
	u, _ := mustUser(t, s, "tg@example.com", RoleUser)
	if _, err := s.db.Exec(`UPDATE users SET deleted_at = ? WHERE id = ?`, s.nowMs(), u.UserID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTelegramLink(u.UserID, 555); !errors.Is(err, ErrNotFound) {
		t.Fatalf("link for a deleted account: %v", err)
	}
	if _, ok, _ := s.TelegramLink(u.UserID); ok {
		t.Fatal("the link was created")
	}
}

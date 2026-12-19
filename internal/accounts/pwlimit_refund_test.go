package accounts

import (
	"errors"
	"testing"
)

// M-1: a right password never leaves a lock its own attempt caused: 9 wrong, then 2 right, both succeed.
func TestConfirmPassword_RightAnswerOnTheTenthAttemptLeavesNoLock(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "pw@example.com", RoleUser)
	for i := 0; i < 9; i++ {
		if err := s.confirmPassword(p.UserID, "5.5.5.5", "wrong"); !errors.Is(err, ErrWrongPassword) {
			t.Fatalf("wrong %d: %v", i, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.confirmPassword(p.UserID, "5.5.5.5", testPassword); err != nil {
			t.Fatalf("right answer %d: %v", i, err)
		}
	}
	// the nine wrong ones still count: one more wrong is the 10th and locks
	if err := s.confirmPassword(p.UserID, "5.5.5.5", "wrong"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("10th wrong: %v", err)
	}
	var locked *LockedError
	if err := s.confirmPassword(p.UserID, "5.5.5.5", testPassword); !errors.As(err, &locked) {
		t.Fatalf("after 10 wrong: %v", err)
	}
}

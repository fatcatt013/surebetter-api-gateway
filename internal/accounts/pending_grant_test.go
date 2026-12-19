package accounts

import (
	"testing"
)

// pendingWithGrant signs up an unverified account and gives it Free time as staff would; it returns the account's id.
func pendingWithGrant(t *testing.T, s *Service, email string) int64 {
	t.Helper()
	if _, err := s.Signup("1.1.1.1", validSignup(email)); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := s.db.QueryRow(`SELECT id FROM users WHERE email = ?`, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	setPlanForTest(t, s, id, "pro", nil)
	return id
}

func currentSubs(t *testing.T, s *Service, id int64) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND ended_at IS NULL`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// M-2: staff Free time on a pending account does not break the invite takeover (UNIQUE subscriptions_current).
func TestRegister_TakesOverAPendingAccountThatHasFreeTime(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	id := pendingWithGrant(t, s, "pend@example.com")
	inv, err := s.CreateInvite(0, RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := s.Register("2.2.2.2", inv.Code, "pend@example.com", testPassword)
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	if p.UserID != id || currentSubs(t, s, id) != 1 {
		t.Fatalf("user %d (want %d), current subscriptions %d", p.UserID, id, currentSubs(t, s, id))
	}
	var ended int
	s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND state = 'cancelled' AND ended_at IS NOT NULL`, id).Scan(&ended)
	if ended != 1 {
		t.Fatalf("the staff grant ended as cancelled: %d", ended)
	}
}

// M-2: the pending row an email change releases keeps no current subscription.
func TestChangeEmail_ReleasedPendingAccountLosesItsFreeTime(t *testing.T) {
	s, _, _ := newTestService(t)
	openSignups(t, s)
	p, _ := mustUser(t, s, "old@example.com", RoleUser)
	id := pendingWithGrant(t, s, "pend@example.com")
	if _, err := s.ChangeEmailStart(p, "9.9.9.9", "pend@example.com", testPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeEmailVerify(p, "9.9.9.9", lastCode(t, s, "pend@example.com")); err != nil {
		t.Fatal(err)
	}
	if n := currentSubs(t, s, id); n != 0 {
		t.Fatalf("the released row still has %d current subscription(s)", n)
	}
	var ev int
	s.db.QueryRow(`SELECT COUNT(*) FROM subscription_events WHERE user_id = ? AND kind = 'ended'`, id).Scan(&ev)
	if ev != 1 {
		t.Fatalf("ended events: %d", ev)
	}
}

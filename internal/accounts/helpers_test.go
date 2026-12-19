package accounts

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

const testPassword = "correct horse battery"

func newTestService(t *testing.T) (*Service, *fakeClock, *recConns) {
	t.Helper()
	db, err := OpenDB(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clk := newClock()
	s := NewService(db, clk.now)
	rec := &recConns{}
	s.SetConnections(rec)
	t.Cleanup(s.waitBackground) // runs before db.Close (cleanups run last-in first-out)
	return s, clk, rec
}

// mustUser registers email with role through a fresh invite and returns its principal and session token.
func mustUser(t *testing.T, s *Service, email, role string) (Principal, string) {
	t.Helper()
	inv, err := s.CreateInvite(0, role)
	if err != nil {
		t.Fatal(err)
	}
	p, token, err := s.Register("10.0.0.1", inv.Code, email, testPassword)
	if err != nil {
		t.Fatalf("register %s: %v", email, err)
	}
	return p, token
}

// recConns records what the service asked the WebSocket layer to do.
type recConns struct {
	mu                     sync.Mutex
	users, sessions, codes []int64
	access                 []int64
	states                 []string // "user:key:client"
}

func (r *recConns) CloseUser(id int64) { r.mu.Lock(); r.users = append(r.users, id); r.mu.Unlock() }
func (r *recConns) CloseSession(id int64) {
	r.mu.Lock()
	r.sessions = append(r.sessions, id)
	r.mu.Unlock()
}
func (r *recConns) AccessChanged(id int64) {
	r.mu.Lock()
	r.access = append(r.access, id)
	r.mu.Unlock()
}
func (r *recConns) CloseCode(id int64) { r.mu.Lock(); r.codes = append(r.codes, id); r.mu.Unlock() }
func (r *recConns) NotifyState(user int64, key string, except string) {
	r.mu.Lock()
	r.states = append(r.states, fmt.Sprintf("%d:%s:%s", user, key, except))
	r.mu.Unlock()
}

// setPlanForTest ends userID's current subscription and, unless slug is "", starts a Free one on that plan until until
// (nil = without end). Phase 1a has no admin API for it (1b adds one).
func setPlanForTest(t *testing.T, s *Service, userID int64, slug string, until *int64) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE subscriptions SET state = 'expired', ended_at = ? WHERE user_id = ? AND ended_at IS NULL`,
		s.nowMs(), userID); err != nil {
		t.Fatal(err)
	}
	if slug == "" {
		return
	}
	id, err := planIDBySlug(s.db, slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.startFreeSubscription(s.db, userID, id, until, SourceAdminGrant, 0, ""); err != nil {
		t.Fatal(err)
	}
}

// setStaffForTest gives userID staff role staff ("" = a customer), users.role in step.
func setStaffForTest(t *testing.T, s *Service, userID int64, staff string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE users SET staff_role = ?, role = ? WHERE id = ?`, nullString(staff), legacyRole(staff), userID); err != nil {
		t.Fatal(err)
	}
}

// staffUser creates a signed-in user with staff role staff ("" = a customer) and returns its id and the headers for
// a.call (its session cookie, and X-Real-IP 185.62.40.17 as nginx would send).
func staffUser(t *testing.T, s *Service, email, staff string) (int64, map[string]string) {
	t.Helper()
	p, token := mustUser(t, s, email, RoleUser)
	setStaffForTest(t, s, p.UserID, staff)
	return p.UserID, map[string]string{"Cookie": CookieName + "=" + token, "X-Real-IP": "185.62.40.17"}
}

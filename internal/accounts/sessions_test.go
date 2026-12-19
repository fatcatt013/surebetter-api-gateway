package accounts

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestLogin_SessionLifecycle(t *testing.T) {
	s, clk, rec := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser)

	p, token, err := s.Login("1.1.1.1", " A@Example.com ", testPassword)
	if err != nil || p.Email != "a@example.com" || p.SessionID == 0 || token == "" {
		t.Fatalf("login: %+v %v", p, err)
	}
	got, ok, err := s.AuthenticateSession(token)
	if err != nil || !ok || got.UserID != p.UserID || got.SessionID != p.SessionID {
		t.Fatalf("authenticate: %+v %v %v", got, ok, err)
	}

	// Sliding expiry: use within 30 days keeps the session alive.
	clk.advance(29 * 24 * time.Hour)
	if _, ok, _ := s.AuthenticateSession(token); !ok {
		t.Fatal("used after 29 days: must still be valid")
	}
	clk.advance(29 * 24 * time.Hour)
	if _, ok, _ := s.AuthenticateSession(token); !ok {
		t.Fatal("used again 29 days later: must still be valid")
	}
	clk.advance(31 * 24 * time.Hour)
	if _, ok, _ := s.AuthenticateSession(token); ok {
		t.Fatal("unused for 31 days: must be expired")
	}

	_, token2, _ := s.Login("1.1.1.1", "a@example.com", testPassword)
	p2, _, _ := s.AuthenticateSession(token2)
	if err := s.Logout(p2.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.AuthenticateSession(token2); ok {
		t.Fatal("logged-out session must not authenticate")
	}
	if len(rec.sessions) != 1 || rec.sessions[0] != p2.SessionID {
		t.Fatalf("logout must close the session's sockets, got %v", rec.sessions)
	}
	if _, ok, _ := s.AuthenticateSession(""); ok {
		t.Fatal("empty token must not authenticate")
	}
}

func TestLogin_WrongPasswordAndUnknownEmail(t *testing.T) {
	s, _, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser)
	if _, _, err := s.Login("1.1.1.1", "a@example.com", "wrong password"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, _, err := s.Login("1.1.1.1", "nobody@example.com", testPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("unknown email: %v", err)
	}
}

// Five failures from five addresses lock nothing; 20 within an hour lock the account for 15 minutes, but only from
// networks where it has no live session: its owner, signed in at home, still gets in.
func TestLogin_LocksPerAccountExceptKnownNetworks(t *testing.T) {
	s, clk, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser) // registered from 10.0.0.1: a live session on 10.0.0.xx
	for i := 0; i < 5; i++ {
		s.Login(fmt.Sprintf("2.2.%d.1", i), "a@example.com", "wrong password")
	}
	if _, _, err := s.Login("3.3.3.3", "a@example.com", testPassword); err != nil {
		t.Fatalf("five failures from five addresses locked the account: %v", err)
	}
	for i := 0; i < 20; i++ {
		s.Login(fmt.Sprintf("2.3.%d.1", i), "a@example.com", "wrong password")
	}
	var locked *LockedError
	if _, _, err := s.Login("3.3.4.3", "a@example.com", testPassword); !errors.As(err, &locked) || locked.RetryAfter != 15*time.Minute {
		t.Fatalf("20 failures: want the account locked for 15 min from a new network, got %v", err)
	}
	if _, _, err := s.Login("10.0.0.77", "a@example.com", testPassword); err != nil {
		t.Fatalf("its own network is locked out: %v", err)
	}
	clk.advance(15 * time.Minute)
	if _, _, err := s.Login("3.3.4.3", "a@example.com", testPassword); err != nil {
		t.Fatalf("after the lock: %v", err)
	}
}

func TestLogin_LocksPerIP(t *testing.T) {
	s, _, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser)
	for i := 0; i < 5; i++ {
		s.Login("4.4.4.4", fmt.Sprintf("x%d@example.com", i), "wrong password")
	}
	var locked *LockedError
	if _, _, err := s.Login("4.4.4.4", "a@example.com", testPassword); !errors.As(err, &locked) {
		t.Fatalf("IP must be locked, got %v", err)
	}
}

func TestPurgeExpiredSessions(t *testing.T) {
	s, clk, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser) // register creates a session
	if n, err := s.PurgeExpiredSessions(); err != nil || n != 0 {
		t.Fatalf("fresh purge: %d %v", n, err)
	}
	clk.advance(31 * 24 * time.Hour)
	_, tok, err := s.Login("1.1.1.1", "a@example.com", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.PurgeExpiredSessions()
	if err != nil || n != 1 {
		t.Fatalf("purge: %d %v, want 1", n, err)
	}
	if _, ok, _ := s.AuthenticateSession(tok); !ok {
		t.Fatal("live session must survive the purge")
	}
}

// A known network has its own budget: 20 failures an hour from it lock that network for the account, 15 minutes.
func TestLogin_KnownNetworkHasItsOwnBudget(t *testing.T) {
	s, clk, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser) // a live session on 10.0.0.xx
	for i := 0; i < 20; i++ {
		s.Login(fmt.Sprintf("10.0.0.%d", 100+i), "a@example.com", "wrong password") // 20 addresses: the per-IP limit never trips
	}
	var locked *LockedError
	if _, _, err := s.Login("10.0.0.77", "a@example.com", testPassword); !errors.As(err, &locked) || locked.RetryAfter != 15*time.Minute {
		t.Fatalf("20 failures from the known network: want that network locked for 15 min, got %v", err)
	}
	// Only that network: the account is not locked for others, and the owner's other known network is not either.
	if _, _, err := s.Login("3.3.3.3", "a@example.com", testPassword); err != nil {
		t.Fatalf("a locked known network locked the account everywhere: %v", err)
	}
	clk.advance(15 * time.Minute)
	if _, _, err := s.Login("10.0.0.77", "a@example.com", testPassword); err != nil {
		t.Fatalf("after the lock: %v", err)
	}
}

// Strangers' failures never spend the known network's budget, and the per-IP lock applies from a known network too.
func TestLogin_PerIPLockAppliesFromKnownNetwork(t *testing.T) {
	s, _, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser)
	for i := 0; i < 5; i++ {
		s.Login("10.0.0.50", "a@example.com", "wrong password")
	}
	var locked *LockedError
	if _, _, err := s.Login("10.0.0.50", "a@example.com", testPassword); !errors.As(err, &locked) {
		t.Fatalf("per-IP lock from a known network: %v", err)
	}
	if _, _, err := s.Login("10.0.0.51", "a@example.com", testPassword); err != nil {
		t.Fatalf("a neighbour address is locked: %v", err)
	}
}

// A success from a known network must not lift an account lock raised by strangers.
func TestLogin_KnownSuccessKeepsAccountLock(t *testing.T) {
	s, _, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser)
	for i := 0; i < 20; i++ {
		s.Login(fmt.Sprintf("2.3.%d.1", i), "a@example.com", "wrong password")
	}
	if _, _, err := s.Login("10.0.0.77", "a@example.com", testPassword); err != nil {
		t.Fatalf("known network: %v", err)
	}
	var locked *LockedError
	if _, _, err := s.Login("3.3.4.3", "a@example.com", testPassword); !errors.As(err, &locked) {
		t.Fatalf("the known success lifted the account lock: %v", err)
	}
}

// An expired session does not make its network known.
func TestLogin_ExpiredSessionNetworkNotKnown(t *testing.T) {
	s, clk, _ := newTestService(t)
	p, _ := mustUser(t, s, "a@example.com", RoleUser)
	clk.advance(31 * 24 * time.Hour)
	if known, err := s.knownNetwork(p.UserID, "10.0.0.9"); err != nil || known {
		t.Fatalf("expired session's network known: %v %v", known, err)
	}
}

// IPv6 sessions store the /48, so any address in it is known.
func TestKnownNetwork_IPv6Prefix48(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "a@example.com", RoleUser)
	if _, _, err := s.Login("2001:db8:1:5::1", "a@example.com", testPassword); err != nil {
		t.Fatal(err)
	}
	if known, _ := s.knownNetwork(p.UserID, "2001:db8:1:9::77"); !known {
		t.Fatal("same /48 must be known")
	}
	if known, _ := s.knownNetwork(p.UserID, "2001:db8:2::1"); known {
		t.Fatal("another /48 must not be known")
	}
}

// The per-IP limiter keys IPv6 on the /64: rotating inside it does not escape the lock.
func TestLogin_IPv6PerIPLimitByPrefix64(t *testing.T) {
	s, _, _ := newTestService(t)
	mustUser(t, s, "a@example.com", RoleUser)
	for i := 0; i < 5; i++ {
		s.Login(fmt.Sprintf("2001:db8:7:7::%x", i+1), fmt.Sprintf("x%d@example.com", i), "wrong password")
	}
	var locked *LockedError
	if _, _, err := s.Login("2001:db8:7:7::ffff", "a@example.com", testPassword); !errors.As(err, &locked) {
		t.Fatalf("rotating inside a /64 escaped the IP lock: %v", err)
	}
	if _, _, err := s.Login("2001:db8:7:8::1", "a@example.com", testPassword); err != nil {
		t.Fatalf("another /64 locked: %v", err)
	}
}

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

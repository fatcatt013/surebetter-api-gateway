package accounts

import (
	"errors"
	"testing"
	"time"
)

// seedSecrets gives userID a session, an extension code, a bot code, a bot login, a proxy, a Telegram link and a ws
// ticket, and returns the session token.
func seedSecrets(t *testing.T, s *Service, userID int64, email string) (tok string) {
	t.Helper()
	var err error
	tok, _, err = s.createSession(s.db, userID, ClientInfo{IP: "1.2.3.4"})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{KindExtension, KindBot} {
		if _, err := s.CreateCode(userID, "c", k); err != nil {
			t.Fatal(err)
		}
	}
	now := s.nowMs()
	for _, q := range []string{
		`INSERT INTO bot_logins (user_id, code_id, window_id, bookmaker, secret, key_id, user_tag, updated_at) VALUES (?, 1, 'w', 'tipsport', x'00', 'k', 'u', ?)`,
		`INSERT INTO bot_proxies (user_id, name, type, host, port, updated_at) VALUES (?, 'p', 'http', 'h', 80, ?)`,
		`INSERT INTO telegram_links (user_id, chat_id, linked_at) VALUES (?, 5, ?)`,
	} {
		if _, err := s.db.Exec(q, userID, now); err != nil {
			t.Fatal(err)
		}
	}
	s.tickets.issue(Principal{UserID: userID, Email: email})
	return tok
}

func countRows(t *testing.T, s *Service, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// assertPurged checks that nothing of userID's access is left and that its sockets were closed.
func assertPurged(t *testing.T, s *Service, rec *recConns, userID int64, tok string, newSessions ...int) {
	t.Helper()
	if _, ok, _ := s.AuthenticateSession(tok); ok {
		t.Error("session survives")
	}
	for name, q := range map[string]string{
		"codes":    `SELECT COUNT(*) FROM extension_codes WHERE user_id = ? AND revoked_at IS NULL`,
		"logins":   `SELECT COUNT(*) FROM bot_logins WHERE user_id = ?`,
		"proxies":  `SELECT COUNT(*) FROM bot_proxies WHERE user_id = ?`,
		"telegram": `SELECT COUNT(*) FROM telegram_links WHERE user_id = ?`,
	} {
		if n := countRows(t, s, q, userID); n != 0 {
			t.Errorf("%s left: %d", name, n)
		}
	}
	s.tickets.mu.Lock()
	for _, tk := range s.tickets.m {
		if tk.p.UserID == userID {
			t.Error("ws ticket survives")
		}
	}
	s.tickets.mu.Unlock()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	closed := false
	for _, u := range rec.users {
		closed = closed || u == userID
	}
	if !closed {
		t.Error("sockets not closed")
	}
	if len(rec.codes) != 2 {
		t.Errorf("code sockets closed: %v", rec.codes)
	}
}

// A classic abandoned (email on, unverified) row is taken over by an invite registration: its access is cleaned up.
func TestC1_RegisterTakeoverOfClassicRowCleansUp(t *testing.T) {
	s, _, rec := newTestService(t)
	openSignups(t, s)
	if _, err := s.Signup("1.1.1.1", validSignup("v@example.com")); err != nil {
		t.Fatal(err)
	}
	uid := mustUserID(t, s, "v@example.com")
	tok := seedSecrets(t, s, uid, "v@example.com")
	inv, _ := s.CreateInvite(0, RoleUser)
	if _, _, err := s.Register("2.2.2.2", inv.Code, "v@example.com", "another-Strong-pass-123"); err != nil {
		t.Fatalf("register: %v", err)
	}
	assertPurged(t, s, rec, uid, tok, 1)
}

func TestC1_ResignupTakeoverCleansUp(t *testing.T) {
	s, clk, rec := newTestService(t)
	openSignups(t, s)
	if _, err := s.Signup("1.1.1.1", validSignup("v@example.com")); err != nil {
		t.Fatal(err)
	}
	uid := mustUserID(t, s, "v@example.com")
	tok := seedSecrets(t, s, uid, "v@example.com")
	clk.advance(2 * time.Minute)
	if _, err := s.Signup("2.2.2.2", validSignup("v@example.com")); err != nil {
		t.Fatalf("resignup: %v", err)
	}
	assertPurged(t, s, rec, uid, tok)
}

func TestC1_ReleasePendingEmailCleansUp(t *testing.T) {
	s, _, rec := newTestService(t)
	openSignups(t, s)
	if _, err := s.Signup("1.1.1.1", validSignup("v@example.com")); err != nil {
		t.Fatal(err)
	}
	uid := mustUserID(t, s, "v@example.com")
	tok := seedSecrets(t, s, uid, "v@example.com")
	p, _ := mustUser(t, s, "me@example.com", RoleUser)
	if _, err := s.ChangeEmailStart(p, "3.3.3.3", "v@example.com", testPassword); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := s.ChangeEmailVerify(p, "3.3.3.3", lastCode(t, s, "v@example.com")); err != nil {
		t.Fatalf("verify: %v", err)
	}
	assertPurged(t, s, rec, uid, tok)
}

// Email off: an unverified (live) account holds its address against an invite registration.
func TestC1_OffInviteRegistrationCannotTakeOverLiveAccount(t *testing.T) {
	s, _ := offService(t)
	owner, _ := mustUser(t, s, "owner@example.com", RoleAdmin)
	inv, err := s.CreateInviteAs(Actor{ID: owner.UserID, Email: owner.Email, Role: StaffOwner}, InviteInput{Role: RoleAdmin, Email: "newstaff@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	// the address is reserved by the staff invite: self sign-up refuses it
	if _, _, err := s.SignupFrom(ClientInfo{IP: "9.9.9.9"}, validSignup("newstaff@example.com")); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("reserved signup: %v", err)
	}
	// squatter got in before the invite existed
	_, victimTok, _ := s.SignupFrom(ClientInfo{IP: "1.1.1.1"}, validSignup("victim@example.com"))
	open, _ := s.CreateInvite(0, RoleUser)
	if _, _, err := s.RegisterFrom(ClientInfo{IP: "2.2.2.2"}, RegisterInput{Code: open.Code, Email: "victim@example.com", Password: "attacker-Strong-pass-1"}); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("open invite takeover: %v", err)
	}
	if _, ok, _ := s.AuthenticateSession(victimTok); !ok {
		t.Error("victim session ended")
	}
	_ = inv
}

func TestC1_ReservedAddressRefusedForSignupAndChangeEmail(t *testing.T) {
	for _, off := range []bool{false, true} {
		var s *Service
		if off {
			s, _ = offService(t)
		} else {
			s, _, _ = newTestService(t)
			openSignups(t, s)
		}
		owner, _ := mustUser(t, s, "owner@example.com", RoleAdmin)
		a := Actor{ID: owner.UserID, Email: owner.Email, Role: StaffOwner}
		if _, err := s.CreateInviteAs(a, InviteInput{Role: RoleAdmin, Email: "held@example.com"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Signup("9.9.9.9", validSignup("held@example.com")); !errors.Is(err, ErrEmailTaken) {
			t.Fatalf("off=%v signup: %v", off, err)
		}
		p, _ := mustUser(t, s, "me@example.com", RoleUser)
		if off {
			if _, err := s.ChangeEmailNow(p, "8.8.8.8", "held@example.com", testPassword); !errors.Is(err, ErrEmailTaken) {
				t.Fatalf("change now: %v", err)
			}
		} else if _, err := s.ChangeEmailStart(p, "8.8.8.8", "held@example.com", testPassword); !errors.Is(err, ErrEmailTaken) {
			t.Fatalf("change start: %v", err)
		}
		// a revoked invite releases the address
		s.db.Exec(`UPDATE invites SET revoked_at = ? WHERE email = 'held@example.com'`, s.nowMs())
		if _, err := s.Signup("9.9.9.8", validSignup("held@example.com")); err != nil {
			t.Fatalf("off=%v after revoke: %v", off, err)
		}
	}
}

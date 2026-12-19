package accounts

import (
	"errors"
	"slices"
	"testing"
)

// createCode makes an extension or bot code over HTTP for the session token tok and returns the code.
func createCode(t *testing.T, a *api, tok, kind string) string {
	t.Helper()
	code, b := a.call(newClient(), "POST", "/api/me/extension-codes", map[string]string{"name": kind, "kind": kind},
		map[string]string{"Cookie": CookieName + "=" + tok})
	if code != 201 {
		t.Fatalf("%s code: %d %s", kind, code, b)
	}
	return obj(t, b)["code"].(string)
}

// M7 (review 2): changing the password voids staff codes, closes the other sessions' sockets, and leaves extension and
// bot codes working.
func TestChangePassword_StaffCodesSessionsAndCodes(t *testing.T) {
	s, _, rec := newTestService(t)
	a := newAPI(t, s)
	admin, _ := mustUser(t, s, "admin@example.com", RoleAdmin)
	p, tok := mustUser(t, s, "c@example.com", RoleUser)
	ext, bot := createCode(t, a, tok, KindExtension), createCode(t, a, tok, KindBot)
	other, _, err := s.Login("2.2.2.2", "c@example.com", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	staff, err := s.CreateReset(admin.UserID, p.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ChangePassword(p, "1.1.1.1", testPassword, "a new password 42"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.CheckReset("3.3.3.3", staff.Code); ok {
		t.Fatal("the staff code survived the password change")
	}
	if !slices.Contains(rec.sessions, other.SessionID) || slices.Contains(rec.sessions, p.SessionID) {
		t.Fatalf("closed sessions %v (other %d, this %d)", rec.sessions, other.SessionID, p.SessionID)
	}
	for _, c := range []string{ext, bot} {
		if _, ok, err := s.AuthenticateCode(c); !ok || err != nil {
			t.Fatalf("a code stopped working: %v %v", ok, err)
		}
	}
}

// M7 (review 2): change email over HTTP, a wrong code first.
func TestHTTP_ChangeEmailWrongCodeThenRight(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	_, tok := mustUser(t, s, "old@example.com", RoleUser)
	ck := map[string]string{"Cookie": CookieName + "=" + tok}
	if code, b := a.call(newClient(), "POST", "/api/me/email", map[string]string{"email": "new@example.com", "password": testPassword}, ck); code != 200 {
		t.Fatalf("start: %d %s", code, b)
	}
	right := lastCode(t, s, "new@example.com")
	if code, b := a.call(newClient(), "POST", "/api/me/email/verify", map[string]string{"code": wrongCode(right)}, ck); code != 400 ||
		obj(t, b)["error"] != "code_wrong" || obj(t, b)["attempts_left"] != float64(4) {
		t.Fatalf("wrong code: %d %s", code, b)
	}
	code, b := a.call(newClient(), "POST", "/api/me/email/verify", map[string]string{"code": right}, ck)
	if m := obj(t, b); code != 200 || m["email"] != "new@example.com" || m["email_verified"] != true {
		t.Fatalf("right code: %d %s", code, b)
	}
}

// M7 (review 2): deletion removes bot logins and proxies, voids reset links, works for an Owner while another Owner
// exists, and the old email no longer logs in.
func TestDeleteAccount_BotSecretsLinksOwnersAndLogin(t *testing.T) {
	s, _, _ := newTestService(t)
	staffUser(t, s, "owner1@example.com", StaffOwner)
	id, _ := staffUser(t, s, "owner2@example.com", StaffOwner)
	for _, q := range []string{
		`INSERT INTO bot_logins (user_id, code_id, window_id, bookmaker, secret, key_id, user_tag, updated_at) VALUES (?, 1, 'w1', 'tipsport', x'00', 'k', 't', 1)`,
		`INSERT INTO bot_proxies (id, user_id, name, type, host, port, updated_at) VALUES (77, ?, 'p', 'http', 'h', 8080, 1)`,
		`INSERT INTO bot_window_proxies (user_id, code_id, window_id, proxy_id) VALUES (?, 1, 'w1', 77)`,
	} {
		if _, err := s.db.Exec(q, id); err != nil {
			t.Fatal(err)
		}
	}
	s.Forgot("4.4.4.4", "owner2@example.com")
	s.waitBackground()
	if err := s.DeleteAccount(Principal{UserID: id}, "1.1.1.1", testPassword); err != nil {
		t.Fatalf("an Owner while another Owner exists: %v", err)
	}
	var logins, proxies, assigned, openLinks int
	s.db.QueryRow(`SELECT COUNT(*) FROM bot_logins WHERE user_id = ?`, id).Scan(&logins)
	s.db.QueryRow(`SELECT COUNT(*) FROM bot_proxies WHERE user_id = ?`, id).Scan(&proxies)
	s.db.QueryRow(`SELECT COUNT(*) FROM bot_window_proxies WHERE user_id = ?`, id).Scan(&assigned)
	s.db.QueryRow(`SELECT COUNT(*) FROM reset_links WHERE user_id = ? AND expires_at > ?`, id, s.nowMs()).Scan(&openLinks)
	if logins+proxies+assigned+openLinks != 0 {
		t.Fatalf("left: logins %d proxies %d assignments %d open links %d", logins, proxies, assigned, openLinks)
	}
	if _, _, err := s.Login("5.5.5.5", "owner2@example.com", testPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("the old email logs in: %v", err)
	}
}

// M7 (review 2): a trial or paid plan on a deleted account with the same email makes the new account not trial eligible.
func TestMe_TrialNotOfferedAfterADeletedAccountWithTheEmail(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "x@example.com", RoleUser)
	setPlanForTest(t, s, p.UserID, "", nil) // ended
	s.db.Exec(`UPDATE subscriptions SET price = 990 WHERE user_id = ?`, p.UserID)
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	q, _ := mustUser(t, s, "x@example.com", RoleUser)
	if m, err := s.Me(q); err != nil || m.TrialEligible {
		t.Fatalf("trial offered again: %+v %v", m, err)
	}
	r, _ := mustUser(t, s, "y@example.com", RoleUser)
	if m, _ := s.Me(r); !m.TrialEligible {
		t.Fatal("a new email is not trial eligible")
	}
}

// M7 (review 2): login, register, verify and reset answer with the MeView body.
func TestHTTP_AuthAnswersCarryTheMeView(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	isMe := func(what string, code int, b []byte) {
		t.Helper()
		m := obj(t, b)
		_, plan := m["plan"]
		_, trial := m["trial_eligible"]
		_, verified := m["email_verified"]
		if code != 200 || !plan || !trial || !verified {
			t.Fatalf("%s: %d %s", what, code, b)
		}
	}
	inv, _ := s.CreateInvite(0, RoleUser)
	code, b := a.call(newClient(), "POST", "/api/auth/register", map[string]string{"code": inv.Code, "email": "r@example.com", "password": testPassword}, nil)
	isMe("register", code, b)
	code, b = a.call(newClient(), "POST", "/api/auth/login", map[string]string{"email": "r@example.com", "password": testPassword}, nil)
	isMe("login", code, b)
	openSignups(t, s)
	a.call(newClient(), "POST", "/api/auth/signup", map[string]any{"email": "v@example.com", "password": testPassword, "adult": true, "accept_terms": true}, nil)
	code, b = a.call(newClient(), "POST", "/api/auth/verify", map[string]string{"email": "v@example.com", "code": lastCode(t, s, "v@example.com"), "password": testPassword}, nil)
	isMe("verify", code, b)
	s.Forgot("6.6.6.6", "r@example.com")
	s.waitBackground()
	code, b = a.call(newClient(), "POST", "/api/auth/reset", map[string]string{"code": lastLink(t, s, "r@example.com"), "password": "a new password 42"}, nil)
	isMe("reset by link", code, b)
	admin, _ := mustUser(t, s, "admin@example.com", RoleAdmin)
	rs, _ := s.CreateReset(admin.UserID, mustUserID(t, s, "r@example.com"))
	code, b = a.call(newClient(), "POST", "/api/auth/reset", map[string]string{"code": rs.Code, "password": "another password 43"}, nil)
	isMe("reset by staff code", code, b)
}

func mustUserID(t *testing.T, s *Service, email string) int64 {
	t.Helper()
	var id int64
	if err := s.db.QueryRow(`SELECT id FROM users WHERE email = ? AND deleted_at IS NULL`, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

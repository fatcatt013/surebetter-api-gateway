package accounts

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestHTTP_ChangePassword(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	p, _ := mustUser(t, s, "c@example.com", RoleUser)
	me, other := newClient(), newClient()
	for _, c := range []*http.Client{me, other} {
		if code, _ := a.call(c, "POST", "/api/auth/login", map[string]string{"email": "c@example.com", "password": testPassword}, nil); code != 200 {
			t.Fatalf("login: %d", code)
		}
	}
	s.Forgot("9.9.9.9", "c@example.com") // an open reset link
	if code, b := a.call(me, "PUT", "/api/me/password", map[string]string{"current": "not my password", "password": "a new password 42"}, nil); code != 400 ||
		obj(t, b)["error"] != "wrong_password" {
		t.Fatalf("wrong current: %d %s", code, b)
	}
	if code, b := a.call(me, "PUT", "/api/me/password", map[string]string{"current": testPassword, "password": "short"}, nil); code != 400 ||
		obj(t, b)["error"] != "weak_password" {
		t.Fatalf("weak: %d %s", code, b)
	}
	if code, b := a.call(me, "PUT", "/api/me/password", map[string]string{"current": testPassword, "password": "a new password 42"}, nil); code != 204 {
		t.Fatalf("change: %d %s", code, b)
	}
	if code, _ := a.call(other, "GET", "/api/auth/me", nil, nil); code != 401 {
		t.Fatalf("the other session survived: %d", code)
	}
	if code, _ := a.call(me, "GET", "/api/auth/me", nil, nil); code != 200 {
		t.Fatalf("this session ended: %d", code)
	}
	if _, _, err := s.Login("9.9.9.9", "c@example.com", "a new password 42"); err != nil {
		t.Fatalf("log in with the new password: %v", err)
	}
	var open int
	s.db.QueryRow(`SELECT COUNT(*) FROM reset_links WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, p.UserID, s.nowMs()).Scan(&open)
	if open != 0 {
		t.Fatalf("open reset links: %d", open)
	}
}

func TestChangeEmail(t *testing.T) {
	s, clk, _ := newTestService(t)
	p, _ := mustUser(t, s, "old@example.com", RoleUser)
	mustUser(t, s, "taken@example.com", RoleUser)
	const ip = "9.9.9.9"
	if _, err := s.ChangeEmailStart(p, ip, "new@example.com", "not my password"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := s.ChangeEmailStart(p, ip, "Taken@example.com", testPassword); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("taken: %v", err)
	}
	var fe *FieldError
	if _, err := s.ChangeEmailStart(p, ip, "OLD@example.com", testPassword); !errors.As(err, &fe) || fe.Field != "email" {
		t.Fatalf("the same email: %v", err)
	}
	sent, err := s.ChangeEmailStart(p, ip, "New@example.com", testPassword)
	if err != nil || sent.ResendAfter != codeCooldown || sent.ExpiresIn != codeTTL {
		t.Fatalf("start: %+v %v", sent, err)
	}
	np, err := s.ChangeEmailVerify(p, ip, lastCode(t, s, "new@example.com"))
	if err != nil || np.Email != "new@example.com" {
		t.Fatalf("verify: %+v %v", np, err)
	}
	if _, _, err := s.Login(ip, "new@example.com", testPassword); err != nil {
		t.Fatalf("log in with the new email: %v", err)
	}
	if _, _, err := s.Login(ip, "old@example.com", testPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("the old email still logs in: %v", err)
	}
	clk.advance(time.Minute)
	if _, err := s.ChangeEmailStart(np, ip, "late@example.com", testPassword); err != nil {
		t.Fatal(err)
	}
	code := lastCode(t, s, "late@example.com")
	mustUser(t, s, "late@example.com", RoleUser) // someone takes it meanwhile
	if _, err := s.ChangeEmailVerify(np, ip, code); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("taken before the code: %v", err)
	}
}

package accounts

import (
	"net/http"
	"testing"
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

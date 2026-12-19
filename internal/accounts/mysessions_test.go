package accounts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

func TestHTTP_MySessions(t *testing.T) {
	s, _, rec := newTestService(t)
	a := newAPI(t, s)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	other, _ := mustUser(t, s, "o@example.com", RoleUser)
	clients := make([]*http.Client, 3)
	for i := range clients {
		clients[i] = newClient()
		if code, _ := a.call(clients[i], "POST", "/api/auth/login", map[string]string{"email": "u@example.com", "password": testPassword},
			map[string]string{"X-Real-IP": fmt.Sprintf("89.24.%d.7", i), "User-Agent": chromeUA}); code != 200 {
			t.Fatalf("login %d: %d", i, code)
		}
	}
	me := clients[0]
	code, b := a.call(me, "GET", "/api/me/sessions", nil, nil)
	var list []MySession
	if json.Unmarshal(b, &list); code != 200 || len(list) != 4 { // the registration's session and the three logins
		t.Fatalf("list: %d %s", code, b)
	}
	var current MySession
	for _, m := range list {
		if m.Current {
			current = m
		}
	}
	if current.IP != "89.24.0.xx" || current.Device != "Chrome 143 · Windows" {
		t.Fatalf("current: %+v", current)
	}
	if code, b := a.call(me, "DELETE", fmt.Sprintf("/api/me/sessions/%d", current.ID), nil, nil); code != 400 || obj(t, b)["error"] != "current_session" {
		t.Fatalf("delete current: %d %s", code, b)
	}
	var otherSession int64
	s.db.QueryRow(`SELECT id FROM sessions WHERE user_id = ?`, other.UserID).Scan(&otherSession)
	if code, _ := a.call(me, "DELETE", fmt.Sprintf("/api/me/sessions/%d", otherSession), nil, nil); code != 404 {
		t.Fatalf("someone else's session: %d", code)
	}
	var target int64
	for _, m := range list {
		if !m.Current {
			target = m.ID
			break
		}
	}
	if code, _ := a.call(me, "DELETE", fmt.Sprintf("/api/me/sessions/%d", target), nil, nil); code != 204 || !slices.Contains(rec.sessions, target) {
		t.Fatalf("delete one: %d %v", code, rec.sessions)
	}
	if code, b := a.call(me, "POST", "/api/me/sessions/signout-others", map[string]any{}, nil); code != 200 || obj(t, b)["sessions"] != float64(2) {
		t.Fatalf("sign out others: %d %s", code, b)
	}
	var remaining []int64
	for _, m := range list {
		if !m.Current && m.ID != target {
			remaining = append(remaining, m.ID)
		}
	}
	if len(remaining) != 2 {
		t.Fatalf("remaining others: %v", remaining)
	}
	for _, id := range remaining {
		if !slices.Contains(rec.sessions, id) {
			t.Fatalf("sign-out-others did not close session %d's sockets: %v", id, rec.sessions)
		}
	}
	if slices.Contains(rec.sessions, current.ID) || slices.Contains(rec.sessions, otherSession) {
		t.Fatalf("closed a session it must keep: %v", rec.sessions)
	}
	var survives int
	if s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, otherSession).Scan(&survives); survives != 1 {
		t.Fatal("another user's session was removed by sign-out-others")
	}
	if code, _ := a.call(clients[1], "GET", "/api/auth/me", nil, nil); code != 401 {
		t.Fatalf("a signed-out client: %d", code)
	}
	if code, _ := a.call(me, "GET", "/api/auth/me", nil, nil); code != 200 {
		t.Fatalf("this browser: %d", code)
	}
	if code, b := a.call(me, "GET", "/api/me/sessions", nil, nil); code != 200 || len(obj2(t, b)) != 1 {
		t.Fatalf("after: %d %s", code, b)
	}
	_ = p
}

// obj2 decodes a JSON array.
func obj2(t *testing.T, b []byte) []any {
	t.Helper()
	var v []any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("not a JSON array: %s", b)
	}
	return v
}

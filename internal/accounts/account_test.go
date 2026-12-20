package accounts

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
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
	s.waitBackground()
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

func TestDeleteAccount(t *testing.T) {
	s, _, rec := newTestService(t)
	a := newAPI(t, s)
	p, tok := mustUser(t, s, "d@example.com", RoleUser)
	ck := map[string]string{"Cookie": CookieName + "=" + tok}
	code, b := a.call(newClient(), "POST", "/api/me/extension-codes", map[string]string{"name": "Laptop", "kind": KindExtension}, ck)
	if code != 201 {
		t.Fatalf("code: %d %s", code, b)
	}
	ext := obj(t, b)
	extCode, extID := ext["code"].(string), int64(ext["id"].(float64))
	if _, err := s.db.Exec(`INSERT INTO bot_orders (id, user_id, arb_key, state, dry_run, stake, legs_json, created_at)
		VALUES ('o1', ?, 'k', 'running', 0, 100, '[]', 1)`, p.UserID); err != nil {
		t.Fatal(err)
	}
	del := func(password string) (int, []byte) {
		return a.call(newClient(), "POST", "/api/me/account/delete", map[string]string{"password": password}, ck)
	}
	if code, b := del(testPassword); code != 409 || obj(t, b)["error"] != "bot_orders_open" {
		t.Fatalf("a running order: %d %s", code, b)
	}
	s.db.Exec(`UPDATE bot_orders SET state = 'placed' WHERE id = 'o1'`)
	if code, b := del("not my password"); code != 400 || obj(t, b)["error"] != "wrong_password" {
		t.Fatalf("wrong password: %d %s", code, b)
	}
	if code, b := del(testPassword); code != 204 {
		t.Fatalf("delete: %d %s", code, b)
	}
	var email, deletedEmail, hash string
	var deletedAt *int64
	s.db.QueryRow(`SELECT email, deleted_email, deleted_at, password_hash FROM users WHERE id = ?`, p.UserID).Scan(&email, &deletedEmail, &deletedAt, &hash)
	if !strings.HasPrefix(email, fmt.Sprintf("deleted-%d-", p.UserID)) || !strings.HasSuffix(email, "@deleted.invalid") ||
		deletedEmail != "d@example.com" || deletedAt == nil || hash != "!" {
		t.Fatalf("row: %q %q %v %q", email, deletedEmail, deletedAt, hash)
	}
	var state string
	var ended *int64
	s.db.QueryRow(`SELECT state, ended_at FROM subscriptions WHERE user_id = ? ORDER BY id DESC LIMIT 1`, p.UserID).Scan(&state, &ended)
	if state != StateCancelled || ended == nil {
		t.Fatalf("subscription: %s %v", state, ended)
	}
	var sessions int
	s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id = ?`, p.UserID).Scan(&sessions)
	if sessions != 0 || !slices.Contains(rec.users, p.UserID) || !slices.Contains(rec.codes, extID) {
		t.Fatalf("sessions %d closed users %v codes %v", sessions, rec.users, rec.codes)
	}
	if _, ok, _ := s.AuthenticateCode(extCode); ok {
		t.Fatal("the extension code still works")
	}
	if s.StillValid(Principal{UserID: p.UserID}) {
		t.Fatal("a deleted user is still valid")
	}
	if _, err := s.Customer(p.UserID); err != ErrNotFound {
		t.Fatalf("admin page of a deleted account: %v", err)
	}
	mustUser(t, s, "d@example.com", RoleUser) // the address is free again
}

func TestDeleteAccount_LastOwnerIsRefusedAndAPaidPlanIsNot(t *testing.T) {
	s, _, _ := newTestService(t)
	ownerID, _ := staffUser(t, s, "owner@example.com", StaffOwner)
	if err := s.DeleteAccount(Principal{UserID: ownerID}, "1.1.1.1", testPassword); err != ErrLastOwner {
		t.Fatalf("the last owner: %v", err)
	}
	p, _ := mustUser(t, s, "paid@example.com", RoleUser)
	// a period end ahead: a paid row without one is expired by its effective state (review 2, M6)
	s.db.Exec(`UPDATE subscriptions SET state = 'active', price = 990, period = 'monthly', current_period_end = ? WHERE user_id = ? AND ended_at IS NULL`,
		s.nowMs()+86_400_000, p.UserID)
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatalf("a paid subscription no longer blocks the deletion (Decision 25): %v", err)
	}
}

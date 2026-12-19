package accounts

import (
	"net/http"
	"testing"
	"time"
)

// C1: an attacker re-signing up a pending email cannot take the account over once its owner verifies.
func TestHTTP_PendingPasswordCannotBeReplacedAndTakenOver(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := newAPI(t, s)
	openSignups(t, s)
	const email, victimPW, attackerPW = "victim@example.com", "victim password 1", "attacker password 1"
	victim, attacker := newClient(), newClient()
	signup := func(c *http.Client, pw string) (int, []byte) {
		return a.call(c, "POST", "/api/auth/signup", map[string]any{"email": email, "password": pw, "adult": true, "accept_terms": true}, nil)
	}
	if code, b := signup(victim, victimPW); code != 201 {
		t.Fatalf("victim signs up: %d %s", code, b)
	}
	victimCode := lastCode(t, s, email)

	clk.advance(20 * time.Second) // within the resend cooldown: nothing changes
	if code, b := signup(attacker, attackerPW); code != 429 || obj(t, b)["error"] != "too_soon" || obj(t, b)["resend_after"] != float64(40) {
		t.Fatalf("attacker re-signs up within the minute: %d %s", code, b)
	}
	if code, b := a.call(victim, "POST", "/api/auth/verify", map[string]string{"email": email, "code": victimCode, "password": victimPW}, nil); code != 200 {
		t.Fatalf("victim verifies with their code and password: %d %s", code, b)
	}
	if code, b := a.call(attacker, "POST", "/api/auth/login", map[string]string{"email": email, "password": attackerPW}, nil); code != 401 {
		t.Fatalf("attacker logs in: %d %s", code, b)
	}
	if code, b := a.call(victim, "POST", "/api/auth/login", map[string]string{"email": email, "password": victimPW}, nil); code != 200 {
		t.Fatalf("victim logs in: %d %s", code, b)
	}
}

// C1: after the cooldown a re-sign-up replaces the password, but only with a new code to the mailbox; the owner's
// verify with the old password fails and the attacker never gets a session.
func TestHTTP_ReplacedPendingPasswordNeedsTheMailboxAndThePassword(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := newAPI(t, s)
	openSignups(t, s)
	const email, victimPW, attackerPW = "victim@example.com", "victim password 1", "attacker password 1"
	victim, attacker := newClient(), newClient()
	signup := func(c *http.Client, pw string) (int, []byte) {
		return a.call(c, "POST", "/api/auth/signup", map[string]any{"email": email, "password": pw, "adult": true, "accept_terms": true}, nil)
	}
	signup(victim, victimPW)
	oldCode := lastCode(t, s, email)
	clk.advance(61 * time.Second)
	if code, b := signup(attacker, attackerPW); code != 201 || mailCount(t, s, email) != 2 {
		t.Fatalf("attacker re-signs up after the minute: %d %s (a new code must go to the mailbox)", code, b)
	}
	newCode := lastCode(t, s, email)
	if code, b := a.call(victim, "POST", "/api/auth/verify", map[string]string{"email": email, "code": oldCode, "password": victimPW}, nil); code != 400 ||
		obj(t, b)["error"] != "code_wrong" || obj(t, b)["attempts_left"] != float64(4) {
		t.Fatalf("the superseded code (compared with the new one): %d %s", code, b)
	}
	if code, b := a.call(victim, "POST", "/api/auth/verify", map[string]string{"email": email, "code": newCode, "password": victimPW}, nil); code != 400 ||
		obj(t, b)["error"] != "code_wrong" || obj(t, b)["attempts_left"] != float64(3) {
		t.Fatalf("the new code with a password that is no longer the account's: %d %s", code, b)
	}
	if code, b := a.call(attacker, "POST", "/api/auth/verify", map[string]string{"email": email, "code": wrongCode(newCode), "password": attackerPW}, nil); code != 400 ||
		obj(t, b)["error"] != "code_wrong" || obj(t, b)["attempts_left"] != float64(2) {
		t.Fatalf("attacker without the code: %d %s", code, b)
	}
	if code, b := a.call(attacker, "POST", "/api/auth/login", map[string]string{"email": email, "password": attackerPW}, nil); code != 403 ||
		obj(t, b)["error"] != "email_unverified" {
		t.Fatalf("attacker logs in: %d %s", code, b)
	}
	var sessions int
	s.db.QueryRow(`SELECT COUNT(*) FROM sessions s JOIN users u ON u.id = s.user_id WHERE u.email = ?`, email).Scan(&sessions)
	if sessions != 0 {
		t.Fatalf("sessions: %d", sessions)
	}
}

// C1: a right code with a wrong password answers exactly like a wrong code and spends an attempt.
func TestHTTP_VerifyNeedsTheAccountsPassword(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	openSignups(t, s)
	c := newClient()
	a.call(c, "POST", "/api/auth/signup", map[string]any{"email": "v@example.com", "password": testPassword, "adult": true, "accept_terms": true}, nil)
	code := lastCode(t, s, "v@example.com")
	for i, pw := range []string{"", "not the password 1"} {
		if st, b := a.call(c, "POST", "/api/auth/verify", map[string]string{"email": "v@example.com", "code": code, "password": pw}, nil); st != 400 ||
			obj(t, b)["error"] != "code_wrong" || obj(t, b)["attempts_left"] != float64(4-i) {
			t.Fatalf("right code, password %q: %d %s", pw, st, b)
		}
	}
	if st, b := a.call(c, "POST", "/api/auth/verify", map[string]string{"email": "v@example.com", "code": code, "password": testPassword}, nil); st != 200 {
		t.Fatalf("right code and password: %d %s", st, b)
	}
}

// I2: verified, disabled and unknown emails answer like an unusable code, each counted on the IP limit.
func TestHTTP_VerifyTellsNoRegisteredEmailApart(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	mustUser(t, s, "known@example.com", RoleUser)
	off, _ := mustUser(t, s, "off@example.com", RoleUser)
	s.SetDisabled(0, off.UserID, true)
	c := newClient()
	for _, e := range []string{"known@example.com", "off@example.com", "nobody@example.com"} {
		if st, b := a.call(c, "POST", "/api/auth/verify", map[string]string{"email": e, "code": "123456", "password": testPassword}, nil); st != 400 ||
			string(b) != `{"error":"code_invalid"}`+"\n" {
			t.Fatalf("%s: %d %q", e, st, b)
		}
	}
	for i := 3; i < 20; i++ {
		a.call(c, "POST", "/api/auth/verify", map[string]string{"email": "known@example.com", "code": "123456", "password": testPassword}, nil)
	}
	if st, b := a.call(c, "POST", "/api/auth/verify", map[string]string{"email": "known@example.com", "code": "123456", "password": testPassword}, nil); st != 429 {
		t.Fatalf("the 21st verify from one IP: %d %s", st, b)
	}
}

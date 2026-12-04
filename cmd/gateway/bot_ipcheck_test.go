package main

import (
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// newToken asks for an IP check token as the agent (code) from ip.
func (r *proxyRig) newToken(code, ip string) (int, string, ipCheckAnswer) {
	r.t.Helper()
	s, b, _ := r.do("POST", "/api/me/bot/ipcheck", "", code, `{}`, map[string]string{"X-Real-IP": ip})
	var a ipCheckAnswer
	json.Unmarshal([]byte(b), &a)
	return s, b, a
}

// page opens the public check page from ip, without any credential.
func (r *proxyRig) page(token, ip string) (int, string, map[string]string) {
	r.t.Helper()
	s, b, h := r.do("GET", "/api/ipcheck/"+token, "", "", "", map[string]string{"X-Real-IP": ip})
	return s, b, map[string]string{"type": h.Get("Content-Type"), "cache": h.Get("Cache-Control")}
}

func (r *proxyRig) result(token string) (int, string) {
	r.t.Helper()
	s, b, _ := r.do("GET", "/api/ipcheck/"+token+"/result", "", "", "", nil)
	return s, strings.TrimSpace(b)
}

var tokenPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestIPCheck_OneTimeToken(t *testing.T) {
	r := newProxyRig(t)
	s, b, a := r.newToken(r.code, "198.51.100.9")
	if s != 200 || !tokenPattern.MatchString(a.Token) || a.ExpiresAt != r.clk.now().Add(60*time.Second).UnixMilli() {
		t.Fatalf("token: %d %s", s, b)
	}
	// Only a bot code asks for one.
	if s, b := r.appReq("POST", "/api/me/bot/ipcheck", `{}`); s != 403 || !strings.Contains(b, `"bot_code_required"`) {
		t.Fatalf("session: %d %s", s, b)
	}
	if s, b := r.result(a.Token); s != 200 || b != `{"seen":false}` {
		t.Fatalf("not seen yet: %d %s", s, b)
	}
	// The page needs no credential; a session cookie is not read.
	s, b, h := r.page(a.Token, "203.0.113.7")
	if s != 200 || b != `<!doctype html><meta charset="utf-8"><title>ok</title>` || h["type"] != "text/html; charset=utf-8" || h["cache"] != "no-store" {
		t.Fatalf("page: %d %q %v", s, b, h)
	}
	// Only the first visit counts.
	if s, _, _ := r.page(a.Token, "198.51.100.9"); s != 200 {
		t.Fatalf("second visit: %d", s)
	}
	if s, b := r.result(a.Token); s != 200 || b != `{"seen":true,"ip":"203.0.113.7","sameAsAgent":false}` {
		t.Fatalf("result: %d %s", s, b)
	}
	// Read once: the token is gone.
	if s, _ := r.result(a.Token); s != 404 {
		t.Fatalf("result twice: %d", s)
	}
	if s, _, _ := r.page(a.Token, "203.0.113.7"); s != 404 {
		t.Fatalf("page after result: %d", s)
	}
	for _, tok := range []string{"0123456789abcdef0123456789abcdef", "nothex", strings.ToUpper(a.Token)} {
		if s, _, _ := r.page(tok, "1.2.3.4"); s != 404 {
			t.Fatalf("unknown %s: %d", tok, s)
		}
		if s, _ := r.result(tok); s != 404 {
			t.Fatalf("unknown result %s: %d", tok, s)
		}
	}
}

func TestIPCheck_ExpiresAfter60s(t *testing.T) {
	r := newProxyRig(t)
	_, _, a := r.newToken(r.code, "198.51.100.9")
	_, _, seen := r.newToken(r.code, "198.51.100.9")
	r.page(seen.Token, "203.0.113.7")
	r.clk.advance(59 * time.Second)
	if s, _, _ := r.page(a.Token, "203.0.113.7"); s != 200 {
		t.Fatalf("at 59 s: %d", s)
	}
	r.clk.advance(time.Second)
	if s, _, _ := r.page(a.Token, "203.0.113.7"); s != 404 {
		t.Fatalf("page at 60 s: %d", s)
	}
	if s, _ := r.result(a.Token); s != 404 {
		t.Fatalf("result at 60 s: %d", s)
	}
	if s, _ := r.result(seen.Token); s != 404 {
		t.Fatalf("a seen token's result at 60 s: %d", s)
	}
}

func TestIPCheck_SameAsAgentAgainstBothAgentIPs(t *testing.T) {
	r := newProxyRig(t)
	r.dialCode(r.code, proxyProto, win("tipsport", 1, "idle")) // the socket comes from 198.51.100.9
	for name, c := range map[string][3]string{
		// request IP, page IP, sameAsAgent
		"proxied":            {"192.0.2.1", "203.0.113.7", "false"},
		"the request's IP":   {"192.0.2.1", "192.0.2.1", "true"},
		"the socket's IP":    {"192.0.2.1", "198.51.100.9", "true"},
		"IPv4-mapped":        {"192.0.2.1", "::ffff:198.51.100.9", "true"},
		"IPv6: not compared": {"192.0.2.1", "2001:db8::1", "true"},
		"not an IP":          {"192.0.2.1", "unknown", "true"},
		"agent IP not IPv4":  {"2001:db8::2", "203.0.113.7", "true"},
	} {
		_, _, a := r.newToken(r.code, c[0])
		if s, _, _ := r.page(a.Token, c[1]); s != 200 {
			t.Fatalf("%s: page %d", name, s)
		}
		s, b := r.result(a.Token)
		var got struct {
			Seen        bool
			IP          string
			SameAsAgent bool
		}
		json.Unmarshal([]byte(b), &got)
		if s != 200 || !got.Seen || got.IP != c[1] || (got.SameAsAgent != (c[2] == "true")) {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
}

func TestIPCheck_AtMost20OpenPerCode(t *testing.T) {
	r := newProxyRig(t)
	for i := 0; i < ipChecksPerCode; i++ {
		if s, b, _ := r.newToken(r.code, "198.51.100.9"); s != 200 {
			t.Fatalf("token %d: %d %s", i, s, b)
		}
	}
	if s, b, _ := r.newToken(r.code, "198.51.100.9"); s != 429 || !strings.Contains(b, `"too_many_checks"`) {
		t.Fatalf("21st: %d %s", s, b)
	}
	other, _ := r.newAgent("Other")
	if s, b, _ := r.newToken(other, "198.51.100.9"); s != 200 {
		t.Fatalf("another code: %d %s", s, b)
	}
	// Expired tokens do not count.
	r.clk.advance(60 * time.Second)
	if s, b, _ := r.newToken(r.code, "198.51.100.9"); s != 200 {
		t.Fatalf("after expiry: %d %s", s, b)
	}
}

func TestIPCheck_JanitorDropsExpired(t *testing.T) {
	c := newIPChecks()
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	old, _ := c.create(1, []string{"1.2.3.4"}, t0)
	fresh, _ := c.create(1, []string{"1.2.3.4"}, t0.Add(30*time.Second))
	c.sweep(t0.Add(61 * time.Second))
	c.mu.Lock()
	_, hasOld := c.m[old.Token]
	_, hasFresh := c.m[fresh.Token]
	c.mu.Unlock()
	if hasOld || !hasFresh {
		t.Fatalf("after sweep: old %v fresh %v", hasOld, hasFresh)
	}
}

// The public routes work without the accounts' auth: a gateway that requires sign-in still serves them.
func TestIPCheck_PublicRoutesNeedNoSession(t *testing.T) {
	r := newProxyRig(t)
	_, _, a := r.newToken(r.code, "198.51.100.9")
	s, b, _ := r.do("GET", "/api/ipcheck/"+a.Token, "not-a-session", "", "", map[string]string{"X-Real-IP": "203.0.113.7"})
	if s != 200 || !strings.Contains(b, "<title>ok</title>") {
		t.Fatalf("with a bogus cookie: %d %s", s, b)
	}
}

// Visits and result polls race: every token answers seen:true exactly once (then 404), and a seen:false never
// follows the visit's answer. Run with -race.
func TestIPCheck_ConcurrentVisitAndResultStayOneTime(t *testing.T) {
	b := newBotHub(newConnRegistry(), nil)
	api := newIPCheckAPI(b)
	get := func(path, ip string) (int, string) {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Real-IP", ip)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	for round := 0; round < 50; round++ {
		a, ok := b.ipChecks.create(1, []string{"198.51.100.9"}, b.now())
		if !ok {
			t.Fatal("create")
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		seenTrue := 0
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, _ := get("/api/ipcheck/"+a.Token, "203.0.113.7"); s != 200 {
				t.Errorf("visit: %d", s)
			}
		}()
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					s, body := get("/api/ipcheck/"+a.Token+"/result", "198.51.100.9")
					if s == 404 {
						return
					}
					if strings.Contains(body, `"seen":true`) {
						if body != `{"seen":true,"ip":"203.0.113.7","sameAsAgent":false}` {
							t.Errorf("result: %s", body)
						}
						mu.Lock()
						seenTrue++
						mu.Unlock()
						return
					}
				}
			}()
		}
		wg.Wait()
		if seenTrue != 1 {
			t.Fatalf("round %d: seen:true answered %d times", round, seenTrue)
		}
		if s, _ := get("/api/ipcheck/"+a.Token+"/result", "198.51.100.9"); s != 404 {
			t.Fatalf("round %d: token kept after its result: %d", round, s)
		}
	}
}

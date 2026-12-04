package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// proxyRig is a loginRig (logins key on, one user with a session and a bot code, the app socket, a clock) for proxies.
type proxyRig struct{ *loginRig }

func newProxyRig(t *testing.T) *proxyRig { return &proxyRig{newLoginRig(t)} }

// proxyBody is a POST/PUT body; user and pass are a JSON value each ("null" or a quoted string).
func proxyBody(name, typ, host string, port any, user, pass string) string {
	return fmt.Sprintf(`{"name":%q,"type":%q,"host":%q,"port":%v,"username":%s,"password":%s}`, name, typ, host, port, user, pass)
}

func js(s string) string { b, _ := json.Marshal(s); return string(b) }

// create posts a proxy and expects 201.
func (r *proxyRig) create(name, user, pass string) proxyView {
	r.t.Helper()
	s, b := r.appReq("POST", "/api/me/bot/proxies", proxyBody(name, "http", "10.8.0.2", 3128, js(user), js(pass)))
	var v proxyView
	if json.Unmarshal([]byte(b), &v); s != 201 {
		r.t.Fatalf("POST %s: %d %s", name, s, b)
	}
	return v
}

// list is GET /api/me/bot/proxies.
func (r *proxyRig) list() []proxyView {
	r.t.Helper()
	s, b := r.appReq("GET", "/api/me/bot/proxies", "")
	var out struct{ Proxies []proxyView }
	if json.Unmarshal([]byte(b), &out); s != 200 || out.Proxies == nil {
		r.t.Fatalf("GET proxies: %d %s", s, b)
	}
	return out.Proxies
}

// dialCode opens code's bot socket over wss and posts a status of proto with windows; it reads the two {"type":"bot"}.
func (r *proxyRig) dialCode(code string, proto int, windows ...string) *websocket.Conn {
	r.t.Helper()
	hdr := map[string][]string{"X-Forwarded-Proto": {"https"}, "X-Real-IP": {"198.51.100.9"}}
	conn, status, err := dial(r.t, r.srv, "/ws?ticket="+wsTicket(r.t, r.srv, code)+"&feed=0&bot=1", hdr)
	if err != nil {
		r.t.Fatalf("bot socket: %d %v", status, err)
	}
	r.t.Cleanup(func() { conn.CloseNow() })
	expectBot(r.t, r.app, "on agent connect")
	st := strings.Replace(p2Status("", windows...), `"proto":2`, `"proto":`+i64s(int64(proto)), 1)
	if s, b := postStatus(r.t, r.srv, code, st); s != 204 {
		r.t.Fatalf("status: %d %s", s, b)
	}
	expectBot(r.t, r.app, "on status")
	return conn
}

// newAgent makes another bot code of the user: its code and agent id.
func (r *proxyRig) newAgent(name string) (string, int64) {
	r.t.Helper()
	code := newCode(r.t, r.srv, r.token, "bot")
	p, ok, err := r.svc.AuthenticateCode(code)
	if err != nil || !ok {
		r.t.Fatalf("code: %v %v", ok, err)
	}
	return code, p.CodeID
}

// appAsync sends an app request (session, HTTPS) in the background.
func (r *proxyRig) appAsync(method, path, body string) chan httpAnswer {
	done := make(chan httpAnswer, 1)
	go func() {
		s, b, _ := r.do(method, path, r.token, "", body, httpsHeader)
		done <- httpAnswer{s, strings.TrimSpace(b)}
	}()
	return done
}

func (r *proxyRig) windowProxyPath(agent int64, window string) string {
	return "/api/me/bot/agents/" + i64s(agent) + "/windows/" + window + "/proxy"
}

// assign runs PUT …/windows/{window}/proxy through agent conn (code), which answers ok; it reads {"type":"proxies"} on
// conn and {"type":"bot"} on the app.
func (r *proxyRig) assign(conn *websocket.Conn, code string, agent int64, window, proxyID string) {
	r.t.Helper()
	done := r.appAsync("PUT", r.windowProxyPath(agent, window), `{"proxyId":`+proxyID+`}`)
	cmd := readCommand(r.t, conn)
	if cmd.Action != "proxy" || cmd.WindowID != window || string(cmd.ProxyID) != proxyID {
		r.t.Fatalf("proxy command: %+v %s", cmd, cmd.ProxyID)
	}
	if s, b := postAck(r.t, r.srv, code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"`+window+`"}`); s != 204 {
		r.t.Fatalf("ack: %d %s", s, b)
	}
	if a := <-done; a.status != 200 || a.body != `{"ok":true}` {
		r.t.Fatalf("assign answer: %+v", a)
	}
	if got := readType(r.t, conn); got != "proxies" {
		r.t.Fatalf("agent after assign: %s", got)
	}
	expectBot(r.t, r.app, "after assign")
}

func proxyRoutes(id int64, agent int64) []struct{ method, path, body string } {
	return []struct{ method, path, body string }{
		{"GET", "/api/me/bot/proxies", ""},
		{"POST", "/api/me/bot/proxies", proxyBody("a", "http", "h", 1, `""`, `""`)},
		{"PUT", "/api/me/bot/proxies/" + i64s(id), proxyBody("a", "http", "h", 1, `null`, `null`)},
		{"DELETE", "/api/me/bot/proxies/" + i64s(id), ""},
		{"POST", "/api/me/bot/proxies/" + i64s(id) + "/check", `{}`},
		{"PUT", "/api/me/bot/agents/" + i64s(agent) + "/windows/tipsport-1/proxy", `{"proxyId":null}`},
		{"GET", "/api/me/bot/proxies/mine", ""},
		{"POST", "/api/me/bot/proxies/" + i64s(id) + "/reveal", `{}`},
	}
}

func TestBotProxies_OffWithoutAKeyAndHTTPSRequired(t *testing.T) {
	r := newProxyRig(t)
	px := r.create("home", "", "")
	r.bots.logins = nil
	for _, rt := range proxyRoutes(px.ID, r.agent) {
		for _, creds := range [][2]string{{r.token, ""}, {"", r.code}, {"", ""}} {
			if s, b, _ := r.do(rt.method, rt.path, creds[0], creds[1], rt.body, httpsHeader); s != 503 || !strings.Contains(b, `"proxies_unavailable"`) {
				t.Fatalf("off: %s %s: %d %s", rt.method, rt.path, s, b)
			}
		}
	}
	// Add window with a proxy is refused too; without one it is not gated.
	if s, b := r.appReq("POST", "/api/me/bot/agents/"+i64s(r.agent)+"/windows", `{"bookmaker":"tipsport","proxyId":`+i64s(px.ID)+`}`); s != 503 {
		t.Fatalf("add with proxy, off: %d %s", s, b)
	}
	// The IP check is not gated by the switch.
	if s, b := r.agentReq("POST", "/api/me/bot/ipcheck", `{}`); s != 200 {
		t.Fatalf("ipcheck off: %d %s", s, b)
	}
	r.bots.logins = mustCipher(t, testLoginKey(0), "")
	for _, rt := range proxyRoutes(px.ID, r.agent) {
		for _, creds := range [][2]string{{r.token, ""}, {"", r.code}, {"", ""}} {
			if s, b, _ := r.do(rt.method, rt.path, creds[0], creds[1], rt.body, map[string]string{"X-Forwarded-Proto": "http"}); s != 403 ||
				!strings.Contains(b, `"https_required"`) {
				t.Fatalf("http: %s %s: %d %s", rt.method, rt.path, s, b)
			}
		}
		if s, _, _ := r.do(rt.method, rt.path, "", "", rt.body, httpsHeader); s != 401 {
			t.Fatalf("no auth: %s %s: %d", rt.method, rt.path, s)
		}
	}
	// CSRF guards the app's writes.
	if s, b, _ := r.do("POST", "/api/me/bot/proxies", r.token, "", proxyBody("x", "http", "h", 1, `""`, `""`),
		map[string]string{"X-Forwarded-Proto": "https", "Origin": "https://evil.example"}); s != 403 || !strings.Contains(b, `"bad_origin"`) {
		t.Fatalf("cross-site POST: %d %s", s, b)
	}
}

func TestBotProxies_Validation(t *testing.T) {
	r := newProxyRig(t)
	long := func(c string, n int) string { return strings.Repeat(c, n) }
	bad := map[string]string{
		"not an object":       `[]`,
		"field missing":       `{"name":"a","type":"http","host":"h","port":1,"username":""}`,
		"extra field":         `{"name":"a","type":"http","host":"h","port":1,"username":"","password":"","x":1}`,
		"duplicate key":       `{"name":"a","name":"b","type":"http","host":"h","port":1,"username":"","password":""}`,
		"name null":           `{"name":null,"type":"http","host":"h","port":1,"username":"","password":""}`,
		"type null":           `{"name":"a","type":null,"host":"h","port":1,"username":"","password":""}`,
		"port null":           `{"name":"a","type":"http","host":"h","port":null,"username":"","password":""}`,
		"name empty":          proxyBody("  ", "http", "h", 1, `""`, `""`),
		"name 41":             proxyBody(long("n", 41), "http", "h", 1, `""`, `""`),
		"name control":        proxyBody("a\tb", "http", "h", 1, `""`, `""`),
		"type socks4":         proxyBody("a", "socks4", "h", 1, `""`, `""`),
		"type HTTP":           proxyBody("a", "HTTP", "h", 1, `""`, `""`),
		"port string":         proxyBody("a", "http", "h", `"3128"`, `""`, `""`),
		"port fraction":       proxyBody("a", "http", "h", 3128.5, `""`, `""`),
		"port 0":              proxyBody("a", "http", "h", 0, `""`, `""`),
		"port 65536":          proxyBody("a", "http", "h", 65536, `""`, `""`),
		"port negative":       proxyBody("a", "http", "h", -1, `""`, `""`),
		"port exponent":       proxyBody("a", "http", "h", "1e3", `""`, `""`),
		"host empty":          proxyBody("a", "http", " ", 1, `""`, `""`),
		"host bracketed IPv6": proxyBody("a", "http", "[::1]", 1, `""`, `""`),
		"host space":          proxyBody("a", "http", "a b", 1, `""`, `""`),
		"host underscore":     proxyBody("a", "http", "a_b.com", 1, `""`, `""`),
		"host label dash":     proxyBody("a", "http", "-a.com", 1, `""`, `""`),
		"host label 64":       proxyBody("a", "http", long("a", 64)+".com", 1, `""`, `""`),
		"host 254":            proxyBody("a", "http", strings.Repeat(long("a", 62)+".", 4)+"ab", 1, `""`, `""`),
		"host with port":      proxyBody("a", "http", "h:80", 1, `""`, `""`),
		"host IPv6 zone":      proxyBody("a", "http", "fe80::1%eth0", 1, `""`, `""`),
		"username colon":      proxyBody("a", "http", "h", 1, `"ja:n"`, `"p"`),
		"username 101":        proxyBody("a", "http", "h", 1, js(long("u", 101)), `"p"`),
		"username control":    proxyBody("a", "http", "h", 1, `"ja\u0000n"`, `"p"`),
		"password 201":        proxyBody("a", "http", "h", 1, `"u"`, js(long("p", 201))),
		"password control":    proxyBody("a", "http", "h", 1, `"u"`, `"p\u007f"`),
		"username number":     proxyBody("a", "http", "h", 1, `5`, `"p"`),
		"socks5 user bytes":   proxyBody("a", "socks5", "h", 1, js(long("€", 86)), `"p"`),
		"socks5 pass bytes":   proxyBody("a", "socks5", "h", 1, `"u"`, js(long("€", 86))),
		"password, no user":   proxyBody("a", "http", "h", 1, `""`, `"p"`),
		"password, null user": proxyBody("a", "http", "h", 1, `null`, `"p"`),
		"too big":             `{"name":"a",` + long(" ", 2048) + `"type":"http","host":"h","port":1,"username":"","password":""}`,
	}
	for name, body := range bad {
		if s, b := r.appReq("POST", "/api/me/bot/proxies", body); s != 400 || !strings.Contains(b, `"bad_proxy"`) {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
	good := map[string]string{
		"ipv4":           proxyBody("p1", "http", "10.8.0.2", 3128, `""`, `""`),
		"ipv6":           proxyBody("p2", "socks5", "2001:db8::7", 1080, `null`, `null`),
		"host name":      proxyBody(" p3 ", "http", " proxy-1.example.com ", 65535, `" jan "`, `" pass word "`),
		"one label":      proxyBody("p4", "http", "squid", 1, `"u"`, `"p"`),
		"host 253":       proxyBody("p5", "http", strings.Repeat(long("a", 62)+".", 4)+"a", 1, `""`, `""`),
		"socks5 255":     proxyBody("p6", "socks5", "h", 1, js(long("€", 85)), js(long("€", 85))),
		"name 40 runes":  proxyBody(long("ž", 40), "http", "h", 1, `""`, `""`),
		"username colon": proxyBody("p7", "http", "h", 1, `"jan"`, `"pa:ss"`),
	}
	for name, body := range good {
		if s, b := r.appReq("POST", "/api/me/bot/proxies", body); s != 201 {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
	l := r.list()
	byName := map[string]proxyView{}
	for _, v := range l {
		byName[v.Name] = v
	}
	if v := byName["p3"]; v.Host != "proxy-1.example.com" || v.User == nil || *v.User != "j…" || v.Port != 65535 {
		t.Fatalf("trimmed: %+v", v)
	}
	if v := byName["p2"]; v.User != nil || v.Type != "socks5" {
		t.Fatalf("null login on POST: %+v", v)
	}
	// The password is not trimmed.
	r.dialAgent(true, proxyProto)
	r.assignAs(byName["p3"].ID)
	if s, b := r.agentReq("POST", "/api/me/bot/proxies/"+i64s(byName["p3"].ID)+"/reveal", `{}`); s != 200 || !strings.Contains(b, `"password":" pass word "`) {
		t.Fatalf("reveal: %d %s", s, b)
	}
	if s, b := r.appReq("POST", "/api/me/bot/proxies", proxyBody("p1", "http", "h", 1, `""`, `""`)); s != 409 || !strings.Contains(b, `"proxy_name_taken"`) {
		t.Fatalf("name taken: %d %s", s, b)
	}
}

// assignAs stores an assignment of the rig's agent's tipsport-1 directly (the store, no command).
func (r *proxyRig) assignAs(proxyID int64) {
	r.t.Helper()
	if err := r.svc.SetWindowProxy(r.uid, r.agent, "tipsport-1", proxyID); err != nil {
		r.t.Fatal(err)
	}
}

func TestBotProxies_TooMany(t *testing.T) {
	r := newProxyRig(t)
	for i := 0; i < accounts.MaxBotProxies; i++ {
		r.create(fmt.Sprintf("p%d", i), "", "")
	}
	if s, b := r.appReq("POST", "/api/me/bot/proxies", proxyBody("x", "http", "h", 1, `""`, `""`)); s != 409 || !strings.Contains(b, `"too_many_proxies"`) {
		t.Fatalf("51st: %d %s", s, b)
	}
}

// reveal is the agent's reveal of proxy id: status and body.
func (r *proxyRig) reveal(id int64) (int, string) {
	r.t.Helper()
	return r.agentReq("POST", "/api/me/bot/proxies/"+i64s(id)+"/reveal", `{}`)
}

func TestBotProxies_PutLoginCases(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "jan.novak", "secret-1")
	if px.User == nil || *px.User != "ja…ak" || px.Check != nil || len(px.UsedBy) != 0 {
		t.Fatalf("created: %+v", px)
	}
	expectBot(t, r.app, "after POST")
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(px.ID))
	path := "/api/me/bot/proxies/" + i64s(px.ID)
	put := func(user, pass string) (int, string) {
		return r.appReq("PUT", path, proxyBody("home", "http", "10.8.0.2", 3128, user, pass))
	}
	ok := func(what, user, pass, wantUser, wantPass string) {
		t.Helper()
		r.clk.advance(time.Second)
		s, b := put(user, pass)
		if s != 200 {
			t.Fatalf("%s: %d %s", what, s, b)
		}
		if got := readType(t, agent); got != "proxies" {
			t.Fatalf("%s: agent got %s", what, got)
		}
		expectBot(t, r.app, what)
		var v proxyView
		json.Unmarshal([]byte(b), &v)
		if v.UpdatedAt != r.clk.now().UnixMilli() || len(v.UsedBy) != 1 || v.Check != nil {
			t.Fatalf("%s: %+v", what, v)
		}
		s, b = r.reveal(px.ID)
		if wantUser == "" {
			if s != 404 || !strings.Contains(b, `"no_login"`) || v.User != nil {
				t.Fatalf("%s: reveal %d %s, user %v", what, s, b, v.User)
			}
			return
		}
		want := `{"username":` + js(wantUser) + `,"password":` + js(wantPass) + `,"updatedAt":` + i64s(v.UpdatedAt) + `}` + "\n"
		if s != 200 || b != want || v.User == nil || *v.User != proxyUserTag(wantUser) {
			t.Fatalf("%s: reveal %d %s, want %s; user %v", what, s, b, want, v.User)
		}
	}
	ok("null keeps the login", `null`, `null`, "jan.novak", "secret-1")
	ok("null with an empty password keeps it", `null`, `""`, "jan.novak", "secret-1")
	for name, c := range map[string][2]string{"null user, a password": {`null`, `"x"`}, "removed, a password": {`""`, `"x"`}} {
		if s, b := put(c[0], c[1]); s != 400 || !strings.Contains(b, `"bad_proxy"`) {
			t.Fatalf("%s: %d %s", name, s, b)
		}
	}
	ok("new user name keeps the password", `"eva.svobodova"`, `""`, "eva.svobodova", "secret-1")
	ok("new user name, null password", `"karel"`, `null`, "karel", "secret-1")
	ok("both replace", `"petr"`, `"secret-2"`, "petr", "secret-2")
	ok("empty removes", `""`, `null`, "", "")
	ok("null keeps no login", `null`, `null`, "", "")
	if s, b := put(`"jan"`, `""`); s != 400 || !strings.Contains(b, `"bad_proxy"`) {
		t.Fatalf("user name without a stored password: %d %s", s, b)
	}
	ok("both set again", `"jan"`, `"secret-3"`, "jan", "secret-3")
	// socks5 with a stored password over 255 bytes is refused.
	long := strings.Repeat("€", 90)
	ok("long password", `"jan"`, js(long), "jan", long)
	if s, b := r.appReq("PUT", path, proxyBody("home", "socks5", "h", 1, `null`, `null`)); s != 400 || !strings.Contains(b, `"bad_proxy"`) {
		t.Fatalf("socks5 kept long password: %d %s", s, b)
	}
	// Unknown, another user's, a taken name.
	other := r.create("office", "", "")
	expectBot(t, r.app, "after POST office")
	if s, b := r.appReq("PUT", path, proxyBody("office", "http", "h", 1, `null`, `null`)); s != 409 || !strings.Contains(b, `"proxy_name_taken"`) {
		t.Fatalf("taken: %d %s", s, b)
	}
	if s, b := r.appReq("PUT", "/api/me/bot/proxies/99999", proxyBody("x", "http", "h", 1, `null`, `null`)); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("unknown: %d %s", s, b)
	}
	if s, b := r.appReq("PUT", "/api/me/bot/proxies/abc", proxyBody("x", "http", "h", 1, `null`, `null`)); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("bad id: %d %s", s, b)
	}
	otherToken := newUser(t, r.svc, "o@example.com", accounts.RoleUser)
	if s, b, _ := r.do("PUT", "/api/me/bot/proxies/"+i64s(other.ID), otherToken, "", proxyBody("x", "http", "h", 1, `null`, `null`), httpsHeader); s != 404 ||
		!strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("another user's: %d %s", s, b)
	}
}

func TestBotProxies_PutResetsCheckAndReveals(t *testing.T) {
	r := newProxyRig(t)
	r.dialAgent(true, proxyProto)
	px := r.create("home", "jan", "p")
	r.assignAs(px.ID)
	for i := 0; i < revealsPerProxyDay; i++ {
		if s, b := r.reveal(px.ID); s != 200 {
			t.Fatalf("reveal %d: %d %s", i, s, b)
		}
	}
	if s, b := r.reveal(px.ID); s != 429 || !strings.Contains(b, `"too_many_reveals"`) {
		t.Fatalf("over the cap: %d %s", s, b)
	}
	if s, b := r.agentReq("POST", "/api/me/bot/proxies/"+i64s(px.ID)+"/check", `{"ok":true,"ms":18,"ip":"203.0.113.7"}`); s != 204 {
		t.Fatalf("check: %d %s", s, b)
	}
	if l := r.list(); l[0].Check == nil || !l[0].Check.OK {
		t.Fatalf("check stored: %+v", l[0])
	}
	if s, b := r.appReq("PUT", "/api/me/bot/proxies/"+i64s(px.ID), proxyBody("home", "http", "10.8.0.2", 3128, `null`, `null`)); s != 200 {
		t.Fatalf("PUT: %d %s", s, b)
	}
	if l := r.list(); l[0].Check != nil {
		t.Fatalf("check kept: %+v", l[0])
	}
	if s, b := r.reveal(px.ID); s != 200 {
		t.Fatalf("reveal after PUT: %d %s", s, b)
	}
}

func TestBotProxies_ListUsedByAndDelete(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	home := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	office := r.create("office", "", "")
	expectBot(t, r.app, "POST")
	r.assign(agent, r.code, r.agent, "tipsport-2", i64s(home.ID))
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(home.ID))
	// A revoked agent's window is not listed (its rows are gone with the revoke).
	l := r.list()
	if len(l) != 2 || l[0].Name != "home" || l[1].Name != "office" ||
		fmt.Sprint(l[0].UsedBy) != fmt.Sprintf("[{%d tipsport-1} {%d tipsport-2}]", r.agent, r.agent) || len(l[1].UsedBy) != 0 {
		t.Fatalf("list: %+v", l)
	}
	s, b := r.appReq("GET", "/api/me/bot/proxies", "")
	if want := `{"id":` + i64s(office.ID) + `,"name":"office","type":"http","host":"10.8.0.2","port":3128,"user":null,"updatedAt":` +
		i64s(office.UpdatedAt) + `,"usedBy":[],"check":null}`; s != 200 || !strings.Contains(b, want) {
		t.Fatalf("JSON: %s\nwant %s", b, want)
	}
	s, b = r.appReq("DELETE", "/api/me/bot/proxies/"+i64s(home.ID), "")
	if s != 409 || !strings.Contains(b, `"error":"proxy_in_use"`) ||
		!strings.Contains(b, `"usedBy":[{"agentId":`+i64s(r.agent)+`,"windowId":"tipsport-1"},{"agentId":`+i64s(r.agent)+`,"windowId":"tipsport-2"}]`) {
		t.Fatalf("delete used: %d %s", s, b)
	}
	r.assign(agent, r.code, r.agent, "tipsport-1", "null")
	r.assign(agent, r.code, r.agent, "tipsport-2", i64s(office.ID))
	if s, b := r.appReq("DELETE", "/api/me/bot/proxies/"+i64s(home.ID), ""); s != 204 {
		t.Fatalf("delete: %d %s", s, b)
	}
	expectBot(t, r.app, "after DELETE")
	if s, b := r.appReq("DELETE", "/api/me/bot/proxies/"+i64s(home.ID), ""); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("delete again: %d %s", s, b)
	}
	if l := r.list(); len(l) != 1 || l[0].Name != "office" {
		t.Fatalf("after delete: %+v", l)
	}
}

func TestBotProxies_AssignmentOnlyAfterTheAgentsOK(t *testing.T) {
	r := newProxyRig(t)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	path := r.windowProxyPath(r.agent, "tipsport-1")
	body := `{"proxyId":` + i64s(px.ID) + `}`
	assigned := func() bool {
		on, err := r.svc.ProxyAssignedToCode(r.agent, px.ID)
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	// Offline.
	if s, b := r.appReq("PUT", path, body); s != 409 || !strings.Contains(b, `"agent_offline"`) || assigned() {
		t.Fatalf("offline: %d %s", s, b)
	}
	// Protocol 9.
	old := r.dialAgent(true, 9)
	if s, b := r.appReq("PUT", path, body); s != 409 || !strings.Contains(b, `"agent_update"`) || assigned() {
		t.Fatalf("protocol 9: %d %s", s, b)
	}
	old.Close(websocket.StatusNormalClosure, "")
	waitBot(t, r.bots, r.uid, false)
	expectBot(t, r.app, "on disconnect")
	agent := r.dialAgent(true, proxyProto)
	// Bad bodies, unknown proxy, another agent.
	for name, c := range map[string][2]string{
		"no field":      {path, `{}`},
		"extra field":   {path, `{"proxyId":null,"x":1}`},
		"string id":     {path, `{"proxyId":"3"}`},
		"bad window id": {r.windowProxyPath(r.agent, "Tipsport-1"), body},
	} {
		if s, b := r.appReq("PUT", c[0], c[1]); s != 400 {
			t.Fatalf("%s: %d %s", name, s, b)
		}
	}
	if s, b := r.appReq("PUT", path, `{"proxyId":99999}`); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("unknown proxy: %d %s", s, b)
	}
	if s, b := r.appReq("PUT", r.windowProxyPath(99999, "tipsport-1"), body); s != 404 || !strings.Contains(b, `"unknown_agent"`) {
		t.Fatalf("unknown agent: %d %s", s, b)
	}
	// The agent refuses: nothing stored, 409 agent_refused with its message.
	done := r.appAsync("PUT", path, body)
	cmd := readCommand(t, agent)
	if assigned() {
		t.Fatal("stored before the answer")
	}
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":false,"error":"bad_state","message":"no such window"}`)
	if a := <-done; a.status != 409 || a.body != `{"error":"agent_refused","message":"no such window"}` || assigned() {
		t.Fatalf("refused: %+v", a)
	}
	// The agent does not answer in time: 504, nothing stored yet; its refusal afterwards stores nothing either.
	commandWait = 200 * time.Millisecond
	t.Cleanup(func() { commandWait = 10 * time.Second })
	done = r.appAsync("PUT", path, body)
	cmd = readCommand(t, agent)
	if a := <-done; a.status != 504 || assigned() {
		t.Fatalf("timeout: %+v", a)
	}
	if s, b := postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":false,"error":"bad_state"}`); s != 204 || assigned() {
		t.Fatalf("late refusal: %d %s", s, b)
	}
	commandWait = 10 * time.Second
	// ok: stored, then {"type":"proxies"} and {"type":"bot"}.
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(px.ID))
	if !assigned() {
		t.Fatal("not stored after ok")
	}
	// null: deleted after ok.
	r.assign(agent, r.code, r.agent, "tipsport-1", "null")
	if assigned() {
		t.Fatal("kept after null")
	}
}

func TestBotProxies_AddWindowWithProxyID(t *testing.T) {
	r := newProxyRig(t)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	path := "/api/me/bot/agents/" + i64s(r.agent) + "/windows"
	old := r.dialAgent(true, 9)
	if s, b := r.appReq("POST", path, `{"bookmaker":"betano","proxyId":`+i64s(px.ID)+`}`); s != 409 || !strings.Contains(b, `"agent_update"`) {
		t.Fatalf("protocol 9 with proxy: %d %s", s, b)
	}
	// Without proxyId a protocol-9 agent still adds windows; the command carries no proxyId.
	done := r.appAsync("POST", path, `{"bookmaker":"betano"}`)
	_, raw := readRaw(t, old)
	if strings.Contains(raw, "proxyId") {
		t.Fatalf("add without a proxy: %s", raw)
	}
	var m struct{ Command botCommand }
	json.Unmarshal([]byte(raw), &m)
	postAck(t, r.srv, r.code, `{"id":"`+m.Command.ID+`","ok":true,"windowId":"betano-1"}`)
	if a := <-done; a.status != 200 {
		t.Fatalf("add: %+v", a)
	}
	old.Close(websocket.StatusNormalClosure, "")
	waitBot(t, r.bots, r.uid, false)
	expectBot(t, r.app, "on disconnect")
	agent := r.dialAgent(true, proxyProto)
	if s, b := r.appReq("POST", path, `{"bookmaker":"betano","proxyId":99999}`); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("unknown proxy: %d %s", s, b)
	}
	done = r.appAsync("POST", path, `{"bookmaker":"betano","proxyId":`+i64s(px.ID)+`}`)
	cmd := readCommand(t, agent)
	if cmd.Action != "add" || cmd.Bookmaker != "betano" || string(cmd.ProxyID) != i64s(px.ID) {
		t.Fatalf("add command: %+v %s", cmd, cmd.ProxyID)
	}
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"betano-2"}`)
	if a := <-done; a.status != 200 || a.body != `{"ok":true,"windowId":"betano-2"}` {
		t.Fatalf("add answer: %+v", a)
	}
	if got := readType(t, agent); got != "proxies" {
		t.Fatalf("agent after add: %s", got)
	}
	expectBot(t, r.app, "after add")
	s, b := r.agentReq("GET", "/api/me/bot/proxies/mine", "")
	want := `{"windows":[{"windowId":"betano-2","proxy":{"id":` + i64s(px.ID) + `,"name":"home","type":"http","host":"10.8.0.2","port":3128,"hasLogin":false,"updatedAt":` +
		i64s(px.UpdatedAt) + `}}]}` + "\n"
	if s != 200 || b != want {
		t.Fatalf("mine: %d %s\nwant %s", s, b, want)
	}
}

// readRaw reads the next message on conn as text.
func readRaw(t *testing.T, conn *websocket.Conn) (websocket.MessageType, string) {
	t.Helper()
	m := readJSON(t, conn)
	b, _ := json.Marshal(m)
	return websocket.MessageText, string(b)
}

func TestBotProxies_RevealRules(t *testing.T) {
	r := newProxyRig(t)
	px := r.create("home", "jan", "p1")
	expectBot(t, r.app, "POST")
	if s, b := r.reveal(px.ID); s != 409 || !strings.Contains(b, `"agent_offline"`) {
		t.Fatalf("no socket: %d %s", s, b)
	}
	plain := r.dialAgent(false, proxyProto)
	if s, b := r.reveal(px.ID); s != 403 || !strings.Contains(b, `"https_required"`) {
		t.Fatalf("plain socket: %d %s", s, b)
	}
	plain.Close(websocket.StatusNormalClosure, "")
	waitBot(t, r.bots, r.uid, false)
	expectBot(t, r.app, "on disconnect")
	agent := r.dialAgent(true, proxyProto)
	if s, b := r.reveal(px.ID); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("not assigned: %d %s", s, b)
	}
	if s, b := r.reveal(99999); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("unknown: %d %s", s, b)
	}
	// Another agent's window does not make it visible to this one.
	_, otherAgent := r.newAgent("Other")
	if err := r.svc.SetWindowProxy(r.uid, otherAgent, "betano-1", px.ID); err != nil {
		t.Fatal(err)
	}
	if s, _ := r.reveal(px.ID); s != 404 {
		t.Fatalf("another agent's window: %d", s)
	}
	// The check grant: a proxy_check command to this agent makes it visible for 120 s.
	// otherAgent has the window but is offline; this agent is online without one: it gets the command.
	s, b := r.appReq("POST", "/api/me/bot/proxies/"+i64s(px.ID)+"/check", ``)
	if s != 202 || b != `{"agentId":`+i64s(r.agent)+`}`+"\n" {
		t.Fatalf("check: %d %s", s, b)
	}
	if cmd := readCommand(t, agent); cmd.Action != "proxy_check" || string(cmd.ProxyID) != i64s(px.ID) || cmd.WindowID != "" {
		t.Fatalf("proxy_check: %+v", cmd)
	}
	s, b, hdr := r.do("POST", "/api/me/bot/proxies/"+i64s(px.ID)+"/reveal", "", r.code, `{}`, httpsHeader)
	if want := `{"username":"jan","password":"p1","updatedAt":` + i64s(px.UpdatedAt) + `}` + "\n"; s != 200 || b != want || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("granted reveal: %d %s %v", s, b, hdr)
	}
	r.clk.advance(121 * time.Second)
	if s, b := r.reveal(px.ID); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("grant expired: %d %s", s, b)
	}
	// Assigned: visible; no login → no_login.
	r.assignAs(px.ID)
	noLogin := r.create("bare", "", "")
	if err := r.svc.SetWindowProxy(r.uid, r.agent, "tipsport-2", noLogin.ID); err != nil {
		t.Fatal(err)
	}
	if s, b := r.reveal(noLogin.ID); s != 404 || !strings.Contains(b, `"no_login"`) {
		t.Fatalf("no login: %d %s", s, b)
	}
	// The cap (200 per Prague day; 1 used above), then the next Prague day.
	for i := 1; i < revealsPerProxyDay; i++ {
		if s, b := r.reveal(px.ID); s != 200 {
			t.Fatalf("reveal %d: %d %s", i, s, b)
		}
	}
	if s, b := r.reveal(px.ID); s != 429 || !strings.Contains(b, `"too_many_reveals"`) {
		t.Fatalf("cap: %d %s", s, b)
	}
	r.clk.t = time.Date(2026, 11, 25, 23, 0, 0, 0, time.UTC) // 2026-11-26 00:00 Prague
	if s, b := r.reveal(px.ID); s != 200 {
		t.Fatalf("next day: %d %s", s, b)
	}
	// A lost key or a secret that does not open: 409 proxy_failing.
	r.bots.logins = mustCipher(t, testLoginKey(5), "")
	if s, b := r.reveal(px.ID); s != 409 || !strings.Contains(b, `"proxy_failing"`) {
		t.Fatalf("key lost: %d %s", s, b)
	}
}

func TestBotProxies_CheckResult(t *testing.T) {
	r := newProxyRig(t)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	path := "/api/me/bot/proxies/" + i64s(px.ID) + "/check"
	r.dialAgent(true, proxyProto)
	if s, b := r.agentReq("POST", path, `{"ok":true,"ip":"203.0.113.7"}`); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("not visible: %d %s", s, b)
	}
	r.assignAs(px.ID)
	for name, body := range map[string]string{
		"ok missing":    `{"ip":"203.0.113.7"}`,
		"bad ip":        `{"ok":true,"ip":"203.0.113"}`,
		"ip with port":  `{"ok":true,"ip":"203.0.113.7:80"}`,
		"error 121":     `{"ok":false,"error":"` + strings.Repeat("e", 121) + `"}`,
		"error control": `{"ok":false,"error":"a\nb"}`,
		"ms negative":   `{"ok":true,"ms":-1}`,
		"ms fraction":   `{"ok":true,"ms":1.5}`,
		"not an object": `[]`,
	} {
		if s, b := r.agentReq("POST", path, body); s != 400 || !strings.Contains(b, `"bad_check"`) {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
	// A result for an older edit is ignored.
	if s, b := r.agentReq("POST", path, `{"ok":true,"ip":"203.0.113.7","updatedAt":1}`); s != 204 {
		t.Fatalf("stale: %d %s", s, b)
	}
	if l := r.list(); l[0].Check != nil {
		t.Fatalf("stale stored: %+v", l[0].Check)
	}
	if s, b := r.agentReq("POST", path, `{"ok":true,"ms":18,"ip":"203.0.113.7","updatedAt":`+i64s(px.UpdatedAt)+`}`); s != 204 {
		t.Fatalf("check: %d %s", s, b)
	}
	expectBot(t, r.app, "after check")
	if c := r.list()[0].Check; c == nil || !c.OK || c.Ms != 18 || c.IP != "203.0.113.7" || c.Error != "" || c.At != r.clk.now().UnixMilli() {
		t.Fatalf("stored: %+v", c)
	}
	if s, b := r.agentReq("POST", path, `{"ok":false,"ms":20000,"error":"not seen"}`); s != 204 {
		t.Fatalf("failed check: %d %s", s, b)
	}
	expectBot(t, r.app, "after failed check")
	if c := r.list()[0].Check; c == nil || c.OK || c.Error != "not seen" || c.IP != "" {
		t.Fatalf("failed stored: %+v", c)
	}
	// An empty ip is "no IP" (contract §4.2).
	if s, b := r.agentReq("POST", path, `{"ok":true,"ip":"203.0.113.7"}`); s != 204 {
		t.Fatalf("check: %d %s", s, b)
	}
	expectBot(t, r.app, "after check with an ip")
	if s, b := r.agentReq("POST", path, `{"ok":false,"ms":20000,"ip":"","error":"check failed"}`); s != 204 {
		t.Fatalf("empty ip: %d %s", s, b)
	}
	expectBot(t, r.app, "after check with an empty ip")
	if c := r.list()[0].Check; c == nil || c.OK || c.IP != "" || c.Error != "check failed" {
		t.Fatalf("empty ip stored: %+v", c)
	}
}

// Proxy commands are serialised per window (contract §10): a second one for the same window while the first awaits
// the agent's answer is 409 window_busy and never reaches the agent; another window is not held.
func TestBotProxies_ProxyCommandsSerialisedPerWindow(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	home := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	office := r.create("office", "", "")
	expectBot(t, r.app, "POST")
	first := r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":`+i64s(home.ID)+`}`)
	cmd := readCommand(t, agent)
	for _, body := range []string{`{"proxyId":` + i64s(office.ID) + `}`, `{"proxyId":null}`} {
		if s, b := r.appReq("PUT", r.windowProxyPath(r.agent, "tipsport-1"), body); s != 409 || !strings.Contains(b, `"window_busy"`) {
			t.Fatalf("second while the first waits: %d %s", s, b)
		}
	}
	// Another window goes through meanwhile.
	other := r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-2"), `{"proxyId":`+i64s(office.ID)+`}`)
	cmd2 := readCommand(t, agent)
	if cmd2.WindowID != "tipsport-2" {
		t.Fatalf("other window: %+v", cmd2)
	}
	postAck(t, r.srv, r.code, `{"id":"`+cmd2.ID+`","ok":true,"windowId":"tipsport-2"}`)
	if a := <-other; a.status != 200 {
		t.Fatalf("other window: %+v", a)
	}
	readType(t, agent) // proxies
	expectBot(t, r.app, "after the other window")
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`)
	if a := <-first; a.status != 200 {
		t.Fatalf("first: %+v", a)
	}
	readType(t, agent) // proxies
	expectBot(t, r.app, "after the first")
	// Free again once the first is stored.
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(office.ID))
	mine, _ := r.svc.ListProxiesOfCode(r.agent)
	if len(mine) != 2 || mine[0].Proxy.ID != office.ID || mine[1].Proxy.ID != office.ID {
		t.Fatalf("rows: %+v", mine)
	}
	// A refused or timed-out command frees the window too.
	done := r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":null}`)
	cmd = readCommand(t, agent)
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":false,"error":"bad_state"}`)
	if a := <-done; a.status != 409 || !strings.Contains(a.body, "agent_refused") {
		t.Fatalf("refused: %+v", a)
	}
	r.assign(agent, r.code, r.agent, "tipsport-1", "null")
}

func TestBotProxies_ProxiesMessageOnlyToTheRightProtocol10Agent(t *testing.T) {
	r := newProxyRig(t)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	using := r.dialAgent(true, proxyProto)
	r.assign(using, r.code, r.agent, "tipsport-1", i64s(px.ID))
	oldCode, oldAgent := r.newAgent("Old")
	old := r.dialCode(oldCode, 9, win("betano", 1, "idle"))
	if err := r.svc.SetWindowProxy(r.uid, oldAgent, "betano-1", px.ID); err != nil {
		t.Fatal(err)
	}
	idleCode, _ := r.newAgent("Idle")
	idle := r.dialCode(idleCode, proxyProto, win("fortuna", 1, "idle"))
	if s, b := r.appReq("PUT", "/api/me/bot/proxies/"+i64s(px.ID), proxyBody("home2", "http", "10.8.0.3", 3128, `null`, `null`)); s != 200 {
		t.Fatalf("PUT: %d %s", s, b)
	}
	if got := readType(t, using); got != "proxies" {
		t.Fatalf("using agent: %s", got)
	}
	expectBot(t, r.app, "after PUT")
	expectNothing(t, old, 300*time.Millisecond, "a protocol-9 agent")
	expectNothing(t, idle, 100*time.Millisecond, "an agent without a window on it")
}

func TestBotProxies_CheckPicksTheAgent(t *testing.T) {
	r := newProxyRig(t)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	path := "/api/me/bot/proxies/" + i64s(px.ID) + "/check"
	if s, b := r.appReq("POST", path, ``); s != 409 || !strings.Contains(b, `"no_agent"`) {
		t.Fatalf("none: %d %s", s, b)
	}
	if s, b := r.appReq("POST", "/api/me/bot/proxies/99999/check", ``); s != 404 || !strings.Contains(b, `"unknown_proxy"`) {
		t.Fatalf("unknown: %d %s", s, b)
	}
	r.dialAgent(true, 9) // below protocol 10: never picked
	if s, b := r.appReq("POST", path, ``); s != 409 || !strings.Contains(b, `"no_agent"`) {
		t.Fatalf("protocol 9 only: %d %s", s, b)
	}
	// Two more agents: b (higher id) has a window on the proxy, a (lower) has none.
	codeA, agentA := r.newAgent("A")
	codeB, agentB := r.newAgent("B")
	connA := r.dialCode(codeA, proxyProto, win("tipsport", 1, "idle"))
	connB := r.dialCode(codeB, proxyProto, win("betano", 1, "idle"))
	if s, b := r.appReq("POST", path, ``); s != 202 || b != `{"agentId":`+i64s(agentA)+`}`+"\n" {
		t.Fatalf("lowest online: %d %s", s, b)
	}
	readCommand(t, connA)
	if err := r.svc.SetWindowProxy(r.uid, agentB, "betano-1", px.ID); err != nil {
		t.Fatal(err)
	}
	if s, b := r.appReq("POST", path, ``); s != 202 || b != `{"agentId":`+i64s(agentB)+`}`+"\n" {
		t.Fatalf("with a window: %d %s", s, b)
	}
	cmd := readCommand(t, connB)
	// The agent's answer is taken.
	if s, b := postAck(t, r.srv, codeB, `{"id":"`+cmd.ID+`","ok":true}`); s != 204 {
		t.Fatalf("ack: %d %s", s, b)
	}
}

func TestBotProxies_RemoveCommandDeletesTheAssignment(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(px.ID))
	done := commandAsync(t, r.srv, r.token, fmt.Sprintf("/api/me/bot/agents/%d/windows/tipsport-1/remove", r.agent), ``)
	cmd := readCommand(t, agent)
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`)
	<-done
	if on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); on {
		t.Fatal("assignment kept after remove")
	}
}

// Neither a proxy's user name nor its password reaches the log.
func TestBotProxies_NeverLogged(t *testing.T) {
	r := newProxyRig(t)
	buf := captureLogs(t)
	const user, pass = "Uzivatel.Proxy", "Heslo-Proxy-42"
	r.dialAgent(true, proxyProto)
	px := r.create("home", user, pass)
	r.appReq("POST", "/api/me/bot/proxies", proxyBody("x", "http", "h", 1, js(user), js(pass))[:30]) // refused
	r.appReq("PUT", "/api/me/bot/proxies/"+i64s(px.ID), proxyBody("home", "http", "h", 1, js(user), js(pass)))
	r.assignAs(px.ID)
	if s, b := r.reveal(px.ID); s != 200 || !strings.Contains(b, pass) {
		t.Fatalf("reveal: %d %s", s, b)
	}
	r.bots.logins = mustCipher(t, testLoginKey(5), "")
	r.reveal(px.ID) // fails: an error line
	out := buf.String()
	if !strings.Contains(out, "bot proxy revealed") || !strings.Contains(out, "bot proxy could not be decrypted") {
		t.Fatalf("the expected lines are missing:\n%s", out)
	}
	for _, s := range []string{user, pass} {
		if strings.Contains(out, s) {
			t.Fatalf("%q in the log:\n%s", s, out)
		}
	}
}

func TestWindowProblem_ProxyChecking(t *testing.T) {
	for reason, want := range map[string]string{
		"Proxy home: checking":         "",
		"Proxy my home: checking":      "",
		"Proxy home unreachable":       "blocked",
		"Proxy home: login refused":    "blocked",
		"Proxy home shows the real IP": "blocked",
		"Proxy: not available":         "blocked",
		"Checking":                     "blocked",
		"proxy home: checking":         "blocked",
	} {
		if got := windowProblem(botWindow{State: "blocked", Mode: "bot", Reason: reason}, false); got != want {
			t.Errorf("%q: %q, want %q", reason, got, want)
		}
	}
	if got := windowProblem(botWindow{State: "down", Mode: "bot", Reason: "Proxy home: checking"}, false); got != "down" {
		t.Errorf("down with the checking reason: %q", got)
	}
}

// The app stops waiting (504 or a closed tab): the agent's later ok is still stored, and the window stays held until
// then; an answer that never comes frees the window after proxyAckWait and stores nothing (contract §10).
func TestBotProxies_AnswerAfterTheAppStoppedWaitingIsStored(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	path := r.windowProxyPath(r.agent, "tipsport-1")
	body := `{"proxyId":` + i64s(px.ID) + `}`
	assigned := func() bool { on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); return on }

	// 504, then a late ok.
	commandWait = 200 * time.Millisecond
	t.Cleanup(func() { commandWait = 10 * time.Second })
	done := r.appAsync("PUT", path, body)
	cmd := readCommand(t, agent)
	if a := <-done; a.status != 504 || assigned() {
		t.Fatalf("timeout: %+v", a)
	}
	if s, b := r.appReq("PUT", path, `{"proxyId":null}`); s != 409 || !strings.Contains(b, `"window_busy"`) {
		t.Fatalf("held after the 504: %d %s", s, b)
	}
	if s, b := postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`); s != 204 || !assigned() {
		t.Fatalf("late ok: %d %s, assigned %v", s, b, assigned())
	}
	if got := readType(t, agent); got != "proxies" {
		t.Fatalf("agent after the late ok: %s", got)
	}
	expectBot(t, r.app, "after the late ok")
	commandWait = 10 * time.Second

	// A closed tab: the request's cancel does not end the wait; the ok is stored and answered.
	ctx, cancel := context.WithCancel(context.Background())
	cancelled := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, "PUT", r.srv.URL+path, strings.NewReader(`{"proxyId":null}`))
		req.Header.Set("Origin", r.srv.URL)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", accounts.CookieName+"="+r.token)
		req.Header.Set("X-Forwarded-Proto", "https")
		_, err := http.DefaultClient.Do(req)
		cancelled <- err
	}()
	cmd = readCommand(t, agent)
	cancel()
	if err := <-cancelled; err == nil {
		t.Fatal("the request was not cancelled")
	}
	time.Sleep(50 * time.Millisecond) // the server sees the closed connection
	if s, b := postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`); s != 204 || assigned() {
		t.Fatalf("ok after the cancel: %d %s, assigned %v", s, b, assigned())
	}
	readType(t, agent) // proxies
	expectBot(t, r.app, "after the ok of a cancelled request")

	// No answer at all: after proxyAckWait the window is free and the late answer is unknown.
	commandWait, proxyAckWait = 100*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { commandWait, proxyAckWait = 10*time.Second, 2*time.Minute })
	done = r.appAsync("PUT", path, body)
	cmd = readCommand(t, agent)
	if a := <-done; a.status != 504 {
		t.Fatalf("timeout: %+v", a)
	}
	time.Sleep(400 * time.Millisecond)
	if s, b := postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`); s != 404 || assigned() {
		t.Fatalf("answer after expiry: %d %s", s, b)
	}
	commandWait = 10 * time.Second
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(px.ID))
}

// A remove and a proxy command of one window exclude each other (409 window_busy), so no assignment is written after
// the window is gone; a proxy null the agent refuses with unknown_window deletes a row left behind.
func TestBotProxies_RemoveRacingProxy(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	removePath := fmt.Sprintf("/api/me/bot/agents/%d/windows/tipsport-1/remove", r.agent)
	// A proxy command in flight: the remove waits its turn.
	done := r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":`+i64s(px.ID)+`}`)
	cmd := readCommand(t, agent)
	if s, b := r.appReq("POST", removePath, ``); s != 409 || !strings.Contains(b, `"window_busy"`) {
		t.Fatalf("remove while a proxy command waits: %d %s", s, b)
	}
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`)
	<-done
	readType(t, agent)
	expectBot(t, r.app, "after the proxy")
	// A remove in flight: the proxy command waits its turn.
	done = r.appAsync("POST", removePath, ``)
	cmd = readCommand(t, agent)
	if s, b := r.appReq("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":null}`); s != 409 || !strings.Contains(b, `"window_busy"`) {
		t.Fatalf("proxy while a remove waits: %d %s", s, b)
	}
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`)
	if a := <-done; a.status != 200 {
		t.Fatalf("remove: %+v", a)
	}
	expectBot(t, r.app, "after the remove")
	if on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); on {
		t.Fatal("assignment kept after remove")
	}
	// A row left behind (an older gateway): proxy null refused with unknown_window deletes it.
	if err := r.svc.SetWindowProxy(r.uid, r.agent, "tipsport-1", px.ID); err != nil {
		t.Fatal(err)
	}
	done = r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":null}`)
	cmd = readCommand(t, agent)
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":false,"error":"unknown_window","message":"no window tipsport-1"}`)
	if a := <-done; a.status != 200 || a.body != `{"ok":true}` {
		t.Fatalf("unknown window: %+v", a)
	}
	if on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); on {
		t.Fatal("ghost row kept")
	}
	readType(t, agent) // proxies
	// Another refusal of a null leaves the row alone.
	if err := r.svc.SetWindowProxy(r.uid, r.agent, "tipsport-1", px.ID); err != nil {
		t.Fatal(err)
	}
	done = r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":null}`)
	cmd = readCommand(t, agent)
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":false,"error":"bad_state","message":"busy"}`)
	if a := <-done; a.status != 409 || !strings.Contains(a.body, "agent_refused") {
		t.Fatalf("other refusal: %+v", a)
	}
	if on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); !on {
		t.Fatal("row deleted on another refusal")
	}
}

// A proxy named by a proxy command that awaits its answer cannot be deleted.
func TestBotProxies_DeleteRefusedWhileACommandNamesIt(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	done := r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-2"), `{"proxyId":`+i64s(px.ID)+`}`)
	cmd := readCommand(t, agent)
	s, b := r.appReq("DELETE", "/api/me/bot/proxies/"+i64s(px.ID), "")
	if s != 409 || !strings.Contains(b, `"usedBy":[{"agentId":`+i64s(r.agent)+`,"windowId":"tipsport-2"}]`) {
		t.Fatalf("delete while named: %d %s", s, b)
	}
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":false,"error":"bad_state"}`)
	<-done
	if s, b := r.appReq("DELETE", "/api/me/bot/proxies/"+i64s(px.ID), ""); s != 204 {
		t.Fatalf("delete after: %d %s", s, b)
	}
}

// An add whose assignment cannot be stored after the agent's ok still answers 200 with the window (it exists).
func TestBotProxies_AddAnswersTheWindowWhenTheStoreFails(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	done := r.appAsync("POST", "/api/me/bot/agents/"+i64s(r.agent)+"/windows", `{"bookmaker":"betano","proxyId":`+i64s(px.ID)+`}`)
	cmd := readCommand(t, agent)
	if _, err := r.svc.DeleteBotProxy(r.uid, px.ID); err != nil { // gone meanwhile (past the handler's check)
		t.Fatal(err)
	}
	postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"betano-2"}`)
	if a := <-done; a.status != 200 || a.body != `{"ok":true,"windowId":"betano-2"}` {
		t.Fatalf("add: %+v", a)
	}
	if mine, _ := r.svc.ListProxiesOfCode(r.agent); len(mine) != 0 {
		t.Fatalf("rows: %+v", mine)
	}
}

// A remove whose request ends (504) still counts: its late ok deletes the window's assignment (and login).
func TestBotProxies_RemoveIsDurable(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(px.ID))
	commandWait = 200 * time.Millisecond
	t.Cleanup(func() { commandWait = 10 * time.Second })
	done := r.appAsync("POST", fmt.Sprintf("/api/me/bot/agents/%d/windows/tipsport-1/remove", r.agent), ``)
	cmd := readCommand(t, agent)
	if a := <-done; a.status != 504 {
		t.Fatalf("remove: %+v", a)
	}
	if on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); !on {
		t.Fatal("deleted before the answer")
	}
	if s, b := postAck(t, r.srv, r.code, `{"id":"`+cmd.ID+`","ok":true,"windowId":"tipsport-1"}`); s != 204 {
		t.Fatalf("late ok: %d %s", s, b)
	}
	if on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); on {
		t.Fatal("assignment kept after the late ok of a remove")
	}
}

// statusWithBoot is a protocol-10 status of tipsport-1 and tipsport-2 idle with boot id boot.
func statusWithBoot(boot string) string {
	return strings.Replace(p2Status(boot, win("tipsport", 1, "idle"), win("tipsport", 2, "idle")), `"proto":2`, `"proto":10`, 1)
}

// An agent that restarted (another boot id) never answers the commands sent to its old process: its pending proxy and
// remove commands are dropped at once (windows released, a late answer is 404); the same boot id keeps them.
func TestBotProxies_AgentRestartDropsPendingCommands(t *testing.T) {
	r := newProxyRig(t)
	agent := r.dialAgent(true, proxyProto)
	px := r.create("home", "", "")
	expectBot(t, r.app, "POST")
	bootA, bootB := strings.Repeat("a", 16), strings.Repeat("b", 16)
	if s, b := postStatus(t, r.srv, r.code, statusWithBoot(bootA)); s != 204 {
		t.Fatalf("status: %d %s", s, b)
	}
	commandWait = 200 * time.Millisecond
	t.Cleanup(func() { commandWait = 10 * time.Second })
	proxyDone := r.appAsync("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":`+i64s(px.ID)+`}`)
	proxyCmd := readCommand(t, agent)
	removeDone := r.appAsync("POST", fmt.Sprintf("/api/me/bot/agents/%d/windows/tipsport-2/remove", r.agent), ``)
	removeCmd := readCommand(t, agent)
	if a := <-proxyDone; a.status != 504 {
		t.Fatalf("proxy: %+v", a)
	}
	if a := <-removeDone; a.status != 504 {
		t.Fatalf("remove: %+v", a)
	}
	// The same boot id: still pending, the window still held.
	postStatus(t, r.srv, r.code, statusWithBoot(bootA))
	if s, b := r.appReq("PUT", r.windowProxyPath(r.agent, "tipsport-1"), `{"proxyId":null}`); s != 409 || !strings.Contains(b, `"window_busy"`) {
		t.Fatalf("same boot: %d %s", s, b)
	}
	// Another boot id: both dropped.
	postStatus(t, r.srv, r.code, statusWithBoot(bootB))
	for _, id := range []string{proxyCmd.ID, removeCmd.ID} {
		if s, b := postAck(t, r.srv, r.code, `{"id":"`+id+`","ok":true}`); s != 404 || !strings.Contains(b, `"unknown_command"`) {
			t.Fatalf("late answer after the restart: %d %s", s, b)
		}
	}
	if on, _ := r.svc.ProxyAssignedToCode(r.agent, px.ID); on {
		t.Fatal("stored after the restart")
	}
	commandWait = 10 * time.Second
	r.assign(agent, r.code, r.agent, "tipsport-1", i64s(px.ID)) // released
}

// A proxy_check command carries the proxy as a mine entry has it (so an agent can check a proxy none of its windows
// uses), never its login.
func TestBotProxies_CheckCarriesTheProxy(t *testing.T) {
	r := newProxyRig(t)
	withLogin := r.create("home", "jan.novak", "s3cret-pw")
	expectBot(t, r.app, "POST")
	bare := r.create("bare", "", "")
	expectBot(t, r.app, "POST")
	agent := r.dialAgent(true, proxyProto)
	for _, c := range []struct {
		px       proxyView
		hasLogin bool
	}{{withLogin, true}, {bare, false}} {
		if s, b := r.appReq("POST", "/api/me/bot/proxies/"+i64s(c.px.ID)+"/check", ``); s != 202 {
			t.Fatalf("check %s: %d %s", c.px.Name, s, b)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, raw, err := agent.Read(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"jan", "s3cret", "username", "password", "secret"} {
			if strings.Contains(strings.ToLower(string(raw)), secret) {
				t.Fatalf("command leaks %q: %s", secret, raw)
			}
		}
		var m struct {
			Command struct {
				Action  string          `json:"action"`
				ProxyID json.RawMessage `json:"proxyId"`
				Proxy   json.RawMessage `json:"proxy"`
			} `json:"command"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		want := `{"id":` + i64s(c.px.ID) + `,"name":` + js(c.px.Name) + `,"type":"http","host":"10.8.0.2","port":3128,"hasLogin":` +
			strconv.FormatBool(c.hasLogin) + `,"updatedAt":` + i64s(c.px.UpdatedAt) + `}`
		if m.Command.Action != "proxy_check" || string(m.Command.ProxyID) != i64s(c.px.ID) || string(m.Command.Proxy) != want {
			t.Fatalf("command %s:\n got %s\nwant proxy %s", c.px.Name, raw, want)
		}
	}
}

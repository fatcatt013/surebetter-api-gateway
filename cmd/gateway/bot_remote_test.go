package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// ── rig ───────────────────────────────────────────────────────────────────────

type remoteRig struct {
	t      *testing.T
	srv    *httptest.Server
	svc    *accounts.Service
	bots   *botHub
	clk    *botClock
	token  string
	uid    int64
	code   string
	codeID int64
}

func newRemoteRig(t *testing.T) *remoteRig {
	t.Helper()
	srv, svc, bots := newBotServer(t)
	clk := &botClock{t: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)}
	bots.remote.now = clk.now
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	code, id := newBotCode(t, srv, token, "Home PC")
	return &remoteRig{t: t, srv: srv, svc: svc, bots: bots, clk: clk, token: token, uid: userIDOf(t, svc, token), code: code, codeID: id}
}

// tconn reads a socket in its own goroutine (a nhooyr Read whose context ends closes the socket).
type tconn struct {
	c    *websocket.Conn
	msgs chan wsMsg
	err  chan error
	ctl  bool // the test reads controlState messages itself; else next and nothing skip them
}

// isCtl: a controlState text (phase 2), which phase 1 tests do not look at.
func (tc *tconn) isCtl(m wsMsg) bool {
	return !tc.ctl && m.typ == websocket.MessageText && strings.HasPrefix(string(m.data), `{"type":"controlState"`)
}

type wsMsg struct {
	typ  websocket.MessageType
	data []byte
}

func newTConn(t *testing.T, c *websocket.Conn) *tconn {
	t.Helper()
	c.SetReadLimit(4 << 20)
	tc := &tconn{c: c, msgs: make(chan wsMsg, 8192), err: make(chan error, 1)}
	go func() {
		for {
			typ, data, err := c.Read(context.Background())
			if err != nil {
				tc.err <- err
				close(tc.msgs)
				return
			}
			tc.msgs <- wsMsg{typ, data}
		}
	}()
	t.Cleanup(func() { c.CloseNow() })
	return tc
}

// next is the next message other than a ping.
func (tc *tconn) next(t *testing.T, what string) wsMsg {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case m, ok := <-tc.msgs:
			if !ok {
				t.Fatalf("%s: socket closed: %v", what, <-tc.err)
			}
			if m.typ == websocket.MessageText && string(m.data) == `{"type":"ping"}` || tc.isCtl(m) {
				continue
			}
			return m
		case <-timer.C:
			t.Fatalf("%s: nothing within 5 s", what)
		}
	}
}

func (tc *tconn) text(t *testing.T, what string) map[string]any {
	t.Helper()
	m := tc.next(t, what)
	if m.typ != websocket.MessageText {
		t.Fatalf("%s: got a binary message of %d bytes, want text", what, len(m.data))
	}
	var v map[string]any
	if err := json.Unmarshal(m.data, &v); err != nil {
		t.Fatalf("%s: %s: %v", what, m.data, err)
	}
	return v
}

// state expects {"type":"viewState","window_id":window,"state":state[,"why":why]}.
func (tc *tconn) state(t *testing.T, window, state, why, what string) {
	t.Helper()
	v := tc.text(t, what)
	gotWhy, _ := v["why"].(string)
	if v["type"] != "viewState" || v["window_id"] != window || v["state"] != state || gotWhy != why {
		t.Fatalf("%s: %v, want viewState %s %s %s", what, v, window, state, why)
	}
}

func (tc *tconn) sharpError(t *testing.T, why, what string) {
	t.Helper()
	if v := tc.text(t, what); v["type"] != "sharpError" || v["why"] != why {
		t.Fatalf("%s: %v, want sharpError %s", what, v, why)
	}
}

// binary expects a frame or still message and returns its kind and header.
func (tc *tconn) binary(t *testing.T, what string) (byte, remoteHeader) {
	t.Helper()
	m := tc.next(t, what)
	if m.typ != websocket.MessageBinary {
		t.Fatalf("%s: got text %s, want binary", what, m.data)
	}
	kind, hdr, err := parseRemoteFrame(m.data)
	if err != nil {
		t.Fatalf("%s: the gateway passed on a bad message: %v", what, err)
	}
	return kind, hdr
}

// view expects the agent's {"type":"view"}.
func (tc *tconn) view(t *testing.T, window string, on bool, q, what string) {
	t.Helper()
	v := tc.text(t, what)
	gotQ, _ := v["q"].(string)
	if v["type"] != "view" || v["window_id"] != window || v["on"] != on || gotQ != q {
		t.Fatalf("%s: %v, want view %s on=%v q=%q", what, v, window, on, q)
	}
}

func (tc *tconn) nothing(t *testing.T, d time.Duration, what string) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case m, ok := <-tc.msgs:
			if !ok {
				t.Fatalf("%s: socket closed: %v", what, <-tc.err)
			}
			if m.typ == websocket.MessageText && string(m.data) == `{"type":"ping"}` || tc.isCtl(m) {
				continue
			}
			t.Fatalf("%s: got %d %.200s, want nothing", what, m.typ, m.data)
		case <-timer.C:
			return
		}
	}
}

// closedWith waits for the close (skipping messages) and checks its status.
func (tc *tconn) closedWith(t *testing.T, status websocket.StatusCode, what string) websocket.CloseError {
	t.Helper()
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-tc.msgs:
			if ok {
				continue
			}
			err := <-tc.err
			if got := websocket.CloseStatus(err); got != status {
				t.Fatalf("%s: close %d (%v), want %d", what, got, err, status)
			}
			var ce websocket.CloseError
			errors.As(err, &ce)
			return ce
		case <-timer.C:
			t.Fatalf("%s: not closed within 8 s", what)
		}
	}
}

func (tc *tconn) send(t *testing.T, typ websocket.MessageType, b []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tc.c.Write(ctx, typ, b); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func (tc *tconn) sendText(t *testing.T, s string) {
	t.Helper()
	tc.send(t, websocket.MessageText, []byte(s))
}

func (r *remoteRig) viewHeader(token string) http.Header {
	return http.Header{"Origin": {r.srv.URL}, "Cookie": {accounts.CookieName + "=" + token}, "X-Forwarded-Proto": {"https"}}
}

func viewPath(agent int64, window, q string) string {
	p := fmt.Sprintf("/ws/remote/view?agent=%d&window=%s", agent, window)
	if q != "" {
		p += "&q=" + q
	}
	return p
}

// openView opens a viewer of the rig's agent.
func (r *remoteRig) openView(window, q string) *tconn {
	r.t.Helper()
	conn, status, err := dial(r.t, r.srv, viewPath(r.codeID, window, q), r.viewHeader(r.token))
	if err != nil {
		r.t.Fatalf("view socket: %d %v", status, err)
	}
	return newTConn(r.t, conn)
}

// openAgent opens the agent's remote socket over https.
func (r *remoteRig) openAgent(code string) *tconn {
	r.t.Helper()
	conn, status, err := dial(r.t, r.srv, "/ws/remote/agent?ticket="+wsTicket(r.t, r.srv, code), http.Header{"X-Forwarded-Proto": {"https"}})
	if err != nil {
		r.t.Fatalf("remote agent socket: %d %v", status, err)
	}
	tc := newTConn(r.t, conn)
	r.waitAgent(code, true)
	return tc
}

// waitAgent waits until the code has (or has no) remote socket.
func (r *remoteRig) waitAgent(code string, on bool) {
	r.t.Helper()
	p, _, _ := r.svc.AuthenticateCode(code)
	deadline := time.Now().Add(3 * time.Second)
	for {
		r.bots.remote.mu.Lock()
		got := r.bots.remote.agents[p.CodeID] != nil
		r.bots.remote.mu.Unlock()
		if got == on {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("remote agent attached = %v, want %v", got, on)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// botOnline opens the agent's bot socket (secure or not) and posts a status of proto with windows.
func (r *remoteRig) botOnline(code string, proto int, secure bool, windows ...string) *websocket.Conn {
	r.t.Helper()
	hdr := http.Header{}
	if secure {
		hdr.Set("X-Forwarded-Proto", "https")
	}
	conn, status, err := dial(r.t, r.srv, "/ws?ticket="+wsTicket(r.t, r.srv, code)+"&feed=0&bot=1", hdr)
	if err != nil {
		r.t.Fatalf("bot socket: %d %v", status, err)
	}
	r.t.Cleanup(func() { conn.CloseNow() })
	r.postProto(code, proto, windows...)
	return conn
}

func (r *remoteRig) postProto(code string, proto int, windows ...string) {
	r.t.Helper()
	body := strings.Replace(p2Status("", windows...), `"proto":2`, fmt.Sprintf(`"proto":%d`, proto), 1)
	deadline := time.Now().Add(3 * time.Second)
	for {
		s, b := postStatus(r.t, r.srv, code, body)
		if s == 204 {
			return
		}
		if s != 409 || time.Now().After(deadline) {
			r.t.Fatalf("status: %d %s", s, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *remoteRig) viewerCount() int {
	n, _ := r.bots.remote.counts()
	return n
}

func (r *remoteRig) waitViewers(n int) {
	r.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for r.viewerCount() != n {
		if time.Now().After(deadline) {
			r.t.Fatalf("%d viewers, want %d", r.viewerCount(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// remoteMsg builds an agent binary message: kind, header length, header, a JPEG of jpegLen bytes (FF D8 …).
func remoteMsg(kind byte, hdr string, jpegLen int) []byte {
	b := []byte{kind, byte(len(hdr) >> 8), byte(len(hdr))}
	b = append(b, hdr...)
	jpeg := make([]byte, jpegLen)
	if jpegLen >= 2 {
		jpeg[0], jpeg[1] = 0xFF, 0xD8
	}
	return append(b, jpeg...)
}

func frameHdr(window string, seq int) string {
	return fmt.Sprintf(`{"window_id":%q,"seq":%d,"w":800,"h":600,"at":1765800000000,"zoom":0.5}`, window, seq)
}

func stillHdr(window string, seq int, req string) string {
	return fmt.Sprintf(`{"window_id":%q,"seq":%d,"w":1600,"h":1200,"at":1765800000000,"zoom":0.5,"req":%q}`, window, seq, req)
}

// paddedHeader is a valid frame header of exactly n bytes (an unknown "pad" field fills it).
func paddedHeader(window string, n int) string {
	head := fmt.Sprintf(`{"window_id":%q,"seq":1,"w":800,"h":600,"at":1765800000000,"zoom":0.5,"pad":"`, window)
	return head + strings.Repeat("x", n-len(head)-2) + `"}`
}

func viewStateJSON(window, state string) string {
	return fmt.Sprintf(`{"type":"viewState","window_id":%q,"state":%q,"host":"www.tipsport.cz","title":"Tipsport"}`, window, state)
}

// sharpReq expects the agent's {"type":"sharp"} and returns its req.
func (tc *tconn) sharpReq(t *testing.T, window, what string) string {
	t.Helper()
	v := tc.text(t, what)
	req, _ := v["req"].(string)
	if v["type"] != "sharp" || v["window_id"] != window || !remoteReqRe.MatchString(req) {
		t.Fatalf("%s: %v, want sharp for %s", what, v, window)
	}
	return req
}

// rawGet sends a plain GET (no upgrade) with hdr: the §2 refusals come before the upgrade.
func rawGet(t *testing.T, srv *httptest.Server, path string, hdr http.Header) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+path, nil)
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

var tip1 = win("tipsport", 1, "idle")

// ── parse ─────────────────────────────────────────────────────────────────────

func TestRemote_ParseFrame(t *testing.T) {
	kind, hdr, err := parseRemoteFrame(remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 3), 100))
	if err != nil || kind != remoteKindFrame || hdr.WindowID != "tipsport-2" || hdr.Seq != 3 || hdr.W != 800 || hdr.H != 600 || hdr.Zoom != 0.5 || hdr.Req != "" {
		t.Fatalf("good frame: %d %+v %v", kind, hdr, err)
	}
	kind, hdr, err = parseRemoteFrame(remoteMsg(remoteKindStill, stillHdr("tipsport-2", 4, "0a1b2c3d"), 100))
	if err != nil || kind != remoteKindStill || hdr.Req != "0a1b2c3d" {
		t.Fatalf("good still: %d %+v %v", kind, hdr, err)
	}
	// The size limits are the whole message's.
	head := remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 1), 2)
	if _, _, err := parseRemoteFrame(remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 1), remoteFrameMax-len(head)+2)); err != nil {
		t.Fatalf("a frame of exactly %d bytes: %v", remoteFrameMax, err)
	}
	stillHead := remoteMsg(remoteKindStill, stillHdr("tipsport-2", 1, "0a1b2c3d"), 2)
	if _, _, err := parseRemoteFrame(remoteMsg(remoteKindStill, stillHdr("tipsport-2", 1, "0a1b2c3d"), remoteStillMax-len(stillHead)+2)); err != nil {
		t.Fatalf("a still of exactly %d bytes: %v", remoteStillMax, err)
	}
	exact := paddedHeader("tipsport-2", 512)
	if len(exact) != 512 {
		t.Fatalf("exact header is %d bytes", len(exact))
	}
	if _, _, err := parseRemoteFrame(remoteMsg(remoteKindFrame, exact, 10)); err != nil {
		t.Fatalf("a 512-byte header: %v", err)
	}
	lenOver := remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 1), 10)
	lenOver[1], lenOver[2] = 0x01, 0x00 // 256: beyond the buffer's header + 2 JPEG bytes
	lenOver = lenOver[:3+60]
	bad := map[string][]byte{
		"empty":                {},
		"two bytes":            {0x01, 0x00},
		"kind 0":               remoteMsg(0x00, frameHdr("tipsport-2", 1), 10),
		"kind 3":               remoteMsg(0x03, frameHdr("tipsport-2", 1), 10),
		"frame over 512 KiB":   remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 1), remoteFrameMax-len(head)+3),
		"still over its limit": remoteMsg(remoteKindStill, stillHdr("tipsport-2", 1, "0a1b2c3d"), remoteStillMax-len(stillHead)+3),
		"header 0":             append([]byte{0x01, 0x00, 0x00}, 0xFF, 0xD8),
		"header past the end":  lenOver,
		"no JPEG":              remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 1), 0),
		"one JPEG byte":        append(remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 1), 0), 0xFF),
		"no FF D8":             append(remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 1), 0), 0x89, 0x50, 0x4E),
		"header not JSON":      remoteMsg(remoteKindFrame, `{"window_id":`, 10),
		"header an array":      remoteMsg(remoteKindFrame, `[1,2]`, 10),
		"header not UTF-8":     remoteMsg(remoteKindFrame, "{\"window_id\":\"\xff\"}", 10),
		"frame with req":       remoteMsg(remoteKindFrame, stillHdr("tipsport-2", 1, "0a1b2c3d"), 10),
		"still without req":    remoteMsg(remoteKindStill, frameHdr("tipsport-2", 1), 10),
		"still req uppercase":  remoteMsg(remoteKindStill, stillHdr("tipsport-2", 1, "0A1B2C3D"), 10),
		"still req short":      remoteMsg(remoteKindStill, stillHdr("tipsport-2", 1, "0a1b2c"), 10),
		"window bad":           remoteMsg(remoteKindFrame, frameHdr("Tipsport 2", 1), 10),
		"window long":          remoteMsg(remoteKindFrame, frameHdr(strings.Repeat("a", 41), 1), 10),
		"seq 0":                remoteMsg(remoteKindFrame, frameHdr("tipsport-2", 0), 10),
		"seq 1.5":              remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1.5,"w":800,"h":600,"at":1,"zoom":1}`, 10),
		"w 0":                  remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1,"w":0,"h":600,"at":1,"zoom":1}`, 10),
		"h 4097":               remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1,"w":800,"h":4097,"at":1,"zoom":1}`, 10),
		"zoom 0.2":             remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1,"w":800,"h":600,"at":1,"zoom":0.2}`, 10),
		"zoom 5.1":             remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1,"w":800,"h":600,"at":1,"zoom":5.1}`, 10),
		"at missing":           remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1,"w":800,"h":600,"zoom":1}`, 10),
		"zoom null":            remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1,"w":800,"h":600,"at":1,"zoom":null}`, 10),
		"w a string":           remoteMsg(remoteKindFrame, `{"window_id":"t-1","seq":1,"w":"800","h":600,"at":1,"zoom":1}`, 10),
	}
	h513 := paddedHeader("tipsport-2", 513)
	bad["header 513"] = remoteMsg(remoteKindFrame, h513, 10)
	if len(h513) != 513 {
		t.Fatalf("h513 is %d bytes", len(h513))
	}
	for name, b := range bad {
		if _, _, err := parseRemoteFrame(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// ── auth ──────────────────────────────────────────────────────────────────────

func TestRemote_ViewAuth(t *testing.T) {
	r := newRemoteRig(t)
	other := newUser(t, r.svc, "other@example.com", accounts.RoleUser)
	_, otherID := newBotCode(t, r.srv, other, "Other PC")
	admin := newUser(t, r.svc, "admin@example.com", accounts.RoleAdmin)
	good := viewPath(r.codeID, "tipsport-1", "normal")
	hdr := func(mod func(h http.Header)) http.Header {
		h := r.viewHeader(r.token)
		if mod != nil {
			mod(h)
		}
		return h
	}
	cases := []struct {
		name   string
		path   string
		hdr    http.Header
		status int
		err    string
	}{
		{"http without XFP", good, hdr(func(h http.Header) { h.Del("X-Forwarded-Proto") }), 403, "https_required"},
		{"no Origin", good, hdr(func(h http.Header) { h.Del("Origin") }), 403, "bad_origin"},
		{"foreign Origin", good, hdr(func(h http.Header) { h.Set("Origin", "https://evil.example") }), 403, "bad_origin"},
		{"a ticket", good + "&ticket=abc", hdr(nil), 403, "session_required"},
		{"an empty ticket", good + "&ticket=", hdr(nil), 403, "session_required"},
		{"a Bearer bot code", good, hdr(func(h http.Header) { h.Set("Authorization", "Bearer "+r.code) }), 403, "session_required"},
		{"no session", good, hdr(func(h http.Header) { h.Del("Cookie") }), 401, "unauthorized"},
		{"a stale session", good, hdr(func(h http.Header) { h.Set("Cookie", accounts.CookieName+"=nope") }), 401, "unauthorized"},
		{"agent 0", viewPath(0, "tipsport-1", ""), hdr(nil), 400, "bad_request"},
		{"agent text", "/ws/remote/view?agent=x&window=tipsport-1", hdr(nil), 400, "bad_request"},
		{"agent negative", "/ws/remote/view?agent=-1&window=tipsport-1", hdr(nil), 400, "bad_request"},
		{"agent plus", "/ws/remote/view?agent=%2B1&window=tipsport-1", hdr(nil), 400, "bad_request"},
		{"no window", fmt.Sprintf("/ws/remote/view?agent=%d", r.codeID), hdr(nil), 400, "bad_request"},
		{"window upper case", viewPath(r.codeID, "Tipsport-1", ""), hdr(nil), 400, "bad_request"},
		{"window too long", viewPath(r.codeID, strings.Repeat("a", 41), ""), hdr(nil), 400, "bad_request"},
		{"q high", viewPath(r.codeID, "tipsport-1", "high"), hdr(nil), 400, "bad_request"},
		{"q empty", viewPath(r.codeID, "tipsport-1", "") + "&q=", hdr(nil), 400, "bad_request"},
		{"another user's agent", viewPath(otherID, "tipsport-1", ""), hdr(nil), 404, "unknown_agent"},
		{"an admin opening another user's agent", viewPath(otherID, "tipsport-1", ""), r.viewHeader(admin), 404, "unknown_agent"},
		{"an unknown agent", viewPath(99999, "tipsport-1", ""), hdr(nil), 404, "unknown_agent"},
	}
	for _, c := range cases {
		s, b := rawGet(t, r.srv, c.path, c.hdr)
		if s != c.status || !strings.Contains(b, `"`+c.err+`"`) {
			t.Errorf("%s: %d %s, want %d %s", c.name, s, b, c.status, c.err)
		}
		if _, status, err := dial(t, r.srv, c.path, c.hdr); err == nil || status != c.status {
			t.Errorf("%s: dial %d %v, want %d", c.name, status, err, c.status)
		}
	}
	// The owner opens it (q absent means normal).
	v := r.openView("tipsport-1", "")
	v.state(t, "tipsport-1", "agent_offline", "", "owner's viewer")
	// A revoked code is not one of the user's agents.
	if s, b := request(t, r.srv, "DELETE", fmt.Sprintf("/api/me/extension-codes/%d", r.codeID), r.token, "", nil); s != 204 {
		t.Fatalf("revoke: %d %s", s, b)
	}
	if s, b := rawGet(t, r.srv, good, hdr(nil)); s != 404 || !strings.Contains(b, `"unknown_agent"`) {
		t.Errorf("revoked agent: %d %s", s, b)
	}
}

func TestRemote_AgentAuth(t *testing.T) {
	r := newRemoteRig(t)
	https := http.Header{"X-Forwarded-Proto": {"https"}}
	// Secure first: the ticket is not spent by a refused http request.
	tk := wsTicket(t, r.srv, r.code)
	if s, b := rawGet(t, r.srv, "/ws/remote/agent?ticket="+tk, nil); s != 403 || !strings.Contains(b, `"https_required"`) {
		t.Errorf("http: %d %s", s, b)
	}
	if _, status, err := dial(t, r.srv, "/ws/remote/agent?ticket="+tk, https); err != nil {
		t.Errorf("the same ticket over https: %d %v", status, err)
	}
	r.waitAgent(r.code, true)
	if s, b := rawGet(t, r.srv, "/ws/remote/agent", https); s != 401 {
		t.Errorf("no ticket: %d %s", s, b)
	}
	if s, b := rawGet(t, r.srv, "/ws/remote/agent?ticket="+tk, https); s != 401 {
		t.Errorf("a spent ticket: %d %s", s, b)
	}
	sess := http.Header{"X-Forwarded-Proto": {"https"}, "Cookie": {accounts.CookieName + "=" + r.token}, "Origin": {r.srv.URL}}
	if s, b := rawGet(t, r.srv, "/ws/remote/agent", sess); s != 401 {
		t.Errorf("a session cookie: %d %s", s, b)
	}
	bear := http.Header{"X-Forwarded-Proto": {"https"}, "Authorization": {"Bearer " + r.code}}
	if s, b := rawGet(t, r.srv, "/ws/remote/agent", bear); s != 401 {
		t.Errorf("a Bearer code without a ticket: %d %s", s, b)
	}
	ext := newCode(t, r.srv, r.token, "extension")
	if s, b := rawGet(t, r.srv, "/ws/remote/agent?ticket="+wsTicket(t, r.srv, ext), https); s != 403 || !strings.Contains(b, `"bot_code_required"`) {
		t.Errorf("an extension ticket: %d %s", s, b)
	}
	// A session's ticket is not a bot code either.
	st, body := request(t, r.srv, "POST", "/api/auth/ws-ticket", r.token, `{}`, nil)
	var stk struct{ Ticket string }
	if json.Unmarshal([]byte(body), &stk); st == 200 && stk.Ticket != "" {
		if s, b := rawGet(t, r.srv, "/ws/remote/agent?ticket="+stk.Ticket, https); s != 403 || !strings.Contains(b, `"bot_code_required"`) {
			t.Errorf("a session ticket: %d %s", s, b)
		}
	}
}

// ── in-band ───────────────────────────────────────────────────────────────────

func TestRemote_NoWindowRefused(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	v := r.openView("tipsport-9", "")
	v.state(t, "tipsport-9", "refused", "no_window", "window not in the status")
	v.closedWith(t, statusRemoteNoWindow, "no_window")
	if n := r.viewerCount(); n != 0 {
		t.Fatalf("a refused viewer was kept: %d", n)
	}
}

func TestRemote_ViewerCaps(t *testing.T) {
	r := newRemoteRig(t)
	var wins []string
	for i := 1; i <= 4; i++ {
		wins = append(wins, win("tipsport", i, "idle"))
	}
	r.botOnline(r.code, 15, true, wins...)
	for i := 0; i < 3; i++ {
		r.openView("tipsport-1", "").state(t, "tipsport-1", "agent_offline", "", "viewer of window 1")
	}
	fourth := r.openView("tipsport-1", "")
	fourth.state(t, "tipsport-1", "refused", "too_many_viewers", "4th viewer of one window")
	fourth.closedWith(t, statusRemoteTooMany, "4th viewer")
	for i := 0; i < 3; i++ {
		r.openView("tipsport-2", "").state(t, "tipsport-2", "agent_offline", "", "viewer of window 2")
	}
	for i := 0; i < 2; i++ {
		r.openView("tipsport-3", "").state(t, "tipsport-3", "agent_offline", "", "viewer of window 3")
	}
	ninth := r.openView("tipsport-4", "")
	ninth.state(t, "tipsport-4", "refused", "too_many_viewers", "the user's 9th viewer")
	ninth.closedWith(t, statusRemoteTooMany, "9th viewer")
	// The cap counts all the user's agents.
	code2, id2 := newBotCode(t, r.srv, r.token, "VPS")
	r.botOnline(code2, 15, true, tip1)
	conn, status, err := dial(t, r.srv, viewPath(id2, "tipsport-1", ""), r.viewHeader(r.token))
	if err != nil {
		t.Fatalf("second agent viewer: %d %v", status, err)
	}
	other := newTConn(t, conn)
	other.state(t, "tipsport-1", "refused", "too_many_viewers", "9th viewer on another agent")
	other.closedWith(t, statusRemoteTooMany, "9th viewer on another agent")
}

func TestRemote_StreamCap(t *testing.T) {
	r := newRemoteRig(t)
	var wins []string
	for i := 1; i <= 7; i++ {
		wins = append(wins, win("tipsport", i, "idle"))
	}
	r.botOnline(r.code, 15, true, wins...)
	agent := r.openAgent(r.code)
	for i := 1; i <= 6; i++ {
		w := fmt.Sprintf("tipsport-%d", i)
		r.openView(w, "low")
		agent.view(t, w, true, "low", "view on "+w)
	}
	seventh := r.openView("tipsport-7", "")
	seventh.state(t, "tipsport-7", "refused", "too_many_streams", "7th stream")
	seventh.closedWith(t, statusRemoteTooMany, "7th stream")
	agent.nothing(t, 200*time.Millisecond, "no view on for a refused stream")
}

func TestRemote_GatewayStates(t *testing.T) {
	t.Run("offline then live", func(t *testing.T) {
		r := newRemoteRig(t)
		v := r.openView("tipsport-1", "")
		v.state(t, "tipsport-1", "agent_offline", "", "no agent at all")
		agent := r.openAgent(r.code)
		agent.view(t, "tipsport-1", true, "normal", "view on at attach")
		agent.sendText(t, viewStateJSON("tipsport-1", "live"))
		got := v.text(t, "live")
		if got["state"] != "live" || got["host"] != "www.tipsport.cz" || got["title"] != "Tipsport" || got["window_id"] != "tipsport-1" {
			t.Fatalf("agent's state: %v", got)
		}
	})
	t.Run("old then offline", func(t *testing.T) {
		r := newRemoteRig(t)
		r.botOnline(r.code, 14, true, tip1)
		v := r.openView("tipsport-1", "")
		v.state(t, "tipsport-1", "agent_old", "", "protocol 14")
		r.postProto(r.code, 15, tip1) // updated: its remote socket is still connecting
		v.state(t, "tipsport-1", "agent_offline", "", "protocol 15")
		r.postProto(r.code, 15, tip1)
		v.nothing(t, 200*time.Millisecond, "the same state is not sent again")
	})
	t.Run("http", func(t *testing.T) {
		r := newRemoteRig(t)
		bot := r.botOnline(r.code, 15, false, tip1)
		v := r.openView("tipsport-1", "")
		v.state(t, "tipsport-1", "agent_http", "", "bot socket over http")
		bot.Close(websocket.StatusNormalClosure, "")
		v.state(t, "tipsport-1", "agent_offline", "", "bot socket gone")
	})
	t.Run("agent detaches", func(t *testing.T) {
		r := newRemoteRig(t)
		r.botOnline(r.code, 15, true, tip1)
		agent := r.openAgent(r.code)
		v := r.openView("tipsport-1", "")
		agent.view(t, "tipsport-1", true, "normal", "view on")
		agent.sendText(t, viewStateJSON("tipsport-1", "live"))
		v.state(t, "tipsport-1", "live", "", "live")
		agent.c.Close(websocket.StatusNormalClosure, "")
		v.state(t, "tipsport-1", "agent_offline", "", "agent socket closed")
	})
}

// ── fan-out ───────────────────────────────────────────────────────────────────

func TestRemote_FanOutAndQ(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	low := r.openView("tipsport-1", "low")
	agent.view(t, "tipsport-1", true, "low", "first viewer (low)")
	agent.sendText(t, viewStateJSON("tipsport-1", "live"))
	low.state(t, "tipsport-1", "live", "", "low viewer")
	normal := r.openView("tipsport-1", "normal")
	normal.state(t, "tipsport-1", "live", "", "normal viewer gets the cached state")
	agent.view(t, "tipsport-1", true, "normal", "low + normal = normal")
	normal2 := r.openView("tipsport-1", "normal")
	normal2.state(t, "tipsport-1", "live", "", "third viewer")
	agent.nothing(t, 200*time.Millisecond, "two normal viewers share one view on")
	normal2.c.Close(websocket.StatusNormalClosure, "")
	r.waitViewers(2)
	agent.nothing(t, 200*time.Millisecond, "a normal viewer is left")
	normal.c.Close(websocket.StatusNormalClosure, "")
	agent.view(t, "tipsport-1", true, "low", "the normal viewers left")
	low.sendText(t, `{"type":"q","q":"normal"}`)
	agent.view(t, "tipsport-1", true, "normal", "the viewer's q changed")
	low.sendText(t, `{"type":"q","q":"normal"}`)
	low.sendText(t, `{"type":"q","q":"ultra"}`)
	agent.nothing(t, 200*time.Millisecond, "no change, no view")
	low.c.Close(websocket.StatusNormalClosure, "")
	agent.view(t, "tipsport-1", false, "", "the last viewer left")
	r.waitViewers(0)
	_, streams := r.bots.remote.counts()
	if streams != 0 {
		t.Fatalf("%d streams left", streams)
	}
}

func TestRemote_LateJoinerGetsStateAndFrame(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	first := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on")
	agent.sendText(t, viewStateJSON("tipsport-1", "live"))
	first.state(t, "tipsport-1", "live", "", "first viewer")
	agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 7), 500))
	if k, h := first.binary(t, "frame"); k != remoteKindFrame || h.Seq != 7 {
		t.Fatalf("first viewer's frame: %d %+v", k, h)
	}
	agent.sendText(t, viewStateJSON("tipsport-1", "hidden"))
	first.state(t, "tipsport-1", "hidden", "", "hidden")
	late := r.openView("tipsport-1", "")
	late.state(t, "tipsport-1", "hidden", "", "late joiner's state")
	if k, h := late.binary(t, "late joiner's frame"); k != remoteKindFrame || h.Seq != 7 {
		t.Fatalf("late joiner's frame: %d %+v", k, h)
	}
	// The frame passes byte for byte.
	want := remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 8), 300)
	want[len(want)-1] = 0x42
	agent.send(t, websocket.MessageBinary, want)
	for _, v := range []*tconn{first, late} {
		if m := v.next(t, "frame 8"); !bytes.Equal(m.data, want) {
			t.Fatal("the frame was changed on the way")
		}
	}
	// The cache goes with the stream: view off, then a new viewer gets no old frame.
	first.c.Close(websocket.StatusNormalClosure, "")
	late.c.Close(websocket.StatusNormalClosure, "")
	agent.view(t, "tipsport-1", false, "", "view off")
	r.waitViewers(0)
	again := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on again")
	again.nothing(t, 200*time.Millisecond, "no cached state or frame after view off")
}

func TestRemote_AgentReconnectAndReplace(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	v := r.openView("tipsport-1", "low")
	v.state(t, "tipsport-1", "agent_offline", "", "before the agent")
	a1 := r.openAgent(r.code)
	a1.view(t, "tipsport-1", true, "low", "first socket")
	a1.sendText(t, viewStateJSON("tipsport-1", "live"))
	v.state(t, "tipsport-1", "live", "", "live")
	a2 := r.openAgent(r.code)
	r.waitAgent(r.code, true)
	a2.view(t, "tipsport-1", true, "low", "the newer socket gets view on")
	ce := a1.closedWith(t, websocket.StatusNormalClosure, "the older socket")
	if ce.Reason != remoteReplacedReason {
		t.Fatalf("replaced reason %q", ce.Reason)
	}
	v.nothing(t, 200*time.Millisecond, "a replaced socket's close changes nothing for the viewer")
	// A frame of the old socket is never routed (it is closed); the new one's is.
	a2.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 1), 10))
	if _, h := v.binary(t, "new socket's frame"); h.Seq != 1 {
		t.Fatalf("frame %+v", h)
	}
	a2.c.Close(websocket.StatusNormalClosure, "")
	v.state(t, "tipsport-1", "agent_offline", "", "agent gone")
	a3 := r.openAgent(r.code)
	a3.view(t, "tipsport-1", true, "low", "a reconnect re-sends view on")
}

// ── backpressure ──────────────────────────────────────────────────────────────

func TestRemote_BackpressureStalledViewer(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	// The stalled viewer: no reader at all.
	conn, status, err := dial(t, r.srv, viewPath(r.codeID, "tipsport-1", ""), r.viewHeader(r.token))
	if err != nil {
		t.Fatalf("stalled viewer: %d %v", status, err)
	}
	conn.SetReadLimit(4 << 20)
	t.Cleanup(func() { conn.CloseNow() })
	agent.view(t, "tipsport-1", true, "normal", "view on")
	r.waitViewers(1)
	r.bots.remote.mu.Lock()
	stalled := r.bots.remote.streams[streamKey{r.codeID, "tipsport-1"}].viewers[0]
	r.bots.remote.mu.Unlock()
	reader := r.openView("tipsport-1", "")
	r.waitViewers(2)

	// 500 frames of 120 kB: far more than the socket buffers hold, so the stalled viewer's writer blocks.
	const n, size = 500, 120_000
	for i := 1; i <= n; i++ {
		agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", i), size))
	}
	sent := time.Now()
	for {
		m := reader.next(t, "reader's frames")
		if m.typ != websocket.MessageBinary {
			continue
		}
		if _, h, _ := parseRemoteFrame(m.data); h.Seq == n {
			break
		}
	}
	if d := time.Since(sent); d > time.Second {
		t.Fatalf("the reading viewer got the newest frame after %v", d)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !stalled.writing.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the stalled viewer's writer is not blocked: the test cannot check the FIFO")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 64 messages wait in the stalled viewer's FIFO (63 states and the controlState that follows the first one); the
	// viewer stays.
	for i := 0; i < remoteQueueMax-1; i++ {
		st := "live"
		if i%2 == 1 {
			st = "hidden"
		}
		agent.sendText(t, viewStateJSON("tipsport-1", st))
	}
	for i := 0; i < remoteQueueMax-1; i++ {
		if m := reader.text(t, "reader's states"); m["type"] != "viewState" {
			t.Fatalf("reader got %v", m)
		}
	}
	r.bots.remote.mu.Lock()
	queued, closing := len(stalled.fifo), stalled.closing
	r.bots.remote.mu.Unlock()
	if queued != remoteQueueMax || closing {
		t.Fatalf("after 64 states: %d queued, closing %v; want 64 and open", queued, closing)
	}
	agent.sendText(t, viewStateJSON("tipsport-1", "live"))
	reader.state(t, "tipsport-1", "live", "", "65th state")
	r.bots.remote.mu.Lock()
	closing = stalled.closing
	r.bots.remote.mu.Unlock()
	if !closing {
		t.Fatal("the 65th state did not close the stalled viewer")
	}
	// It reads now: what was buffered, then the 4408 close.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for {
		_, _, err := conn.Read(ctx)
		if err != nil {
			if got := websocket.CloseStatus(err); got != statusRemoteOverflow {
				t.Fatalf("stalled viewer closed with %d (%v), want 4408", got, err)
			}
			break
		}
	}
	// The agent's socket and the reading viewer go on.
	agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", n+1), 10))
	for {
		if m := reader.next(t, "after the stall"); m.typ == websocket.MessageBinary {
			if _, h, _ := parseRemoteFrame(m.data); h.Seq == n+1 {
				break
			}
		}
	}
}

// ── limits ────────────────────────────────────────────────────────────────────

func TestRemote_BadAgentMessagesDropped(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	v := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on")
	head := len(remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 1), 0))
	stillHead := len(remoteMsg(remoteKindStill, stillHdr("tipsport-1", 1, "0a1b2c3d"), 0))
	h513 := paddedHeader("tipsport-1", 513)
	bad := [][]byte{
		remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 1), remoteFrameMax+1-head), // 524 289 bytes
		remoteMsg(remoteKindStill, stillHdr("tipsport-1", 2, "0a1b2c3d"), remoteStillMax+1-stillHead),
		remoteMsg(remoteKindFrame, h513, 10),
		remoteMsg(0x03, frameHdr("tipsport-1", 3), 10),
		append(remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 4), 0), 0x89, 0x50, 0x4E, 0x47),
		remoteMsg(remoteKindFrame, frameHdr("tipsport-9", 5), 10), // a window without viewers
	}
	if len(bad[0]) != 524_289 || len(h513) != 513 {
		t.Fatalf("sizes %d %d", len(bad[0]), len(h513))
	}
	before := r.bots.remote.dropped.Load()
	for _, b := range bad {
		agent.send(t, websocket.MessageBinary, b)
	}
	for _, s := range []string{
		`{"type":"viewState","window_id":"tipsport-1","state":"asleep"}`,
		`{"type":"viewState","window_id":"tipsport-1","state":"live","title":"` + strings.Repeat("é", 201) + `"}`,
		`{"type":"viewState","window_id":"tipsport-1","state":"error","why":"` + strings.Repeat("x", 201) + `"}`,
		`{"type":"viewState","window_id":"tipsport-1","state":"live","why":"` + strings.Repeat("x", 2100) + `"}`, // over 2 KiB
		`not json`,
	} {
		agent.sendText(t, s)
	}
	agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 9), 10))
	if k, h := v.binary(t, "the good frame after the bad ones"); k != remoteKindFrame || h.Seq != 9 {
		t.Fatalf("got %d %+v", k, h)
	}
	if got := r.bots.remote.dropped.Load() - before; got != int64(len(bad)+5) {
		t.Fatalf("dropped %d, want %d", got, len(bad)+5)
	}
	// A title of exactly 200 runes passes.
	agent.sendText(t, `{"type":"viewState","window_id":"tipsport-1","state":"live","title":"`+strings.Repeat("é", 200)+`"}`)
	v.state(t, "tipsport-1", "live", "", "200-rune title")
	// Unknown types are ignored.
	agent.sendText(t, `{"type":"controlState","window_id":"tipsport-1"}`)
	v.nothing(t, 200*time.Millisecond, "a reserved type")
}

// ── Sharp ─────────────────────────────────────────────────────────────────────

func TestRemote_Sharp(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	v1 := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on")
	v2 := r.openView("tipsport-1", "")
	agent.sendText(t, viewStateJSON("tipsport-1", "live"))
	v1.state(t, "tipsport-1", "live", "", "v1 live")
	v2.state(t, "tipsport-1", "live", "", "v2 live")

	// Routed to the requester only.
	v1.sendText(t, `{"type":"sharp"}`)
	req := agent.sharpReq(t, "tipsport-1", "first Sharp")
	v2.sendText(t, `{"type":"sharp"}`)
	v2.sharpError(t, "busy", "one Sharp in flight per window")
	agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindStill, stillHdr("tipsport-1", 3, req), 1000))
	if k, h := v1.binary(t, "v1's still"); k != remoteKindStill || h.Req != req {
		t.Fatalf("v1 got %d %+v", k, h)
	}
	v2.nothing(t, 200*time.Millisecond, "the other viewer gets no still")

	// The same still again (its req is no longer pending) and an unknown req are dropped.
	before := r.bots.remote.dropped.Load()
	agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindStill, stillHdr("tipsport-1", 4, req), 1000))
	agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindStill, stillHdr("tipsport-1", 5, "deadbeef"), 1000))
	agent.sendText(t, `{"type":"sharpError","window_id":"tipsport-1","req":"deadbeef","why":"failed"}`)
	v1.nothing(t, 200*time.Millisecond, "an unknown req")
	v2.nothing(t, 10*time.Millisecond, "an unknown req")
	if got := r.bots.remote.dropped.Load() - before; got != 3 {
		t.Fatalf("dropped %d, want 3", got)
	}

	// Too soon: ≤ 1 per 3 s per viewer.
	r.clk.advance(2 * time.Second)
	v1.sendText(t, `{"type":"sharp"}`)
	v1.sharpError(t, "too_soon", "2 s after the last")
	agent.nothing(t, 100*time.Millisecond, "no sharp for a too-soon request")

	// Not live.
	r.clk.advance(2 * time.Second)
	agent.sendText(t, viewStateJSON("tipsport-1", "hidden"))
	v1.state(t, "tipsport-1", "hidden", "", "hidden")
	v2.state(t, "tipsport-1", "hidden", "", "hidden")
	v1.sendText(t, `{"type":"sharp"}`)
	v1.sharpError(t, "not_live", "hidden")

	// The agent's own sharpError goes to the requester.
	agent.sendText(t, viewStateJSON("tipsport-1", "live"))
	v1.state(t, "tipsport-1", "live", "", "live")
	v2.state(t, "tipsport-1", "live", "", "live")
	v2.sendText(t, `{"type":"sharp"}`)
	req = agent.sharpReq(t, "tipsport-1", "v2's Sharp")
	agent.sendText(t, `{"type":"sharpError","window_id":"tipsport-1","req":"`+req+`","why":"too_large"}`)
	v2.sharpError(t, "too_large", "agent's sharpError")
	v1.nothing(t, 100*time.Millisecond, "not v1's")

	// Timeout after 15 s.
	r.clk.advance(4 * time.Second)
	v1.sendText(t, `{"type":"sharp"}`)
	agent.sharpReq(t, "tipsport-1", "v1's second Sharp")
	r.clk.advance(14 * time.Second)
	v1.nothing(t, 1500*time.Millisecond, "14 s: not yet")
	r.clk.advance(time.Second)
	v1.sharpError(t, "timeout", "15 s")

	// The agent gone: agent_offline.
	r.clk.advance(4 * time.Second)
	agent.c.Close(websocket.StatusNormalClosure, "")
	v1.state(t, "tipsport-1", "agent_offline", "", "agent gone")
	v1.sendText(t, `{"type":"sharp"}`)
	v1.sharpError(t, "agent_offline", "no agent")
}

// ── app messages, registry, metrics ───────────────────────────────────────────

func TestRemote_AppMessages(t *testing.T) {
	r := newRemoteRig(t)
	v := r.openView("tipsport-1", "")
	v.state(t, "tipsport-1", "agent_offline", "", "offline")
	v.sendText(t, `not json`)
	v.sendText(t, `{"type":"q","q":"`+strings.Repeat("x", 1100)+`"}`)
	v.send(t, websocket.MessageBinary, []byte{1, 2, 3})
	v.sendText(t, `{"type":"control"}`)
	v.sendText(t, `{"type":"sharp"}`)
	v.sharpError(t, "agent_offline", "malformed ones were dropped, the socket stays")
	for i := 0; i < 25; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := v.c.Write(ctx, websocket.MessageText, []byte(`{"type":"q","q":"low"}`))
		cancel()
		if err != nil {
			break // the gateway closed it
		}
	}
	v.closedWith(t, websocket.StatusPolicyViolation, "more than 20 messages in a second")
}

func TestRemote_RegistryCloses(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	v := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on")
	if s, b := request(t, r.srv, "DELETE", fmt.Sprintf("/api/me/extension-codes/%d", r.codeID), r.token, "", nil); s != 204 {
		t.Fatalf("revoke: %d %s", s, b)
	}
	agent.closedWith(t, websocket.StatusPolicyViolation, "a revoked code closes the agent socket")
	if s, _ := request(t, r.srv, "POST", "/api/auth/logout", r.token, `{}`, nil); s != 204 {
		t.Fatalf("logout: %d", s)
	}
	v.closedWith(t, websocket.StatusPolicyViolation, "logout closes the viewer")
	r.waitViewers(0)
}

func TestRemote_Metrics(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	v := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on")
	agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 1), 100))
	v.binary(t, "frame")
	_, body := rawGet(t, r.srv, "/metrics", nil)
	for _, want := range []string{"gateway_remote_viewers 1\n", "gateway_remote_streams 1\n", "gateway_remote_bytes_total ", "gateway_remote_dropped_total 0\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %q:\n%s", want, body)
		}
	}
}

// ── review fixes ──────────────────────────────────────────────────────────────

// silentAgent opens the agent's remote socket and never reads it: nhooyr answers a ping only while a reader runs, so
// this peer looks like a sleeping PC (the TCP stays up, nothing is answered).
func (r *remoteRig) silentAgent(code string) *websocket.Conn {
	r.t.Helper()
	conn, status, err := dial(r.t, r.srv, "/ws/remote/agent?ticket="+wsTicket(r.t, r.srv, code), http.Header{"X-Forwarded-Proto": {"https"}})
	if err != nil {
		r.t.Fatalf("remote agent socket: %d %v", status, err)
	}
	r.t.Cleanup(func() { conn.CloseNow() })
	r.waitAgent(code, true)
	return conn
}

func (r *remoteRig) fastPings() {
	r.bots.remote.pingEvery = 50 * time.Millisecond
	r.bots.remote.pingTimeout = 200 * time.Millisecond
}

func TestRemote_DeadAgentDetached(t *testing.T) {
	r := newRemoteRig(t)
	r.fastPings()
	r.botOnline(r.code, 15, true, tip1)
	v := r.openView("tipsport-1", "")
	v.state(t, "tipsport-1", "agent_offline", "", "before the agent")
	r.silentAgent(r.code)
	v.state(t, "tipsport-1", "agent_offline", "", "the silent agent is detached and the viewer told")
	r.waitAgent(r.code, false)
}

func TestRemote_DeadAgentAnswersPendingSharp(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	v := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on")
	agent.sendText(t, viewStateJSON("tipsport-1", "live"))
	v.state(t, "tipsport-1", "live", "", "live")
	v.sendText(t, `{"type":"sharp"}`)
	agent.sharpReq(t, "tipsport-1", "sharp")
	agent.c.Close(websocket.StatusGoingAway, "")
	v.sharpError(t, "agent_offline", "the agent closed with a Sharp pending")
}

func TestRemote_DeadViewerFreesItsSlot(t *testing.T) {
	r := newRemoteRig(t)
	r.fastPings()
	r.botOnline(r.code, 15, true, tip1)
	conn, status, err := dial(t, r.srv, viewPath(r.codeID, "tipsport-1", ""), r.viewHeader(r.token))
	if err != nil {
		t.Fatalf("view socket: %d %v", status, err)
	}
	t.Cleanup(func() { conn.CloseNow() }) // never read: no pong
	r.waitViewers(1)
	r.waitViewers(0)
}

func TestRemote_AgentReplacementAnswersPendingSharp(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	a1 := r.openAgent(r.code)
	v := r.openView("tipsport-1", "")
	a1.view(t, "tipsport-1", true, "normal", "view on")
	a1.sendText(t, viewStateJSON("tipsport-1", "live"))
	v.state(t, "tipsport-1", "live", "", "live")
	v.sendText(t, `{"type":"sharp"}`)
	a1.sharpReq(t, "tipsport-1", "sharp")
	a2 := r.openAgent(r.code)
	v.sharpError(t, "agent_offline", "a replacement answers the old socket's Sharp")
	a2.view(t, "tipsport-1", true, "normal", "view on to the new socket")
	a2.sendText(t, viewStateJSON("tipsport-1", "live"))
	v.state(t, "tipsport-1", "live", "", "live again")
	r.clk.advance(5 * time.Second)
	v.sendText(t, `{"type":"sharp"}`)
	a2.sharpReq(t, "tipsport-1", "no stale pending Sharp blocks a new one")
}

func TestRemote_RevokedCodeClosesViewers(t *testing.T) {
	r := newRemoteRig(t)
	r.bots.reg.codeRevoked = r.bots.alertsCodeRevoked // as main wires it
	r.botOnline(r.code, 15, true, tip1)
	v := r.openView("tipsport-1", "")
	v.state(t, "tipsport-1", "agent_offline", "", "before the agent")
	if s, b := request(t, r.srv, "DELETE", fmt.Sprintf("/api/me/extension-codes/%d", r.codeID), r.token, "", nil); s != 204 {
		t.Fatalf("revoke: %d %s", s, b)
	}
	v.closedWith(t, statusRemoteNoWindow, "a revoked code's viewer")
	r.waitViewers(0)
}

func TestRemote_HostValidated(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	v := r.openView("tipsport-1", "")
	agent.view(t, "tipsport-1", true, "normal", "view on")
	for host, keep := range map[string]bool{"www.tipsport.cz": true, "localhost:8080": true, "a b": false, "evil.com/x": false, "<b>": false, strings.Repeat("a", 254): false} {
		agent.sendText(t, fmt.Sprintf(`{"type":"viewState","window_id":"tipsport-1","state":"live","host":%q}`, host))
		got := v.text(t, "viewState")
		if got["state"] != "live" {
			t.Fatalf("host %q: the state must pass: %v", host, got)
		}
		if h, has := got["host"]; has != keep || (keep && h != host) {
			t.Fatalf("host %q: forwarded %v (kept=%v)", host, h, has)
		}
	}
}

func TestRemote_TwoUsersSameWindowIDIsolated(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	token2 := newUser(t, r.svc, "u2@example.com", accounts.RoleUser)
	code2, id2 := newBotCode(t, r.srv, token2, "Other PC")
	r.botOnline(code2, 15, true, tip1)
	a1 := r.openAgent(r.code)
	a2 := &tconn{}
	{
		conn, status, err := dial(t, r.srv, "/ws/remote/agent?ticket="+wsTicket(t, r.srv, code2), http.Header{"X-Forwarded-Proto": {"https"}})
		if err != nil {
			t.Fatalf("agent 2: %d %v", status, err)
		}
		a2 = newTConn(t, conn)
	}
	v1 := r.openView("tipsport-1", "")
	conn, status, err := dial(t, r.srv, viewPath(id2, "tipsport-1", ""), r.viewHeader(token2))
	if err != nil {
		t.Fatalf("view 2: %d %v", status, err)
	}
	v2 := newTConn(t, conn)
	a1.view(t, "tipsport-1", true, "normal", "agent 1 view on")
	a2.view(t, "tipsport-1", true, "normal", "agent 2 view on")
	a1.sendText(t, viewStateJSON("tipsport-1", "live"))
	a2.sendText(t, viewStateJSON("tipsport-1", "hidden"))
	v1.state(t, "tipsport-1", "live", "", "user 1 state")
	v2.state(t, "tipsport-1", "hidden", "", "user 2 state")
	a1.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 11), 10))
	a2.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", 22), 10))
	if _, h := v1.binary(t, "user 1 frame"); h.Seq != 11 {
		t.Fatalf("user 1 got %+v", h)
	}
	if _, h := v2.binary(t, "user 2 frame"); h.Seq != 22 {
		t.Fatalf("user 2 got %+v", h)
	}
	v1.nothing(t, 150*time.Millisecond, "user 1 gets nothing of user 2")
	v2.nothing(t, 150*time.Millisecond, "user 2 gets nothing of user 1")
	// Stills: only to the asker, from its own agent.
	a1.sendText(t, viewStateJSON("tipsport-1", "live"))
	v1.state(t, "tipsport-1", "live", "", "live again")
	v1.sendText(t, `{"type":"sharp"}`)
	req := a1.sharpReq(t, "tipsport-1", "agent 1 sharp")
	a2.send(t, websocket.MessageBinary, remoteMsg(remoteKindStill, stillHdr("tipsport-1", 3, req), 10))
	v1.nothing(t, 150*time.Millisecond, "agent 2's still with agent 1's req is not routed")
	a1.send(t, websocket.MessageBinary, remoteMsg(remoteKindStill, stillHdr("tipsport-1", 4, req), 10))
	if k, _ := v1.binary(t, "still"); k != remoteKindStill {
		t.Fatalf("kind %d", k)
	}
	v2.nothing(t, 150*time.Millisecond, "user 2 gets no still")
}

func TestRemote_MapsEmptyAfterChurn(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 15, true, tip1)
	agent := r.openAgent(r.code)
	var vs []*tconn
	for i := 0; i < 3; i++ {
		vs = append(vs, r.openView("tipsport-1", ""))
	}
	refused := r.openView("tipsport-1", "")
	refused.state(t, "tipsport-1", "refused", "too_many_viewers", "4th")
	refused.closedWith(t, statusRemoteTooMany, "4th")
	nowin := r.openView("tipsport-9", "")
	nowin.state(t, "tipsport-9", "refused", "no_window", "no window")
	nowin.closedWith(t, statusRemoteNoWindow, "no window")
	for range vs {
		agent.view(t, "tipsport-1", true, "normal", "view on")
		break
	}
	vs[0].c.Close(websocket.StatusNormalClosure, "")
	vs[1].c.CloseNow()
	vs[2].c.Close(websocket.StatusNormalClosure, "")
	r.waitViewers(0)
	agent.c.Close(websocket.StatusNormalClosure, "")
	r.waitAgent(r.code, false)
	deadline := time.Now().Add(3 * time.Second)
	for {
		r.bots.remote.mu.Lock()
		u, st, ag := len(r.bots.remote.users), len(r.bots.remote.streams), len(r.bots.remote.agents)
		r.bots.remote.mu.Unlock()
		if u == 0 && st == 0 && ag == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("users %d streams %d agents %d, want all empty", u, st, ag)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

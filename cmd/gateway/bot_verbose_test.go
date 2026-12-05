package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

func verbosePath(id int64) string { return fmt.Sprintf("/api/me/bot/agents/%d/verbose", id) }

// putVerbose sends PUT …/verbose {"minutes": n} and returns the status and the trimmed body.
func putVerbose(t *testing.T, srv *httptest.Server, token string, id int64, body string) (int, string) {
	t.Helper()
	s, b := request(t, srv, "PUT", verbosePath(id), token, body, nil)
	return s, strings.TrimSpace(b)
}

// p11Status is tipBetIdle at protocol 11.
var p11Status = strings.Replace(tipBetIdle, `"proto":2`, `"proto":11`, 1)

// fleetVerbose is the agent's verboseUntil in GET /api/me/bot/agents.
func fleetVerbose(t *testing.T, srv *httptest.Server, token string, id int64) int64 {
	t.Helper()
	s, b := request(t, srv, "GET", "/api/me/bot/agents", token, "", nil)
	var res struct {
		Agents []struct {
			ID           int64 `json:"id"`
			VerboseUntil int64 `json:"verboseUntil"`
		} `json:"agents"`
	}
	if s != 200 || json.Unmarshal([]byte(b), &res) != nil {
		t.Fatalf("agents: %d %s", s, b)
	}
	for _, a := range res.Agents {
		if a.ID == id {
			return a.VerboseUntil
		}
	}
	t.Fatalf("agent %d not listed: %s", id, b)
	return 0
}

func TestBotVerbose_PutFleetAndMessages(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	clk := fixClock(bots)
	now := clk.now().UnixMilli()
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	app := appSocket(t, srv, token)
	code, id := newBotCode(t, srv, token, "Home PC")
	oldCode, oldID := newBotCode(t, srv, token, "Old PC")
	_, neverID := newBotCode(t, srv, token, "Never connected")
	_, otherID := newBotCode(t, srv, newUser(t, svc, "o@example.com", accounts.RoleUser), "Other")
	bot := startAgentWith(t, srv, code, p11Status, app)
	if m := readJSON(t, bot); m["type"] != "verbose" || m["until"] != float64(0) {
		t.Fatalf("first protocol-11 status: %v, want verbose until 0", m)
	}
	old := startAgentWith(t, srv, oldCode, strings.Replace(tipBetIdle, `"proto":2`, `"proto":10`, 1), app)

	if got := fleetVerbose(t, srv, token, id); got != 0 {
		t.Fatalf("fleet before: %d", got)
	}
	want := now + 3*time.Hour.Milliseconds()
	if s, b := putVerbose(t, srv, token, id, `{"minutes":180}`); s != 200 || b != fmt.Sprintf(`{"verboseUntil":%d}`, want) {
		t.Fatalf("PUT 180: %d %s", s, b)
	}
	expectBot(t, app, "after the verbose PUT")
	if m := readJSON(t, bot); m["type"] != "verbose" || m["until"] != float64(want) {
		t.Fatalf("agent after PUT: %v", m)
	}
	if got := fleetVerbose(t, srv, token, id); got != want {
		t.Fatalf("fleet: %d, want %d", got, want)
	}
	// A protocol-10 agent's switch is stored, but it is never told.
	if s, b := putVerbose(t, srv, token, oldID, `{"minutes":60}`); s != 200 {
		t.Fatalf("PUT old: %d %s", s, b)
	}
	expectBot(t, app, "after the old agent's PUT")

	// The same status again sends nothing; a new socket's first protocol-11 status gets the switch again.
	if s, b := postStatus(t, srv, code, p11Status); s != 204 {
		t.Fatalf("status: %d %s", s, b)
	}
	bot2 := dialBot(t, srv, code)
	expectBot(t, app, "reconnect")
	if s, b := postStatus(t, srv, code, p11Status); s != 204 {
		t.Fatalf("status: %d %s", s, b)
	}
	expectBot(t, app, "the new socket's first status")
	if m := readJSON(t, bot2); m["type"] != "verbose" || m["until"] != float64(want) {
		t.Fatalf("new socket's first status: %v", m)
	}

	// Off: 0 everywhere.
	clk.advance(time.Minute)
	if s, b := putVerbose(t, srv, token, id, `{"minutes":0}`); s != 200 || b != `{"verboseUntil":0}` {
		t.Fatalf("PUT 0: %d %s", s, b)
	}
	expectBot(t, app, "after off")
	if m := readJSON(t, bot2); m["type"] != "verbose" || m["until"] != float64(0) {
		t.Fatalf("agent after off: %v", m)
	}
	if got := fleetVerbose(t, srv, token, id); got != 0 {
		t.Fatalf("fleet after off: %d", got)
	}
	// Past its end it reads as off without anything switching it.
	if s, _ := putVerbose(t, srv, token, id, `{"minutes":60}`); s != 200 {
		t.Fatal(s)
	}
	expectBot(t, app, "after on again")
	clk.advance(time.Hour)
	if got := fleetVerbose(t, srv, token, id); got != 0 {
		t.Fatalf("fleet past the end: %d", got)
	}

	for name, body := range map[string]string{
		"30 minutes": `{"minutes":30}`, "negative": `{"minutes":-60}`, "no minutes": `{}`, "null": `{"minutes":null}`,
		"a string": `{"minutes":"60"}`, "a fraction": `{"minutes":60.5}`, "not JSON": `{"minutes":`, "two values": `{"minutes":60}{}`,
	} {
		if s, b := putVerbose(t, srv, token, id, body); s != 400 || !strings.Contains(b, `"bad_verbose"`) {
			t.Errorf("%s: %d %s, want 400 bad_verbose", name, s, b)
		}
	}
	for _, path := range []int64{otherID, neverID} {
		if s, b := putVerbose(t, srv, token, path, `{"minutes":60}`); s != 404 || !strings.Contains(b, `"unknown_agent"`) {
			t.Errorf("agent %d: %d %s, want 404 unknown_agent", path, s, b)
		}
	}
	if s, b := request(t, srv, "PUT", verbosePath(id), "", `{"minutes":60}`, bearer(code)); s != 403 || !strings.Contains(b, `"session_required"`) {
		t.Fatalf("PUT with a bot code: %d %s", s, b)
	}
	if s, b := request(t, srv, "PUT", verbosePath(id), token, `{"minutes":60}`, map[string]string{"Origin": "http://evil.example"}); s != 403 ||
		!strings.Contains(b, `"bad_origin"`) {
		t.Fatalf("cross-site PUT: %d %s", s, b)
	}
	expectNoMessage(t, app, "app")
	expectNoMessage(t, old, "protocol-10 agent")
}

// A restarted gateway reads the switches back.
func TestBotVerbose_LoadedAtStart(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	clk := fixClock(bots)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	code, id := newBotCode(t, srv, token, "Home PC")
	if err := svc.TouchBotAgent(uid, id); err != nil {
		t.Fatal(err)
	}
	until := clk.now().Add(time.Hour).UnixMilli()
	if _, err := svc.SetBotAgentVerbose(uid, id, until); err != nil {
		t.Fatal(err)
	}
	app := appSocket(t, srv, token)
	bot := startAgentWith(t, srv, code, p11Status, app)
	if m := readJSON(t, bot); m["type"] != "verbose" || m["until"] != float64(until) {
		t.Fatalf("after a restart: %v", m)
	}
}

// verboseLine is a verbose log line JSON object.
func verboseLine(ts int64, level, step, msg, detail string) string {
	d := ""
	if detail != "" {
		d = `,"detail":` + detail
	}
	return fmt.Sprintf(`{"ts":%d,"level":%q,"step":%q,"msg":%q,"verbose":true%s}`, ts, level, step, msg, d)
}

// verboseEnv is a user with one agent (row, no socket) and the log test clock.
func verboseEnv(t *testing.T) (*httptest.Server, *accounts.Service, *botHub, *botClock, string, string, int64) {
	t.Helper()
	srv, svc, bots := newBotServer(t)
	clk := fixClock(bots)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	code, id := newBotCode(t, srv, token, "Home PC")
	if err := svc.TouchBotAgent(userIDOf(t, svc, token), id); err != nil {
		t.Fatal(err)
	}
	return srv, svc, bots, clk, token, code, id
}

// allMsgs is every stored line's msg, verbose included, oldest first.
func allMsgs(t *testing.T, svc *accounts.Service, token string) []string {
	t.Helper()
	lines, err := svc.QueryBotLogs(userIDOf(t, svc, token), accounts.BotLogFilter{Verbose: true, Ascending: true})
	if err != nil {
		t.Fatal(err)
	}
	return msgs(lines)
}

// Verbose lines are stored only while the agent's verbose is on, plus 60 s for lines in flight; ordinary lines of the
// same batch always.
func TestBotVerbose_PostOnlyWhileOnWithGrace(t *testing.T) {
	srv, svc, bots, clk, token, code, id := verboseEnv(t)
	post := func(msg string) {
		t.Helper()
		ts := clk.now().UnixMilli()
		body := `{"lines":[` + logLine(ts, "info", "", "", "agent", "ordinary "+msg) + "," + verboseLine(ts, "info", "snapshot", "verbose "+msg, "") + `]}`
		if s, b := postLogs(t, srv, code, body); s != 204 {
			t.Fatalf("post %s: %d %s", msg, s, b)
		}
	}
	post("off")
	if s, b := postLogs(t, srv, code, `{"lines":[`+verboseLine(clk.now().UnixMilli(), "info", "x", "alone", "")+`]}`); s != 204 {
		t.Fatalf("a batch of dropped verbose lines only: %d %s", s, b)
	}
	if _, b := putVerbose(t, srv, token, id, `{"minutes":60}`); !strings.Contains(b, "verboseUntil") {
		t.Fatal(b)
	}
	post("on")
	clk.advance(10 * time.Minute)
	putVerbose(t, srv, token, id, `{"minutes":0}`)
	clk.advance(59 * time.Second)
	post("grace after off")
	clk.advance(time.Second)
	post("past the grace after off")
	// A switch that ends by itself: the same grace after its end.
	putVerbose(t, srv, token, id, `{"minutes":60}`)
	clk.advance(time.Hour + 59*time.Second)
	post("grace after the end")
	clk.advance(time.Second)
	post("past the grace after the end")
	want := []string{"ordinary off", "ordinary on", "verbose on", "ordinary grace after off", "verbose grace after off",
		"ordinary past the grace after off", "ordinary grace after the end", "verbose grace after the end", "ordinary past the grace after the end"}
	if got := allMsgs(t, svc, token); !slices.Equal(got, want) {
		t.Fatalf("stored:\n%v\nwant\n%v", got, want)
	}
	_ = bots
}

// The cap: 3000 verbose lines per agent per rolling hour; past it they are dropped and one cap line is stored per hour.
func TestBotVerbose_CapPerRollingHour(t *testing.T) {
	v := newVerboseState()
	start := time.Date(2026, 12, 5, 12, 0, 0, 0, prague).UnixMilli()
	v.setLocked(1, 7, start+6*time.Hour.Milliseconds())
	v.setLocked(1, 8, start+6*time.Hour.Milliseconds())
	minute := time.Minute.Milliseconds()
	if k, c := v.accept(1, 7, 2000, start); k != 2000 || c != 0 {
		t.Fatalf("first 2000: %d %d", k, c)
	}
	if k, c := v.accept(1, 7, 1500, start+30*minute); k != 1000 || c != start+time.Hour.Milliseconds() {
		t.Fatalf("over the cap: %d accepted, cap until %d, want 1000 and %d", k, c, start+time.Hour.Milliseconds())
	}
	if k, c := v.accept(1, 7, 5, start+40*minute); k != 0 || c != 0 {
		t.Fatalf("still capped: %d %d, want 0 and no second cap line within the hour", k, c)
	}
	if k, c := v.accept(1, 8, 5, start+40*minute); k != 5 || c != 0 {
		t.Fatalf("another agent has its own cap: %d %d", k, c)
	}
	// An hour after the first 2000 they leave the window: 2000 free again.
	if k, c := v.accept(1, 7, 2500, start+60*minute); k != 2000 || c != 0 {
		t.Fatalf("an hour later: %d %d, want 2000, no cap line (one per hour)", k, c)
	}
	// A revoked code is forgotten: nothing of it is accepted or written any more.
	v.forgetCode(8)
	if k, _ := v.accept(1, 8, 5, start+41*minute); k != 0 || len(v.activeCodes(1, start)) != 1 {
		t.Fatalf("after forgetCode: %d accepted, active %v", k, v.activeCodes(1, start))
	}
	// Refunded lines free their places.
	v.refund(7, 10)
	if k, _ := v.accept(1, 7, 10, start+61*minute); k != 10 {
		t.Fatalf("after a refund of 10: %d", k)
	}
	// An hour after the last cap line, the next drop stores a new one: the lines of start+30 have left, those of
	// start+60 free the next place at start+120.
	if k, c := v.accept(1, 7, 1001, start+90*minute); k != 1000 || c != start+120*minute {
		t.Fatalf("a new hour's cap line: %d until %d, want 1000 and %d", k, c, start+120*minute)
	}
}

// Through the API: the lines past the cap are dropped and the cap line names the time a line is free again (Prague).
func TestBotVerbose_CapLine(t *testing.T) {
	srv, svc, bots, clk, token, code, id := verboseEnv(t)
	defer func(n int) { verboseCap = n }(verboseCap)
	verboseCap = 3
	putVerbose(t, srv, token, id, `{"minutes":60}`)
	ts := clk.now().UnixMilli()
	body := `{"lines":[` + verboseLine(ts, "info", "a", "v1", "") + "," + verboseLine(ts, "info", "a", "v2", "") + "," +
		logLine(ts, "info", "", "", "agent", "ordinary") + "," + verboseLine(ts, "info", "a", "v3", "") + "," + verboseLine(ts, "info", "a", "v4", "") + `]}`
	if s, b := postLogs(t, srv, code, body); s != 204 {
		t.Fatalf("post: %d %s", s, b)
	}
	clk.advance(time.Minute)
	if s, b := postLogs(t, srv, code, `{"lines":[`+verboseLine(clk.now().UnixMilli(), "info", "a", "v5", "")+`]}`); s != 204 {
		t.Fatalf("post: %d %s", s, b)
	}
	// logTestNow is 12:00 UTC = 13:00 Prague; the first lines leave the window at 14:00.
	want := []string{"v1", "v2", "ordinary", "v3", "verbose cap reached · lines dropped until 14:00"}
	if got := allMsgs(t, svc, token); !slices.Equal(got, want) {
		t.Fatalf("stored %v, want %v", got, want)
	}
	lines, _ := svc.QueryBotLogs(userIDOf(t, svc, token), accounts.BotLogFilter{Verbose: true})
	if l := lines[0]; l.Step != "verbose" || l.Level != "info" || !l.Verbose {
		t.Fatalf("cap line: %+v", l)
	}
	_ = bots
}

// A verbose line's detail is any JSON object, kept as sent; an ordinary line's keeps only the known keys.
func TestBotVerbose_Detail(t *testing.T) {
	srv, svc, _, clk, token, code, id := verboseEnv(t)
	putVerbose(t, srv, token, id, `{"minutes":60}`)
	ts := clk.now().UnixMilli()
	snap := `{"block":"active","human":{"activity":"mybets","since":1},"path":"/kurzy","ready":false,"reason":"login lost","shot":"a1b2c3d4e5f60718"}`
	body := `{"lines":[` + verboseLine(ts, "warn", "snapshot", "fortuna-1 snapshot", `{ "block" : "active", "human":{"activity":"mybets","since":1},"path":"/kurzy","ready":false,"reason":"login lost","shot":"a1b2c3d4e5f60718"}`) +
		"," + verboseLine(ts, "info", "snapshot", "empty", `{}`) +
		`,{"ts":` + fmt.Sprint(ts) + `,"level":"info","msg":"ordinary","detail":{"ordered":2.1,"block":"active"}}]}`
	if s, b := postLogs(t, srv, code, body); s != 204 {
		t.Fatalf("post: %d %s", s, b)
	}
	lines, _ := svc.QueryBotLogs(userIDOf(t, svc, token), accounts.BotLogFilter{Verbose: true, Ascending: true})
	if len(lines) != 3 || string(lines[0].Detail) != snap || lines[1].Detail != nil || string(lines[2].Detail) != `{"ordered":2.1}` {
		t.Fatalf("details: %+v", lines)
	}
	bad := map[string]string{
		"an array":       `[1]`,
		"a string":       `"x"`,
		"over 4000":      `{"x":"` + strings.Repeat("p", 4000) + `"}`,
		"a broken value": `{"x":}`,
	}
	for name, d := range bad {
		if s, b := postLogs(t, srv, code, `{"lines":[`+verboseLine(ts, "info", "s", "x", d)+`]}`); s != 400 || !strings.Contains(b, `"bad_logs"`) {
			t.Errorf("%s: %d %s, want 400 bad_logs", name, s, b)
		}
	}
	if s, b := postLogs(t, srv, code, `{"lines":[`+verboseLine(ts, "info", "s", "at 3990", `{"x":"`+strings.Repeat("p", 3990)+`"}`)+`]}`); s != 204 {
		t.Fatalf("a detail under 4000 bytes: %d %s", s, b)
	}
}

// GET /api/me/bot/logs and logs.txt leave verbose lines out unless ?verbose=1; each line says whether it is one.
func TestBotVerbose_GetAndText(t *testing.T) {
	srv, _, _, clk, token, code, id := verboseEnv(t)
	putVerbose(t, srv, token, id, `{"minutes":60}`)
	ts := clk.now().UnixMilli()
	body := `{"lines":[` + logLine(ts, "info", "", "", "agent", "ordinary") + "," + verboseLine(ts+1, "warn", "human", "verbose", "") + `]}`
	if s, b := postLogs(t, srv, code, body); s != 204 {
		t.Fatalf("post: %d %s", s, b)
	}
	if got := msgs(getLogs(t, srv, token, "")); !slices.Equal(got, []string{"ordinary"}) {
		t.Fatalf("default: %v", got)
	}
	if got := msgs(getLogs(t, srv, token, "?problems=1")); len(got) != 0 {
		t.Fatalf("problems: %v", got)
	}
	got := getLogs(t, srv, token, "?verbose=1")
	if !slices.Equal(msgs(got), []string{"verbose", "ordinary"}) || !got[0].Verbose || got[1].Verbose {
		t.Fatalf("verbose=1: %+v", got)
	}
	if got := msgs(getLogs(t, srv, token, "?verbose=1&problems=1")); !slices.Equal(got, []string{"verbose"}) {
		t.Fatalf("verbose problems: %v", got)
	}
	_, raw := request(t, srv, "GET", "/api/me/bot/logs", token, "", nil)
	if !strings.Contains(raw, `"verbose":false`) {
		t.Fatalf("the flag is in every line: %s", raw)
	}
	text := func(q string) string {
		req, _ := http.NewRequest("GET", srv.URL+"/api/me/bot/logs.txt"+q, nil)
		req.Header.Set("Cookie", accounts.CookieName+"="+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if s := text(""); strings.Count(s, "\n") != 1 || strings.Contains(s, "verbose") {
		t.Fatalf("logs.txt: %q", s)
	}
	if s := text("?verbose=1"); strings.Count(s, "\n") != 2 || !strings.Contains(s, "human  warn  verbose") {
		t.Fatalf("logs.txt?verbose=1: %q", s)
	}
}

// Verbose lines and verbose screenshots (<id>.v.jpg) are pruned after 48 h; ordinary ones keep 7 days.
func TestBotPrune_VerboseAfter48Hours(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	clk := &botClock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	bots.now = clk.now
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, token)
	_, codeID := newBotCode(t, srv, token, "Home PC")
	old := clk.now().Add(-verboseRetention - time.Minute)
	fresh := clk.now().Add(-verboseRetention + time.Minute)
	if err := svc.AddBotLogs(uid, codeID, []accounts.BotLogLine{
		{TS: old.UnixMilli(), Level: "info", Msg: "verbose old", Verbose: true},
		{TS: fresh.UnixMilli(), Level: "info", Msg: "verbose fresh", Verbose: true},
		{TS: old.UnixMilli(), Level: "info", Msg: "ordinary 2 days old"},
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(bots.shotsDir, fmt.Sprint(uid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, mtime := range map[string]time.Time{"aaaaaaaaaaaaaaaa.v.jpg": old, "bbbbbbbbbbbbbbbb.v.jpg": fresh, "cccccccccccccccc.jpg": old} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, jpeg(10), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	bots.prune()
	if got := allMsgs(t, svc, token); !slices.Equal(got, []string{"verbose fresh", "ordinary 2 days old"}) {
		t.Fatalf("logs after prune: %v", got)
	}
	left, _ := os.ReadDir(dir)
	names := []string{}
	for _, e := range left {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "bbbbbbbbbbbbbbbb.v.jpg,cccccccccccccccc.jpg" {
		t.Fatalf("screenshots after prune: %v", names)
	}
}

// ?verbose=1 stores the screenshot as a verbose one (<id>.v.jpg); it is fetched like any other.
func TestBotShots_VerboseUpload(t *testing.T) {
	srv, svc, bots := newBotServer(t)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)
	code := newCode(t, srv, token, "bot")
	img := jpeg(500)
	s, body := request(t, srv, "POST", "/api/me/bot/screenshots?verbose=1&window=fortuna-1", "", string(img), bearer(code))
	var res struct {
		ID string `json:"id"`
	}
	if json.Unmarshal([]byte(body), &res); s != 201 || len(res.ID) != 16 {
		t.Fatalf("upload: %d %s", s, body)
	}
	dir := filepath.Join(bots.shotsDir, fmt.Sprint(userIDOf(t, svc, token)))
	if _, err := os.Stat(filepath.Join(dir, res.ID+".v.jpg")); err != nil {
		t.Fatalf("verbose file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, res.ID+".jpg")); !os.IsNotExist(err) {
		t.Fatalf("an ordinary file too: %v", err)
	}
	if s, _, got := getShot(t, srv, token, res.ID); s != 200 || !bytes.Equal(got, img) {
		t.Fatalf("fetch: %d (%d bytes)", s, len(got))
	}
}

// autoVerbose is the user's verbose auto lines, oldest first.
func (e *autoEnv) autoVerbose() []accounts.BotLog {
	e.t.Helper()
	lines, err := e.svc.QueryBotLogs(e.userID, accounts.BotLogFilter{Verbose: true, Step: "auto", Ascending: true})
	if err != nil {
		e.t.Fatal(err)
	}
	return lines
}

// While the agent's verbose is on, each new skip-log line of stage 2 (skip, would_send, sent) is one verbose line for
// it; a repeat of the same arb life and reason writes none, and stage 1 only counts.
func TestBotVerbose_AutoLinesOncePerArbLife(t *testing.T) {
	e := newAutoEnv(t, "A")
	e.agent(tipFortIdle...)
	e.setAuto("log", strings.Replace(autoFilterJSON, `"profit_min":null`, `"profit_min":3`, 1), "", "")
	e.eval(e.arb2("tennis-live:before", "TOTAL_GAMES", 22.5))
	if s, b := putVerbose(t, e.srv, e.token, e.codeID, `{"minutes":60}`); s != 200 {
		t.Fatalf("PUT: %d %s", s, b)
	}
	a := e.arb2("tennis-live:aa", "TOTAL_GAMES", 22.5)
	e.eval(a)
	e.eval(a)
	low := e.arbOf("tennis-live:low", "T", 1, sl("tipsport", "OVER", 2.02), sl("fortuna", "UNDER", 2.02))
	e.eval(low) // stage 1: counted, no line
	e.controller(func(st *accounts.BotSettings) { st.Paused = true })
	b := e.arb2("tennis-live:bb", "TOTAL_GAMES", 22.5)
	e.eval(b)
	e.eval(b)
	a.FirstDetectedAt += 1000 // a new life of a: a new skip-log line
	e.eval(a)
	got := e.autoVerbose()
	want := []string{"Would send · tennis-live:aa:TOTAL_GAMES:22.5", "Bots paused · tennis-live:bb:TOTAL_GAMES:22.5",
		"Bots paused · tennis-live:aa:TOTAL_GAMES:22.5"}
	if !slices.Equal(msgs(got), want) {
		t.Fatalf("verbose auto lines %v, want %v", msgs(got), want)
	}
	l := got[1]
	var d autoVerboseDetail
	if json.Unmarshal(l.Detail, &d) != nil || d.Kind != "skip" || d.Reason != "bots_paused" || d.ArbKey != "tennis-live:bb:TOTAL_GAMES:22.5" ||
		d.Match != "Sinner – Alcaraz" || len(d.Legs) != 2 || l.Level != "info" || l.WindowID != "" || l.AgentID != e.codeID || !l.Verbose {
		t.Fatalf("line %+v detail %s", l, l.Detail)
	}
	// The skip log itself is unchanged: a counts 2 on its first line.
	for _, x := range e.lines() {
		if x.ArbKey == "tennis-live:aa:TOTAL_GAMES:22.5" && x.Kind == "would_send" && x.Count != 2 {
			t.Fatalf("skip log line %+v", x)
		}
	}
	// Off: nothing more.
	putVerbose(t, e.srv, e.token, e.codeID, `{"minutes":0}`)
	e.eval(e.arb2("tennis-live:cc", "TOTAL_GAMES", 22.5))
	if n := len(e.autoVerbose()); n != 3 {
		t.Fatalf("after off: %d lines", n)
	}
}

// Every 60 s the summary line: the minute's difference of the evaluation totals, distinct arbs, reasons by count.
func TestBotVerbose_AutoSummary(t *testing.T) {
	e := newAutoEnv(t, "A")
	e.agent(tipFortIdle...)
	e.setAuto("log", strings.Replace(autoFilterJSON, `"profit_min":null`, `"profit_min":3`, 1), "", "")
	low := e.arbOf("tennis-live:low", "T", 1, sl("tipsport", "OVER", 2.02), sl("fortuna", "UNDER", 2.02))
	e.eval(low) // before verbose: not in any summary
	putVerbose(t, e.srv, e.token, e.codeID, `{"minutes":60}`)
	e.bots.verboseTick() // the baseline
	a := e.arb2("tennis-live:aa", "TOTAL_GAMES", 22.5)
	three := e.arbOf("tennis-live:aa", "TOTAL_GAMES", 22.5, sl("tipsport", "A", 3.5), sl("fortuna", "B", 3.5), sl("betano", "C", 3.5))
	e.eval(a)
	e.eval(a)
	e.eval(low)
	e.eval(low)
	e.eval(low)
	e.eval(three)
	e.clk.advance(59 * time.Second)
	e.bots.verboseTick()
	if n := len(e.autoVerbose()); n != 1 { // the would_send line only
		t.Fatalf("before the minute: %d lines", n)
	}
	e.clk.advance(time.Second)
	e.bots.verboseTick()
	got := e.autoVerbose()
	if len(got) != 2 {
		t.Fatalf("lines %v", msgs(got))
	}
	s := got[1]
	if s.Msg != "auto · 2 arbs seen · 1 passed rules · 0 sent · 2 would send · 6 checks · skipped: profit_min 3, three_legs 1" ||
		s.Step != "auto" || s.Level != "info" || !s.Verbose || s.AgentID != e.codeID {
		t.Fatalf("summary %+v", s)
	}
	var d autoSummaryDelta
	if json.Unmarshal(s.Detail, &d) != nil || d.Arbs != 2 || d.PassedArbs != 1 || d.Checks != 6 || d.Passed != 2 || d.WouldSend != 2 ||
		d.Skipped["profit_min"] != 3 || d.Skipped["three_legs"] != 1 {
		t.Fatalf("detail %s", s.Detail)
	}
	// The next minute starts from there; clearing the skip log does not disturb it.
	e.bots.auto.clear(e.userID)
	e.eval(low)
	e.clk.advance(time.Minute)
	e.bots.verboseTick()
	if got := e.autoVerbose(); len(got) != 3 || got[2].Msg != "auto · 1 arbs seen · 0 passed rules · 0 sent · 1 checks · skipped: profit_min 1" {
		t.Fatalf("second summary %v", msgs(got))
	}
	// Off: no summary, and the state is forgotten.
	putVerbose(t, e.srv, e.token, e.codeID, `{"minutes":0}`)
	e.clk.advance(time.Minute)
	e.bots.verboseTick()
	if n := len(e.autoVerbose()); n != 3 || e.bots.verbose.summing.Load() != 0 {
		t.Fatalf("after off: %d lines, summing %d", n, e.bots.verbose.summing.Load())
	}
}

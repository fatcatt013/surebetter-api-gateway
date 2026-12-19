package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// newPlanServer is a gateway with accounts, bots and the arb hub, holding one prematch and one live arb.
func newPlanServer(t *testing.T) (*httptest.Server, *accounts.Service, *sql.DB, *connRegistry, *botHub, *Hub) {
	srv, svc, db, reg, bots, hub, _ := newPlanServerGate(t)
	return srv, svc, db, reg, bots, hub
}

// newPlanServerGate is newPlanServer that also returns the wsGate (for its test hooks).
func newPlanServerGate(t *testing.T) (*httptest.Server, *accounts.Service, *sql.DB, *connRegistry, *botHub, *Hub, *wsGate) {
	t.Helper()
	db, err := accounts.OpenDB(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := accounts.NewService(db, nil)
	reg := newConnRegistry()
	svc.SetConnections(reg)
	bots := newBotHub(reg, svc)
	bots.shotsDir = filepath.Join(t.TempDir(), "bot-screenshots")
	reg.access = svc.Entitlements
	reg.botsLost = bots.planPause
	cfg := Config{SnapshotCacheMs: 500, MaxClients: 20}
	hub := NewHub(cfg)
	hub.ApplyOpportunity(planPrematchArb)
	hub.ApplyOpportunity(planLiveArb)
	gate := &wsGate{acc: svc, reg: reg, required: true, bots: bots}
	srv := httptest.NewServer(newMux(hub, NewValueHub(cfg), nil, gate))
	t.Cleanup(srv.Close)
	return srv, svc, db, reg, bots, hub, gate
}

// setPlan ends userID's current subscription and, unless slug is "", starts a Free one without end on that plan.
func setPlan(t *testing.T, db *sql.DB, userID int64, slug string) {
	t.Helper()
	if _, err := db.Exec(`UPDATE subscriptions SET state = 'expired', ended_at = 1 WHERE user_id = ? AND ended_at IS NULL`, userID); err != nil {
		t.Fatal(err)
	}
	if slug == "" {
		return
	}
	res, err := db.Exec(`INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, updated_at)
		SELECT ?, id, 'free', 'admin_grant', 1, 1 FROM plans WHERE slug = ?`, userID, slug)
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("set plan %s: %v (%d rows)", slug, err, n)
	}
}

// addPlan creates a plan with the given entitlement keys (no prices: never sold, test only).
func addPlan(t *testing.T, db *sql.DB, slug string, keys ...string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO plans (slug, name, created_at, updated_at) VALUES (?, ?, 1, 1)`, slug, slug); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if _, err := db.Exec(`INSERT INTO plan_entitlements (plan_id, key) SELECT id, ? FROM plans WHERE slug = ?`, k, slug); err != nil {
			t.Fatal(err)
		}
	}
}

func readMsg(t *testing.T, conn *websocket.Conn) WSMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m WSMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not a message: %s", b)
	}
	return m
}

func dataKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not an object: %s", raw)
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// openFeed dials path with hdr and returns the socket and its snapshot's keys.
func openFeed(t *testing.T, srv *httptest.Server, path string, hdr http.Header) (*websocket.Conn, []string) {
	t.Helper()
	conn, status, err := dial(t, srv, path, hdr)
	if err != nil {
		t.Fatalf("%s: %d %v", path, status, err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	m := readMsg(t, conn)
	if m.Type != "snapshot" {
		t.Fatalf("%s: first message %s", path, m.Type)
	}
	return conn, dataKeys(t, m.Data)
}

func TestPlan_FeedFollowsThePlan(t *testing.T) {
	srv, svc, db, _, _, hub := newPlanServer(t)
	addPlan(t, db, "liveonly", "arbs_live")
	tokens := map[string]string{}
	for _, slug := range []string{"prematch", "liveonly", "pro", ""} {
		tok := newUser(t, svc, "u-"+slug+"@example.com", accounts.RoleUser)
		if slug != "pro" {
			setPlan(t, db, userIDOf(t, svc, tok), slug)
		}
		tokens[slug] = tok
	}
	pre, preKeys := openFeed(t, srv, "/ws", cookie(tokens["prematch"]))
	live, liveKeys := openFeed(t, srv, "/ws", cookie(tokens["liveonly"]))
	pro, proKeys := openFeed(t, srv, "/ws", cookie(tokens["pro"]))
	if !slices.Equal(preKeys, []string{prematchKey}) || !slices.Equal(liveKeys, []string{liveKey}) || len(proKeys) != 2 {
		t.Fatalf("snapshots: prematch %v, live %v, pro %v", preKeys, liveKeys, proKeys)
	}
	hub.BroadcastPatch([]PatchOp{hub.ApplyOpportunity(planPrematchArb), hub.ApplyOpportunity(planLiveArb)})
	if m := readMsg(t, pre); len(m.Ops) != 1 || m.Ops[0].Path != "/arb/"+prematchKey {
		t.Errorf("prematch patch: %+v", m.Ops)
	}
	if m := readMsg(t, live); len(m.Ops) != 1 || m.Ops[0].Path != "/arb/"+liveKey {
		t.Errorf("live patch: %+v", m.Ops)
	}
	if m := readMsg(t, pro); len(m.Ops) != 2 {
		t.Errorf("pro patch: %+v", m.Ops)
	}
	if s, b := request(t, srv, "GET", "/api/arb/snapshot", tokens["prematch"], "", nil); s != 200 || !slices.Equal(dataKeys(t, []byte(b)), []string{prematchKey}) {
		t.Errorf("prematch snapshot endpoint: %d %s", s, b)
	}

	// No plan: no feed, no value bets, no snapshots; the feed-off socket (state messages) still opens.
	none := tokens[""]
	for _, path := range []string{"/ws", "/ws/value"} {
		if _, status, err := dial(t, srv, path, cookie(none)); err == nil || status != http.StatusForbidden {
			t.Errorf("no plan %s: %d %v", path, status, err)
		}
	}
	for _, path := range []string{"/api/arb/snapshot", "/api/value/snapshot"} {
		if s, b := request(t, srv, "GET", path, none, "", nil); s != 403 || !strings.Contains(b, `"plan_required"`) {
			t.Errorf("no plan %s: %d %s", path, s, b)
		}
	}
	conn, status, err := dial(t, srv, "/ws?feed=0", cookie(none))
	if err != nil {
		t.Fatalf("no plan feed-off socket: %d %v", status, err)
	}
	conn.CloseNow()
	openFeed(t, srv, "/ws/value", cookie(tokens["prematch"])) // Prematch includes value bets
}

// An extension code's socket needs extension; the agent's own sockets need nothing (architecture note 7: the pause is
// the bot gate, the agent must stay able to report what it placed); a bot code on the arb feed needs an arb class like
// any feed socket.
func TestPlan_CodeSocketsNeedTheirEntitlement(t *testing.T) {
	srv, svc, db, _, bots, _ := newPlanServer(t)
	bots.loginsAllowHTTP = true
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	ext := newCode(t, srv, tok, "extension")
	bot := newCode(t, srv, tok, "bot")
	setPlan(t, db, uid, "live") // extension and both arb classes, no bots
	if _, keys := openFeed(t, srv, "/ws?ticket="+wsTicket(t, srv, ext), nil); len(keys) != 2 {
		t.Fatalf("extension feed on live: %v", keys)
	}
	if _, keys := openFeed(t, srv, "/ws?ticket="+wsTicket(t, srv, bot), nil); len(keys) != 2 {
		t.Fatalf("bot code's arb feed on live: %v", keys)
	}
	openAgentSockets := func(what string) {
		t.Helper()
		sock := dialBot(t, srv, bot)
		if s, b := postStatus(t, srv, bot, tipBetIdle); s != 200 {
			t.Fatalf("%s: agent status with its bot socket open: %d %s", what, s, b)
		}
		sock.Close(websocket.StatusNormalClosure, "")
		https := http.Header{"X-Forwarded-Proto": {"https"}}
		remote, status, err := dial(t, srv, "/ws/remote/agent?ticket="+wsTicket(t, srv, bot), https)
		if err != nil {
			t.Fatalf("%s: remote agent socket: %d %v", what, status, err)
		}
		remote.CloseNow()
	}
	openAgentSockets("live plan")

	setPlan(t, db, uid, "") // no plan at all: the agent's sockets still open, its arb feed does not
	openAgentSockets("no plan")
	if _, status, err := dial(t, srv, "/ws?ticket="+wsTicket(t, srv, bot), nil); err == nil || status != http.StatusForbidden {
		t.Errorf("bot code's arb feed without an arb class: %d %v", status, err)
	}
}

// The app's side of the remote view needs bots (architecture note 5), with the exact plan_required body.
func TestPlan_RemoteViewNeedsBots(t *testing.T) {
	srv, svc, db, _, bots, _ := newPlanServer(t)
	bots.loginsAllowHTTP = true
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	https := map[string]string{"X-Forwarded-Proto": "https"}
	path := "/ws/remote/view?agent=999&window=tipsport-1"
	if s, b := request(t, srv, "GET", path, tok, "", https); s != http.StatusNotFound {
		t.Fatalf("pro, an agent not theirs: %d %s (want past the plan check)", s, b)
	}
	setPlan(t, db, userIDOf(t, svc, tok), "live")
	if s, b := request(t, srv, "GET", path, tok, "", https); s != http.StatusForbidden || strings.TrimSpace(b) != `{"error":"plan_required"}` {
		t.Fatalf("remote view without bots: %d %q", s, b)
	}
}

func TestPlan_ChangeRecyclesTheFeedAndClosesWhatWasLost(t *testing.T) {
	srv, svc, db, reg, _, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	ext := newCode(t, srv, tok, "extension")
	feed, _ := openFeed(t, srv, "/ws", cookie(tok))
	value, _ := openFeed(t, srv, "/ws/value", cookie(tok))
	extFeed, _ := openFeed(t, srv, "/ws?ticket="+wsTicket(t, srv, ext), nil)
	stateOnly, _, err := dial(t, srv, "/ws?feed=0", cookie(tok))
	if err != nil {
		t.Fatal(err)
	}
	defer stateOnly.CloseNow()

	// A timed-out Read closes the connection (nhooyr), so "nothing was sent" is checked on sacrificial twins and the
	// sockets under test are only read for their close.
	feedTwin, _ := openFeed(t, srv, "/ws", cookie(tok))
	valueTwin, _ := openFeed(t, srv, "/ws/value", cookie(tok))

	setPlan(t, db, uid, "pro") // a new row, same entitlements: nothing closes
	reg.AccessChanged(uid)
	expectNoMessage(t, feedTwin, "feed socket after a change that kept everything")
	expectNoMessage(t, valueTwin, "value socket after a change that kept everything")
	valueTwin, _ = openFeed(t, srv, "/ws/value", cookie(tok)) // the reads above closed the first ones

	setPlan(t, db, uid, "prematch")
	reg.AccessChanged(uid)
	expectClosedBy(t, feed, statusPlanChanged, "feed socket losing live")
	expectClosedBy(t, extFeed, statusPlanChanged, "extension feed losing live")
	expectNoMessage(t, valueTwin, "value socket keeping value bets")
	feed, keys := openFeed(t, srv, "/ws", cookie(tok))
	if !slices.Equal(keys, []string{prematchKey}) {
		t.Fatalf("reopened feed: %v", keys)
	}

	setPlan(t, db, uid, "")
	reg.AccessChanged(uid)
	expectClosedBy(t, value, websocket.StatusPolicyViolation, "value socket losing value bets")
	expectClosedBy(t, feed, websocket.StatusPolicyViolation, "feed socket left with no arb class")
	expectNoMessage(t, stateOnly, "the state-only socket needs no plan")
}

// Losing bots pauses the user's bots (reason Plan ended) quietly: no {"type":"pause"} goes to the agent (what it runs
// finishes, owner 2026-12-18), and the agent's socket stays open: it keeps posting its status and events (architecture
// note 7). A second plan change without bots changes nothing.
func TestPlan_LosingBotsPausesAndTheBotSocketStaysOpen(t *testing.T) {
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	app := appSocket(t, srv, tok)
	code := newCode(t, srv, tok, "bot")
	bot := startBot(t, srv, code, app)

	setPlan(t, db, uid, "live") // arbs kept, bots lost
	reg.AccessChanged(uid)
	bots.mu.Lock()
	st, id := bots.settings[uid], bots.pauseIDs[uid]
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason || id != "" {
		t.Fatalf("settings: paused %v reason %q; pause id %q (want none: no pause was sent)", st.Paused, st.PausedReason, id)
	}

	reg.AccessChanged(uid) // again: already paused, the same pause
	bots.mu.Lock()
	st = bots.settings[uid]
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason {
		t.Fatalf("a second plan change: paused %v reason %q", st.Paused, st.PausedReason)
	}
	if s, b := postStatus(t, srv, code, tipBetIdle); s != 200 {
		t.Fatalf("agent status after the plan lost bots: %d %s (its bot socket must stay open)", s, b)
	}
	// Longer than the 2 s after which the first version closed the bot socket: nothing arrives, no close either.
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	if _, b, err := bot.Read(ctx); err == nil || websocket.CloseStatus(err) != -1 {
		t.Fatalf("bot socket after the plan lost bots: message %s, err %v (want it open and quiet)", b, err)
	}
}

// A user with a bot code is paused when the plan loses bots even with no agent connected; the agent's socket then
// opens without bots and gets no pause on its first protocol-2 status (a plan-end pause is quiet towards agents).
func TestPlan_LosingBotsPausesAnAgentThatIsNotConnected(t *testing.T) {
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	code := newCode(t, srv, tok, "bot")
	setPlan(t, db, uid, "live")
	reg.AccessChanged(uid)
	bots.mu.Lock()
	st := bots.settingsLocked(uid)
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason {
		t.Fatalf("no agent connected: paused %v reason %q", st.Paused, st.PausedReason)
	}
	if stored, err := svc.BotSettings(uid); err != nil || !stored.Paused || stored.PausedReason != planPauseReason {
		t.Fatalf("stored settings: %+v %v", stored, err)
	}

	bot := agentUpQuiet(t, srv, code, tipBetIdle) // the app hears nothing of it: no bots
	expectNoMessage(t, bot, "the agent's first status while plan-paused")
}

// A user without a bot code has no agent to stop: losing bots leaves their settings alone.
func TestPlan_LosingBotsWithoutABotCodeDoesNotPause(t *testing.T) {
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	newCode(t, srv, tok, "extension")
	setPlan(t, db, uid, "live")
	reg.AccessChanged(uid)
	bots.mu.Lock()
	st, id := bots.settingsLocked(uid), bots.pauseIDs[uid]
	bots.mu.Unlock()
	if st.Paused || id != "" {
		t.Fatalf("no bot code: paused %v id %q", st.Paused, id)
	}
}

// Settings unreadable: the pause is kept in memory (memPause) and a repeated planPause leaves it as it is.
func TestPlan_PlanPauseInMemoryIsNotRepeated(t *testing.T) {
	srv, svc, db, _, bots, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	newCode(t, srv, tok, "bot")
	db.Close() // every read fails from here on
	bots.planPause(uid)
	bots.mu.Lock()
	id, reason := bots.pauseIDs[uid], bots.memPause[uid]
	bots.mu.Unlock()
	if id != "" || reason != planPauseReason {
		t.Fatalf("first plan pause: id %q (want none), memPause %q", id, reason)
	}
	bots.planPause(uid)
	bots.mu.Lock()
	again, reason := bots.pauseIDs[uid], bots.memPause[uid]
	bots.mu.Unlock()
	if again != "" || reason != planPauseReason {
		t.Fatalf("a repeated plan pause: id %q, memPause %q", again, reason)
	}
}

// A failed entitlement read is retried (5 s, 30 s, 2 min in production), then given up.
func TestPlan_AccessChangedRetriesAFailedRead(t *testing.T) {
	var reads, lost atomic.Int32
	failures := int32(2)
	reg := newConnRegistry()
	reg.retry = []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond}
	reg.access = func(int64) (accounts.Entitlements, error) {
		if reads.Add(1) <= failures {
			return 0, errors.New("database is locked")
		}
		return accounts.EntArbsLive, nil
	}
	reg.botsLost = func(int64) { lost.Add(1) }
	reg.AccessChanged(7)
	waitFor(t, func() bool { return lost.Load() == 1 }, "botsLost after two failed reads")
	if n := reads.Load(); n != 3 {
		t.Fatalf("reads: %d, want 3", n)
	}

	reads.Store(0)
	lost.Store(0)
	failures = 100
	reg.AccessChanged(7)
	waitFor(t, func() bool { return reads.Load() == 4 }, "the first read and three retries")
	time.Sleep(50 * time.Millisecond)
	if n, l := reads.Load(), lost.Load(); n != 4 || l != 0 {
		t.Fatalf("after giving up: reads %d, botsLost %d", n, l)
	}
}

// waitFor polls cond for up to 3 s.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// A plan change between admit and registration runs AccessChanged before the socket is in the registry: the socket
// re-reads the plan after track and gets the same verdict AccessChanged would have given.
func TestPlan_ChangeBetweenAdmitAndTrackStillReachesTheSocket(t *testing.T) {
	srv, svc, db, reg, bots, _, gate := newPlanServerGate(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	botCode := newCode(t, srv, tok, "bot")
	changeOnce := func(slug string) { // the plan changes inside the window, once
		gate.afterAdmit = func() {
			gate.afterAdmit = nil
			setPlan(t, db, uid, slug)
			reg.AccessChanged(uid)
		}
	}
	open := func(path string, hdr http.Header) *websocket.Conn {
		conn, status, err := dial(t, srv, path, hdr)
		if err != nil {
			t.Fatalf("%s: %d %v", path, status, err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}

	changeOnce("prematch") // the feed socket was admitted for both classes
	expectClosedBy(t, open("/ws", cookie(tok)), statusPlanChanged, "feed socket whose classes changed in the window")

	setPlan(t, db, uid, "pro")
	changeOnce("") // no arb class at all
	expectClosedBy(t, open("/ws", cookie(tok)), websocket.StatusPolicyViolation, "feed socket whose plan ended in the window")

	setPlan(t, db, uid, "pro")
	changeOnce("prematch") // keeps arbs, loses nothing a value socket needs
	if m := readMsg(t, open("/ws/value", cookie(tok))); m.Type != "snapshot" {
		t.Fatalf("value socket kept its plan: first message %s", m.Type)
	}

	setPlan(t, db, uid, "pro")
	changeOnce("") // value_bets lost
	expectClosedBy(t, open("/ws/value", cookie(tok)), websocket.StatusPolicyViolation, "value socket that lost value bets in the window")

	setPlan(t, db, uid, "pro")
	extCode := newCode(t, srv, tok, "extension")
	changeOnce("") // extension lost between admit and track: the reason is the plan, not a sign-out
	extConn := open("/ws?ticket="+wsTicket(t, srv, extCode), nil)
	rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer rcancel()
	_, _, rerr := extConn.Read(rctx)
	if websocket.CloseStatus(rerr) != websocket.StatusPolicyViolation || !strings.Contains(rerr.Error(), "plan ended") {
		t.Fatalf("extension socket whose plan ended in the window: %v, want 1008 plan ended", rerr)
	}

	setPlan(t, db, uid, "pro")
	changeOnce("live") // bots lost: the bot socket stays open, the user is paused
	bot := open("/ws?ticket="+wsTicket(t, srv, botCode)+"&feed=0&bot=1", nil)
	var s int
	var b string
	waitFor(t, func() bool { s, b = postStatus(t, srv, botCode, tipBetIdle); return s != 409 }, "the bot socket attached")
	if s != 200 {
		t.Fatalf("agent status after bots were lost in the window: %d %s (its bot socket must stay open)", s, b)
	}
	expectNoMessage(t, bot, "the bot socket after its first protocol-2 status while plan-paused")
	bots.mu.Lock()
	st := bots.settings[uid]
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason {
		t.Fatalf("bots after the bot socket lost bots in the window: paused %v reason %q", st.Paused, st.PausedReason)
	}
}

// value_bets is checked on its own: a plan with both arb classes but no value bets still gets the arb feed and is
// refused on the value surfaces, with the exact plan_required body (not only the status).
func TestPlan_ArbsOnlyPlanIsRefusedOnValueSurfaces(t *testing.T) {
	srv, svc, db, _, _, _ := newPlanServer(t)
	addPlan(t, db, "arbsonly", "arbs_prematch", "arbs_live")
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	setPlan(t, db, userIDOf(t, svc, tok), "arbsonly")

	for _, path := range []string{"/ws/value", "/api/value/snapshot"} {
		if s, b := request(t, srv, "GET", path, tok, "", nil); s != http.StatusForbidden || strings.TrimSpace(b) != `{"error":"plan_required"}` {
			t.Errorf("arbs-only %s: %d %q", path, s, b)
		}
	}
	if _, status, err := dial(t, srv, "/ws/value", cookie(tok)); err == nil || status != http.StatusForbidden {
		t.Errorf("arbs-only value socket: %d %v", status, err)
	}
	if _, keys := openFeed(t, srv, "/ws", cookie(tok)); len(keys) != 2 {
		t.Errorf("arbs-only arb feed: %v", keys)
	}
	if s, b := request(t, srv, "GET", "/api/arb/snapshot", tok, "", nil); s != 200 || len(dataKeys(t, []byte(b))) != 2 {
		t.Errorf("arbs-only arb snapshot: %d %s", s, b)
	}
}

// The sweep re-asserts the pause of a user whose plan has no bots (a lost in-memory pause, a read that gave up), and
// leaves a Pro user alone.
func TestPlan_SweepReassertsTheBotPause(t *testing.T) {
	srv, svc, db, _, bots, _ := newPlanServer(t)
	lost := newUser(t, svc, "lost@example.com", accounts.RoleUser)
	pro := newUser(t, svc, "pro@example.com", accounts.RoleUser)
	lostID, proID := userIDOf(t, svc, lost), userIDOf(t, svc, pro)
	newCode(t, srv, lost, "bot")
	newCode(t, srv, pro, "bot")
	setPlan(t, db, lostID, "live") // the plan changed with no AccessChanged (as after a restart)
	svc.SweepOnce()
	bots.mu.Lock()
	st, id := bots.settingsLocked(lostID), bots.pauseIDs[lostID]
	proPaused := bots.settingsLocked(proID).Paused
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason || id != "" {
		t.Fatalf("lost: paused %v reason %q id %q", st.Paused, st.PausedReason, id)
	}
	if proPaused {
		t.Fatal("a Pro user was paused")
	}
	svc.SweepOnce() // idempotent
	bots.mu.Lock()
	again, st := bots.pauseIDs[lostID], bots.settingsLocked(lostID)
	bots.mu.Unlock()
	if again != "" || !st.Paused || st.PausedReason != planPauseReason {
		t.Fatalf("second sweep: id %q paused %v reason %q", again, st.Paused, st.PausedReason)
	}
}

func TestPlan_HTTPSurfacesNeedTheirEntitlement(t *testing.T) {
	srv, svc, db, _, bots, _ := newPlanServer(t)
	bots.loginsAllowHTTP = true
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	bot := newCode(t, srv, tok, "bot")
	ext := newCode(t, srv, tok, "extension")
	for _, path := range []string{"/api/stats/arbs", "/api/me/bot", "/api/me/bot/settings", "/api/me/telegram"} {
		if s, b := request(t, srv, "GET", path, tok, "", nil); s != 200 {
			t.Errorf("pro %s: %d %s", path, s, b)
		}
	}
	// A session with bots: unchanged (a resume and an order reach their handlers, whatever those answer).
	if s, b := request(t, srv, "POST", "/api/me/bot/orders", tok, `{}`, nil); s == 403 && strings.Contains(b, "plan_required") {
		t.Errorf("pro order: %d %s", s, b)
	}
	setPlan(t, db, uid, "prematch") // telegram alerts, no bots, no statistics
	for path, want := range map[string]int{"/api/stats/arbs": 403, "/api/stats/arbs.csv": 403, "/api/me/bot": 403,
		"/api/me/bot/settings": 403, "/api/me/bot/orders": 403, "/api/me/bot/agents": 403, "/api/me/telegram": 200} {
		s, b := request(t, srv, "GET", path, tok, "", nil)
		if s != want || (want == 403 && !strings.Contains(b, `"plan_required"`)) {
			t.Errorf("prematch %s: %d %s, want %d", path, s, b, want)
		}
	}
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/api/me/bot/settings", `{}`}, {"POST", "/api/me/bot/orders", `{}`},
		{"POST", "/api/me/bot/auto/resume", `{}`}, {"PUT", "/api/me/bot/auto", `{}`},
	} {
		if s, b := request(t, srv, c.method, c.path, tok, c.body, nil); s != 403 || !strings.Contains(b, `"plan_required"`) {
			t.Errorf("session without bots %s %s: %d %s", c.method, c.path, s, b)
		}
	}
	// An extension code is not the agent: it needs bots too.
	if s, b := request(t, srv, "GET", "/api/me/bot", "", "", bearer(ext)); s != 403 || !strings.Contains(b, `"plan_required"`) {
		t.Errorf("extension code without bots: %d %s", s, b)
	}
	if s, _ := request(t, srv, "GET", "/api/me/bot", "", "", nil); s != 401 {
		t.Errorf("anonymous /api/me/bot: %d", s)
	}
	// The agent (bot code) keeps reporting without bots: never refused for the plan.
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/me/bot/status", `{"books":[]}`}, {"POST", "/api/me/bot/events", `{}`},
		{"POST", "/api/me/bot/results", `{}`}, {"GET", "/api/me/bot/results/open", ""},
		{"POST", "/api/me/bot/logs", `{}`}, {"GET", "/api/me/bot/routine", ""},
		{"GET", "/api/me/bot/orders/x/late-cashout?leg=0", ""}, {"GET", "/api/me/bot/proxies/mine", ""},
	} {
		s, b := request(t, srv, c.method, c.path, "", c.body, bearer(bot))
		if s == 401 || (s == 403 && strings.Contains(b, "plan_required")) {
			t.Errorf("agent %s %s without bots: %d %s", c.method, c.path, s, b)
		}
	}
	// The IP check pages are public.
	if s, b := request(t, srv, "GET", "/api/ipcheck/nope/result", "", "", nil); s == 403 && strings.Contains(b, "plan_required") {
		t.Errorf("ipcheck gated: %d %s", s, b)
	}
	https := func(h http.Header) http.Header {
		h.Set("X-Forwarded-Proto", "https")
		h.Set("Origin", srv.URL)
		return h
	}
	if _, status, err := dial(t, srv, "/ws/remote/view?agent=1&window=tipsport-1", https(cookie(tok))); err == nil || status != http.StatusForbidden {
		t.Errorf("remote view without bots: %d %v", status, err)
	}
	setPlan(t, db, uid, "")
	if s, _ := request(t, srv, "GET", "/api/me/telegram", tok, "", nil); s != 403 {
		t.Errorf("no plan /api/me/telegram: %d", s)
	}
}

// A plan-end pause lets what runs at the agent finish (owner 2026-12-18): the user is paused as by any pause (the
// waiting order ends stopped · Paused, a new order is refused with bots_paused), but no {"type":"pause"} reaches the
// agent, neither at the pause nor on a reconnecting socket's first status, also after the settings are read again as
// after a gateway restart. A manual pause later is today's pause: sent, and re-sent with the same id.
func TestPlan_PlanPauseIsQuietTowardsAgents(t *testing.T) {
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	addPlan(t, db, "arbsonly", "arbs_prematch", "arbs_live") // the app's feed socket keeps its classes
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	app := appSocket(t, srv, tok)
	code := newCode(t, srv, tok, "bot")
	withBoot := p2Status(bootA, win("tipsport", 1, "idle"), win("betano", 1, "idle"))
	bot := startAgentWith(t, srv, code, withBoot, app)
	running := placeOrder(t, srv, tok, "arb-1", bot, app)
	waiting := postOrderOK(t, srv, tok, tipBetOrder("arb-2"))
	expectEvent(t, app, waiting.OrderID, "waiting", "")
	expectBot(t, app, "on the waiting order")
	// quiet checks that the agent's socket gets nothing; the timed-out read closes it, so the agent is gone after.
	quiet := func(what string) {
		t.Helper()
		expectNoMessage(t, bot, what)
	}

	setPlan(t, db, uid, "arbsonly") // bots lost
	reg.AccessChanged(uid)
	quiet("the agent at a plan-end pause")
	bots.mu.Lock() // GET /api/me/bot needs bots: read the hub
	st, id, nRunning := bots.settingsLocked(uid), bots.pauseIDs[uid], len(bots.ordersLocked(uid, orderRunning))
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason || id != "" || nRunning != 1 {
		t.Fatalf("after the plan pause: paused %v reason %q id %q running %d", st.Paused, st.PausedReason, id, nRunning)
	}
	if stored, err := svc.BotSettings(uid); err != nil || !stored.Paused || stored.PausedReason != planPauseReason {
		t.Fatalf("stored settings: %+v %v", stored, err)
	}

	// A reconnecting agent (the same process, its order still running) gets no pause on its first status.
	bot = agentUpQuiet(t, srv, code, withBoot)
	quiet("a reconnecting agent while plan-paused")
	// The running order finishes and reports.
	if s, b := postEvent(t, srv, code, `{"order_id":"`+running.OrderID+`","event":"stopped","reason":"odds dropped"}`); s != 204 {
		t.Fatalf("final event while plan-paused: %d %s", s, b)
	}

	// As after a gateway restart: the settings and pause ids are read again from the database.
	bots.mu.Lock()
	delete(bots.settings, uid)
	delete(bots.pauseIDs, uid)
	bots.mu.Unlock()
	bot = agentUpQuiet(t, srv, code, withBoot)
	quiet("a reconnecting agent while plan-paused, after a restart")

	// The plan includes bots again, the user is still paused: app orders are refused.
	setPlan(t, db, uid, "pro")
	reg.AccessChanged(uid)
	if s, b := postOrder(t, srv, tok, tipBetOrder("arb-3")); s != 409 || !strings.Contains(b, `"bots_paused"`) {
		t.Fatalf("order while plan-paused: %d %s", s, b)
	}
	// A manual pause over the plan-end pause is today's pause: sent, and re-sent with the same id.
	bot = agentUpQuiet(t, srv, code, withBoot)
	if s, b := putSettings(t, srv, tok, `{"paused":true}`); s != 200 || !strings.Contains(b, `"pausedReason":"Paused"`) {
		t.Fatalf("manual pause while plan-paused: %d %s", s, b)
	}
	m := readJSON(t, bot)
	id, _ = m["id"].(string)
	if m["type"] != "pause" || len(id) != 16 {
		t.Fatalf("agent got %v, want a pause with an id", m)
	}
	bot.Close(websocket.StatusNormalClosure, "")
	bot = dialBot(t, srv, code) // the app's notices of the pause are unread: wait for the socket by its status
	var s int
	var b string
	waitFor(t, func() bool { s, b = postStatus(t, srv, code, withBoot); return s != 409 }, "the bot socket attached")
	if s != 200 {
		t.Fatalf("status: %d %s", s, b)
	}
	if m := readJSON(t, bot); m["type"] != "pause" || m["id"] != id {
		t.Fatalf("re-sent pause %v, want id %s", m, id)
	}
}

// The bot relays ({"type":"bot"}, botEvent, alert) reach only the user's app sockets whose account has bots (owner
// 2026-12-18: no bots, nothing bot-related).
func TestPlan_BotRelaysNeedBots(t *testing.T) {
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	proTok := newUser(t, svc, "pro@example.com", accounts.RoleUser)
	noTok := newUser(t, svc, "no@example.com", accounts.RoleUser)
	setPlan(t, db, userIDOf(t, svc, noTok), "prematch")
	pro, _, err := dial(t, srv, "/ws?feed=0", cookie(proTok))
	if err != nil {
		t.Fatal(err)
	}
	defer pro.CloseNow()
	no, _, err := dial(t, srv, "/ws?feed=0", cookie(noTok))
	if err != nil {
		t.Fatal(err)
	}
	defer no.CloseNow()
	for _, p := range []string{`{"type":"botEvent","order_id":"o","event":"sent"}`, `{"type":"alert","alert":{"id":1}}`} {
		reg.sendUser(userIDOf(t, svc, proTok), []byte(p))
		reg.sendUser(userIDOf(t, svc, noTok), []byte(p))
		if m := readMsg(t, pro); m.Type == "" {
			t.Fatalf("pro got %+v", m)
		}
	}
	bots.changed(userIDOf(t, svc, proTok))
	bots.changed(userIDOf(t, svc, noTok))
	if m := readMsg(t, pro); m.Type != "bot" {
		t.Fatalf("pro got %+v", m)
	}
	expectNoMessage(t, no, "a socket without bots")
}

// A socket's entitlements follow the plan: bots lost stops the relays, bots granted again resumes them.
func TestPlan_BotRelaysFollowAPlanChange(t *testing.T) {
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	conn, _, err := dial(t, srv, "/ws?feed=0", cookie(tok))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	setPlan(t, db, uid, "prematch")
	reg.AccessChanged(uid)
	bots.changed(uid)
	setPlan(t, db, uid, "pro")
	reg.AccessChanged(uid)
	bots.changed(uid)
	if m := readMsg(t, conn); m.Type != "bot" { // only the second one
		t.Fatalf("got %+v", m)
	}
	expectNoMessage(t, conn, "a second relay")
}

// agentUpQuiet connects code's agent and posts its status without reading the app: for a user whose plan has no bots
// the app's sockets are told nothing. It waits until the status is taken (the socket attached).
func agentUpQuiet(t *testing.T, srv *httptest.Server, code, status string) *websocket.Conn {
	t.Helper()
	bot := dialBot(t, srv, code)
	waitFor(t, func() bool { s, _ := postStatus(t, srv, code, status); return s == 200 }, "the bot socket attached")
	return bot
}

// An extension code whose plan lost extension is answered 403 plan_required everywhere, also its ticket at /ws, so the
// extension keeps the code and shows Plan ended (roadmap Phase 3); an unknown code stays 401.
func TestPlan_ExtensionCodeWithoutExtensionIs403(t *testing.T) {
	srv, svc, db, _, _, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	ext := newCode(t, srv, tok, "extension")
	ticket := wsTicket(t, srv, ext) // issued while the plan still had extension
	setPlan(t, db, uid, "")
	for _, path := range []string{"/api/auth/me", "/api/me/state"} {
		if s, b := request(t, srv, "GET", path, "", "", bearer(ext)); s != http.StatusForbidden || !strings.Contains(b, `"plan_required"`) {
			t.Fatalf("%s: %d %s", path, s, b)
		}
	}
	if s, b := request(t, srv, "POST", "/api/auth/ws-ticket", "", `{}`, bearer(ext)); s != http.StatusForbidden || !strings.Contains(b, `"plan_required"`) {
		t.Fatalf("ws-ticket: %d %s", s, b)
	}
	if _, status, err := dial(t, srv, "/ws?ticket="+ticket, nil); err == nil || status != http.StatusForbidden {
		t.Fatalf("/ws with the earlier ticket: %d %v", status, err)
	}
	if s, _ := request(t, srv, "GET", "/api/auth/me", "", "", bearer("SBX-AAAA-BBBB-CCCC")); s != http.StatusUnauthorized {
		t.Fatalf("an unknown code: %d", s)
	}
}

// Free time given back after a plan without bots: the plan pause stays (no auto-resume, roadmap Phase 3); the app reads
// the reason from GET /api/me/bot and staff from the customer page.
func TestPlan_FreeTimeBackKeepsBotsPaused(t *testing.T) {
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	newCode(t, srv, tok, "bot")
	setPlan(t, db, uid, "live") // no bots: paused
	reg.AccessChanged(uid)
	setPlan(t, db, uid, "pro") // bots again
	reg.AccessChanged(uid)
	svc.SweepOnce()
	bots.mu.Lock()
	st := bots.settingsLocked(uid)
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason {
		t.Fatalf("in memory: paused %v reason %q", st.Paused, st.PausedReason)
	}
	if stored, err := svc.BotSettings(uid); err != nil || !stored.Paused || stored.PausedReason != planPauseReason {
		t.Fatalf("stored: %+v %v", stored, err)
	}
	status, body := request(t, srv, "GET", "/api/me/bot", tok, "", nil)
	var v struct {
		Paused       bool   `json:"paused"`
		PausedReason string `json:"pausedReason"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil || status != 200 || !v.Paused || v.PausedReason != "Plan ended" {
		t.Fatalf("GET /api/me/bot: %d %s", status, body)
	}
	d, err := svc.Customer(uid)
	if err != nil || !d.BotsPaused || d.BotsPausedReason != "Plan ended" {
		t.Fatalf("customer page: %+v %v", d.BotsPaused, err)
	}
}

// The reply to a bot agent's status post carries the user's pause state (Phase 3c): a quiet plan-end pause sends the
// agent no pause message, so this is how it learns it. Nothing else is in the body.
func TestPlan_StatusReplyCarriesThePause(t *testing.T) {
	srv, svc, db, reg, _, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	app := appSocket(t, srv, tok)
	code := newCode(t, srv, tok, "bot")
	startBot(t, srv, code, app)

	s, body := postStatus(t, srv, code, `{"books":[],"dryRun":true}`)
	if s != 200 || strings.TrimSpace(body) != `{"paused":false,"pausedReason":""}` {
		t.Fatalf("status before the pause: %d %q", s, body)
	}
	setPlan(t, db, uid, "live")
	reg.AccessChanged(uid)
	s, body = postStatus(t, srv, code, `{"books":[],"dryRun":true}`)
	if s != 200 || strings.TrimSpace(body) != `{"paused":true,"pausedReason":"Plan ended"}` {
		t.Fatalf("status after the plan pause: %d %q", s, body)
	}
}

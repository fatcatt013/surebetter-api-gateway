package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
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

func TestPlan_CodeSocketsNeedTheirEntitlement(t *testing.T) {
	srv, svc, db, _, _, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	ext := newCode(t, srv, tok, "extension")
	bot := newCode(t, srv, tok, "bot")
	setPlan(t, db, userIDOf(t, svc, tok), "live") // extension, no bots
	if _, keys := openFeed(t, srv, "/ws?ticket="+wsTicket(t, srv, ext), nil); len(keys) != 2 {
		t.Fatalf("extension feed on live: %v", keys)
	}
	for _, path := range []string{"/ws?ticket=" + wsTicket(t, srv, bot) + "&feed=0&bot=1", "/ws?ticket=" + wsTicket(t, srv, bot)} {
		if _, status, err := dial(t, srv, path, nil); err == nil || status != http.StatusForbidden {
			t.Errorf("bot code without bots %s: %d %v", path, status, err)
		}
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
	if _, keys := openFeed(t, srv, "/ws", cookie(tok)); !slices.Equal(keys, []string{prematchKey}) {
		t.Fatalf("reopened feed: %v", keys)
	}

	setPlan(t, db, uid, "")
	reg.AccessChanged(uid)
	expectClosedBy(t, value, websocket.StatusPolicyViolation, "value socket losing value bets")
	expectNoMessage(t, stateOnly, "the state-only socket needs no plan")
}

func TestPlan_LosingBotsPausesThenClosesTheBotSocket(t *testing.T) {
	old := botCloseDelay
	botCloseDelay = 50 * time.Millisecond
	t.Cleanup(func() { botCloseDelay = old })
	srv, svc, db, reg, bots, _ := newPlanServer(t)
	tok := newUser(t, svc, "u@example.com", accounts.RoleUser)
	uid := userIDOf(t, svc, tok)
	app := appSocket(t, srv, tok)
	bot := startBot(t, srv, newCode(t, srv, tok, "bot"), app)

	setPlan(t, db, uid, "live") // arbs kept, bots lost
	reg.AccessChanged(uid)
	for m := readJSON(t, bot); m["type"] != "pause"; m = readJSON(t, bot) {
		// other bot messages may come first; readJSON fails the test after 5 s without one
	}
	expectClosedBy(t, bot, websocket.StatusPolicyViolation, "bot socket after the pause")
	bots.mu.Lock()
	st := bots.settings[uid]
	bots.mu.Unlock()
	if !st.Paused || st.PausedReason != planPauseReason {
		t.Fatalf("settings: paused %v reason %q", st.Paused, st.PausedReason)
	}
}

// A plan change between admit and registration runs AccessChanged before the socket is in the registry: the socket
// re-reads the plan after track and gets the same verdict AccessChanged would have given.
func TestPlan_ChangeBetweenAdmitAndTrackStillReachesTheSocket(t *testing.T) {
	old := botCloseDelay
	botCloseDelay = 50 * time.Millisecond
	t.Cleanup(func() { botCloseDelay = old })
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
	expectClosedBy(t, open("/ws", cookie(tok)), statusPlanChanged, "feed socket whose plan ended in the window")

	setPlan(t, db, uid, "pro")
	changeOnce("prematch") // keeps arbs, loses nothing a value socket needs
	if m := readMsg(t, open("/ws/value", cookie(tok))); m.Type != "snapshot" {
		t.Fatalf("value socket kept its plan: first message %s", m.Type)
	}

	setPlan(t, db, uid, "pro")
	changeOnce("") // value_bets lost
	expectClosedBy(t, open("/ws/value", cookie(tok)), websocket.StatusPolicyViolation, "value socket that lost value bets in the window")

	setPlan(t, db, uid, "pro")
	changeOnce("live") // bots lost
	bot := open("/ws?ticket="+wsTicket(t, srv, botCode)+"&feed=0&bot=1", nil)
	expectClosedBy(t, bot, websocket.StatusPolicyViolation, "bot socket that lost bots in the window")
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

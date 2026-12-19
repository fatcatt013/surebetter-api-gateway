package main

// Remote view, phase 1 (watch only): contract ../surebetter-common/docs/superpowers/plans/2026-12-15-remote-view-phase1-contract.md.
//
// A protocol-15 agent opens /ws/remote/agent (one per bot code) and streams the JPEG frames of the windows the owner
// watches; the app opens /ws/remote/view per watched window. The gateway routes frames, stills and states between
// them and never stores or logs a frame: only open/close lines and counts. Every queue is bounded and the newest
// frame wins at every step (§4): the agent's read loop never blocks, each viewer has a one-frame mailbox, a
// one-still mailbox and a 64-message FIFO for JSON, and its own writer goroutine.
//
// Lock order: the presence (proto, windows, client.secure) is read under botHub.mu, which is released before
// remoteHub.mu is taken. remote.mu is a leaf: nothing else is locked while it is held.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// remoteProto is the agent protocol of the remote view (watch only). Phase 2 (control) is protocol 16.
const remoteProto = 15

const (
	remoteKindFrame byte = 0x01
	remoteKindStill byte = 0x02

	remoteFrameMax  = 524_288   // a frame message in total (kind, length, header, JPEG)
	remoteStillMax  = 1_500_512 // a still message in total (SHOT_MAX_BYTES 1 500 000 + header)
	remoteHeaderMax = 512

	remoteViewersPerWindow = 3
	remoteViewersPerUser   = 8
	remoteStreamsPerAgent  = 6

	remoteSharpGap     = 3 * time.Second  // ≤ 1 Sharp per viewer in this time
	remoteSharpTimeout = 15 * time.Second // no still or sharpError from the agent within it: sharpError timeout

	remoteAppTextMax   = 1024 // app → gateway text; bigger is dropped
	remoteAppRate      = 20   // app → gateway messages per second; more closes the socket with 1008
	remoteAgentTextMax = 2048 // agent → gateway text; bigger is dropped

	remoteQueueMax       = 64 // a viewer's JSON FIFO and the agent's outgoing FIFO
	remotePingEvery      = 20 * time.Second
	remoteWriteTimeout   = 10 * time.Second
	remotePingTimeout    = 10 * time.Second // a websocket-level ping unanswered this long: the peer is dead
	remoteAgentReadLimit = 1_600_000
	remoteViewReadLimit  = 16_384 // phase 2: an input message is at most 8192 bytes

	statusRemoteNoWindow websocket.StatusCode = 4404
	statusRemoteTooMany  websocket.StatusCode = 4409
	statusRemoteOverflow websocket.StatusCode = 4408
	remoteReplacedReason                      = "replaced by a newer remote socket"
	remoteQNormal                             = "normal"
	remoteQLow                                = "low"
	remoteStateLive                           = "live"
)

var (
	remoteWindowRe = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	remoteAgentRe  = regexp.MustCompile(`^[0-9]{1,18}$`)
	remoteReqRe    = regexp.MustCompile(`^[0-9a-f]{8}$`)
	remoteHostRe   = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}(:[0-9]{1,5})?$`)
	// remoteAgentStates are the agent's viewState values (§3.2).
	remoteAgentStates = map[string]bool{"live": true, "hidden": true, "minimised": true, "no_tab": true, "chrome_down": true, "error": true}
	// remoteAgentSharpWhys are the agent's sharpError reasons (§3.2).
	remoteAgentSharpWhys = map[string]bool{"not_live": true, "busy": true, "timeout": true, "too_large": true, "failed": true}
	remotePing           = []byte(`{"type":"ping"}`)
)

// streamKey is one window of one agent (bot code).
type streamKey struct {
	codeID int64
	window string
}

// remoteHub routes the remote view (bot_remote.go). Every field is guarded by mu, except the counters.
type remoteHub struct {
	mu       sync.Mutex
	now      func() time.Time // the Sharp rate and timeouts; tests set a fake clock
	agents   map[int64]*remoteAgent
	streams  map[streamKey]*remoteStream
	users    map[int64]int // viewers per user
	sweeping bool          // the Sharp timeout loop runs (while any stream exists)
	newReq   func() string

	// Remote control (bot_remote_control.go). ctlMu serialises what sets botHub.remoteHeld (lock order: ctlMu, b.mu,
	// remote.mu); holds, dirty and protos are guarded by mu.
	ctlMu       sync.Mutex
	holds       map[streamKey]*remoteHold
	dirty       []streamKey                              // windows whose record was created or deleted: remoteHeld to sync
	protos      map[int64]int                            // an agent's bot protocol as last seen (0 = offline)
	setHeld     func(int64, string, bool)                // botHub.setRemoteHeld; nil in unit tests of the hub alone
	knownWindow func(int64, string) (known, status bool) // the agent's window ids (botHub presence): known = in its last status, status = it sent a status; nil = any
	tombs       map[streamKey]remoteTomb                 // sids ended by Back, answered with control off (§4.6)
	newSid      func() string
	inMsgs      atomic.Int64
	inDrop      [dropKinds]atomic.Int64

	pingEvery   time.Duration // the websocket-level ping cadence (tests shorten it)
	pingTimeout time.Duration

	bytes   atomic.Int64 // binary bytes written to viewers
	dropped atomic.Int64 // agent messages dropped (malformed, too large, no viewer, unknown req)
}

// remoteAgent is one agent's remote socket.
type remoteAgent struct {
	conn     *websocket.Conn
	userID   int64
	codeID   int64
	out      chan []byte // the outgoing FIFO (view, sharp, control, input)
	closing  bool        // guarded by remoteHub.mu
	opened   time.Time   // the adoption window (§4.6) starts here
	statusAt time.Time   // the first bot status seen after the socket opened: the adoption window also runs 5 s from here
}

// remoteTomb is a sid a Back ended: an agent re-adopting it is told to let go again.
type remoteTomb struct {
	sid   string
	until time.Time
}

// rateWin counts events in a sliding window of one second (two buckets, the older one weighted by its remaining part).
type rateWin struct {
	start     time.Time
	cur, prev int
}

func (w *rateWin) add(now time.Time) int {
	el := now.Sub(w.start)
	switch {
	case w.start.IsZero() || el >= 2*time.Second || el < 0:
		w.start, w.cur, w.prev = now, 0, 0
	case el >= time.Second:
		w.prev, w.cur, w.start = w.cur, 0, w.start.Add(time.Second)
	}
	w.cur++
	rest := int((time.Second - now.Sub(w.start)) / time.Millisecond)
	return w.cur + w.prev*rest/1000
}

// remoteStream is one watched window: it exists while it has viewers.
type remoteStream struct {
	key       streamKey
	viewers   []*remoteViewer
	q         string // the q last sent to the agent in a view on; "" = none sent to the current agent
	lastState []byte // the agent's last viewState (as sent to viewers); nil = none
	liveState bool   // lastState is "live"
	gwState   string // the gateway's own state last sent to viewers; "" = none (the agent's states rule)
	lastFrame []byte // the agent's last frame message; nil = none
	sharps    map[string]*remoteSharp
	can       bool // the `can` last sent to viewers in a controlState
}

// remoteSharp is a Sharp sent to the agent and not yet answered.
type remoteSharp struct {
	viewer   *remoteViewer
	deadline time.Time
}

// remoteViewer is one /ws/remote/view socket. The mailboxes and closing are guarded by remoteHub.mu; the counters
// are the writer goroutine's own (read after it has exited).
type remoteViewer struct {
	conn      *websocket.Conn
	userID    int64
	key       streamKey
	q         string
	fifo      [][]byte
	still     []byte
	frame     []byte
	closing   bool
	lastSharp time.Time
	wake      chan struct{}
	writing   atomic.Bool // a write is in flight (tests)

	// The read loop's own (remote control): input seq and ts, the input and take/back rate windows.
	lastSeq, lastTs          int64
	inRate, ctlRate, appRate rateWin

	// controlState goes out only after the viewer's first state message and not twice in a row.
	gotState bool
	lastCtl  []byte
	ctlHeld  []byte

	frames, stills, bytes int64
}

// remotePresence is what the remote view reads of an agent's bot socket (under botHub.mu, then released).
type remotePresence struct {
	online  bool // a bot socket with a status (proto > 0)
	proto   int
	secure  bool
	windows []string
}

func newRemoteHub() *remoteHub {
	return &remoteHub{now: time.Now, agents: map[int64]*remoteAgent{}, streams: map[streamKey]*remoteStream{},
		users: map[int64]int{}, tombs: map[streamKey]remoteTomb{}, newReq: randomReq, holds: map[streamKey]*remoteHold{}, protos: map[int64]int{}, newSid: randomSid,
		pingEvery: remotePingEvery, pingTimeout: remotePingTimeout}
}

// randomReq is 4 random bytes as 8 lowercase hex characters.
func randomReq() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// remotePresenceOf reads the agent's bot presence. It takes b.mu, so it must never run under remote.mu.
func (b *botHub) remotePresenceOf(userID, codeID int64) remotePresence {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.presenceLocked(userID, codeID)
	if p == nil || p.proto == 0 {
		return remotePresence{}
	}
	rp := remotePresence{online: true, proto: p.proto, secure: p.client != nil && p.client.secure}
	for _, w := range p.windows {
		rp.windows = append(rp.windows, w.ID)
	}
	return rp
}

// remotePresenceChanged re-sends the gateway's own state to the agent's viewers after its bot presence changed
// (attach, detach, status). Called after b.mu was released.
func (b *botHub) remotePresenceChanged(userID, codeID int64) {
	if b.remote == nil || !b.remote.watched(codeID) {
		return
	}
	b.remote.presenceChanged(codeID, b.remotePresenceOf(userID, codeID))
}

// gwStateOf is the gateway's own state for a window of an agent without a remote socket (§3.3).
func gwStateOf(p remotePresence) string {
	switch {
	case !p.online:
		return "agent_offline"
	case p.proto < remoteProto:
		return "agent_old"
	case !p.secure:
		return "agent_http"
	default:
		return "agent_offline" // protocol ≥ 15 and secure: its remote socket is still connecting
	}
}

func remoteStateMsg(window, state, why string) []byte {
	m := struct {
		Type     string `json:"type"`
		WindowID string `json:"window_id"`
		State    string `json:"state"`
		Why      string `json:"why,omitempty"`
	}{"viewState", window, state, why}
	b, _ := json.Marshal(m)
	return b
}

func remoteSharpErrorMsg(why string) []byte {
	b, _ := json.Marshal(struct {
		Type string `json:"type"`
		Why  string `json:"why"`
	}{"sharpError", why})
	return b
}

func remoteViewMsg(window string, on bool, q string) []byte {
	m := struct {
		Type     string `json:"type"`
		WindowID string `json:"window_id"`
		On       bool   `json:"on"`
		Q        string `json:"q,omitempty"`
	}{"view", window, on, q}
	if !on {
		m.Q = ""
	}
	b, _ := json.Marshal(m)
	return b
}

// ── hub: viewers ──────────────────────────────────────────────────────────────

// effectiveQ is the most demanding viewer's q (normal over low).
func (s *remoteStream) effectiveQ() string {
	for _, v := range s.viewers {
		if v.q == remoteQNormal {
			return remoteQNormal
		}
	}
	return remoteQLow
}

// watched: the agent has a stream with viewers.
func (r *remoteHub) watched(codeID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.streams {
		if k.codeID == codeID {
			return true
		}
	}
	for k := range r.holds {
		if k.codeID == codeID {
			return true
		}
	}
	return false
}

func (r *remoteHub) streamsOfLocked(codeID int64) int {
	n := 0
	for k := range r.streams {
		if k.codeID == codeID {
			n++
		}
	}
	return n
}

// join adds v to its window's stream after the in-band checks (§2.2 step 7, G2). It returns the refusal ("" =
// joined): no_window, too_many_viewers or too_many_streams.
func (r *remoteHub) join(v *remoteViewer, pres remotePresence) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pres.online && !slices.Contains(pres.windows, v.key.window) {
		return "no_window"
	}
	s := r.streams[v.key]
	switch {
	case s != nil && len(s.viewers) >= remoteViewersPerWindow, r.users[v.userID] >= remoteViewersPerUser:
		return "too_many_viewers"
	case s == nil && r.streamsOfLocked(v.key.codeID) >= remoteStreamsPerAgent:
		return "too_many_streams"
	}
	if s == nil {
		s = &remoteStream{key: v.key, sharps: map[string]*remoteSharp{}}
		r.streams[v.key] = s
	}
	s.viewers = append(s.viewers, v)
	if pres.online {
		r.protos[v.key.codeID] = pres.proto
	} else {
		delete(r.protos, v.key.codeID)
	}
	if h := r.holds[v.key]; h != nil {
		h.viewersGoneAt = time.Time{} // a viewer is back
	}
	r.users[v.userID]++
	if !r.sweeping {
		r.sweeping = true
		go r.sweepLoop()
	}
	a := r.agents[v.key.codeID]
	if a == nil {
		st := gwStateOf(pres)
		s.gwState = st
		v.pushStateLocked(remoteStateMsg(v.key.window, st, ""))
		s.can = false
		v.pushLocked(r.ctlMsgLocked(v, ""))
		return ""
	}
	if s.lastState != nil {
		v.pushStateLocked(s.lastState)
		s.can = r.canLocked(v.key.codeID)
		v.pushLocked(r.ctlMsgLocked(v, "")) // after the first viewState (§3.4)
	}
	if s.lastFrame != nil {
		v.frame = s.lastFrame
		v.wakeUp()
	}
	if q := s.effectiveQ(); q != s.q {
		s.q = q
		a.sendLocked(remoteViewMsg(v.key.window, true, q))
	}
	return ""
}

// leave takes v out of its stream: the last viewer sends view off, another one a view on when the effective q
// changed. Its pending Sharps are forgotten.
func (r *remoteHub) leave(v *remoteViewer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v.closing = true
	s := r.streams[v.key]
	if s == nil {
		return
	}
	i := slices.Index(s.viewers, v)
	if i < 0 {
		return
	}
	s.viewers = slices.Delete(s.viewers, i, i+1)
	if r.users[v.userID]--; r.users[v.userID] <= 0 {
		delete(r.users, v.userID)
	}
	if h := r.holds[v.key]; h != nil {
		if h.controller == v { // the hold goes on with no controller: input stops, the agent's timers apply
			h.controller = nil
		}
		if len(s.viewers) == 0 {
			h.viewersGoneAt = r.now()
		}
	}
	for req, p := range s.sharps {
		if p.viewer == v {
			delete(s.sharps, req)
		}
	}
	a := r.agents[v.key.codeID]
	if len(s.viewers) == 0 {
		delete(r.streams, v.key)
		if a != nil && s.q != "" {
			a.sendLocked(remoteViewMsg(v.key.window, false, ""))
		}
		return
	}
	r.requeueLocked(s)
}

// requeueLocked sends a view on when the stream's effective q is not the one the agent has.
func (r *remoteHub) requeueLocked(s *remoteStream) {
	a := r.agents[s.key.codeID]
	if a == nil {
		return
	}
	if q := s.effectiveQ(); q != s.q {
		s.q = q
		a.sendLocked(remoteViewMsg(s.key.window, true, q))
	}
}

// setQ is the viewer's {"type":"q"}.
func (r *remoteHub) setQ(v *remoteViewer, q string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v.q = q
	if s := r.streams[v.key]; s != nil && slices.Contains(s.viewers, v) {
		r.requeueLocked(s)
	}
}

// sharp is the viewer's {"type":"sharp"} (§3.3): the rate, the agent, the state, one in flight per window.
func (r *remoteHub) sharp(v *remoteViewer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.streams[v.key]
	if s == nil || !slices.Contains(s.viewers, v) {
		return
	}
	now := r.now()
	why := ""
	a := r.agents[v.key.codeID]
	switch {
	case !v.lastSharp.IsZero() && now.Sub(v.lastSharp) < remoteSharpGap:
		why = "too_soon"
	case a == nil:
		why = "agent_offline"
	case !s.liveState:
		why = "not_live"
	case len(s.sharps) > 0:
		why = "busy" // one Sharp in flight per window
	}
	if why != "" {
		v.pushLocked(remoteSharpErrorMsg(why))
		return
	}
	req := r.newReq()
	for s.sharps[req] != nil {
		req = r.newReq()
	}
	s.sharps[req] = &remoteSharp{viewer: v, deadline: now.Add(remoteSharpTimeout)}
	v.lastSharp = now
	b, _ := json.Marshal(struct {
		Type     string `json:"type"`
		WindowID string `json:"window_id"`
		Req      string `json:"req"`
	}{"sharp", v.key.window, req})
	a.sendLocked(b)
}

// sweepLoop answers the Sharps the agent left unanswered for 15 s; it ends when no stream is left.
func (r *remoteHub) sweepLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for range t.C {
		if !r.sweep() {
			return
		}
	}
}

// sweep times the pending Sharps out; false (and the loop ends) when no stream is left.
func (r *remoteHub) sweep() bool {
	defer r.flushDirty()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.streams) == 0 && len(r.holds) == 0 {
		r.sweeping = false
		return false
	}
	now := r.now()
	r.sweepHoldsLocked(now)
	for _, s := range r.streams {
		for req, p := range s.sharps {
			if !now.Before(p.deadline) {
				delete(s.sharps, req)
				p.viewer.pushLocked(remoteSharpErrorMsg("timeout"))
			}
		}
	}
	return true
}

// presenceChanged re-sends the gateway's own state to the agent's viewers when it changed, while the agent has no
// remote socket.
func (r *remoteHub) presenceChanged(codeID int64, pres remotePresence) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pres.online {
		r.protos[codeID] = pres.proto
		if a := r.agents[codeID]; a != nil && a.statusAt.IsZero() {
			a.statusAt = r.now()
		}
	} else {
		delete(r.protos, codeID)
	}
	can := r.canLocked(codeID)
	for k, s := range r.streams { // `can` follows the protocol and the remote socket (§3.4)
		if k.codeID == codeID && s.can != can && s.lastState != nil {
			r.ctlAllLocked(k, nil, "")
		}
	}
	if r.agents[codeID] != nil {
		return
	}
	st := gwStateOf(pres)
	for k, s := range r.streams {
		if k.codeID != codeID || s.gwState == st {
			continue
		}
		s.gwState = st
		msg := remoteStateMsg(k.window, st, "")
		for _, v := range s.viewers {
			v.pushStateLocked(msg)
		}
		r.ctlAllLocked(k, nil, "")
	}
}

// counts is the number of viewers and streams (/metrics).
func (r *remoteHub) counts() (viewers, streams int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.streams {
		viewers += len(s.viewers)
	}
	return viewers, len(r.streams)
}

// ── viewer mailboxes ──────────────────────────────────────────────────────────

func (v *remoteViewer) wakeUp() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}

// pushLocked queues a JSON message. The 65th message waiting closes the viewer with 4408 (the app reconnects).
// remote.mu must be held.
func (v *remoteViewer) pushLocked(msg []byte) {
	if v.closing {
		return
	}
	if len(v.fifo) >= remoteQueueMax {
		v.closing = true
		go v.conn.Close(statusRemoteOverflow, "queue full")
		return
	}
	v.fifo = append(v.fifo, msg)
	v.wakeUp()
}

// pop takes the next message for v's writer: the FIFO first, then the still, then the frame. nil = nothing (or
// the viewer is closing).
func (r *remoteHub) pop(v *remoteViewer) (websocket.MessageType, []byte, byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case v.closing:
		return 0, nil, 0
	case len(v.fifo) > 0:
		m := v.fifo[0]
		v.fifo[0] = nil
		v.fifo = v.fifo[1:]
		if len(v.fifo) == 0 {
			v.fifo = nil
		}
		return websocket.MessageText, m, 0
	case v.still != nil:
		m := v.still
		v.still = nil
		return websocket.MessageBinary, m, remoteKindStill
	case v.frame != nil:
		m := v.frame
		v.frame = nil
		return websocket.MessageBinary, m, remoteKindFrame
	}
	return 0, nil, 0
}

// write sends one message bounded to 10 s; false when the socket is done.
func (v *remoteViewer) write(ctx context.Context, typ websocket.MessageType, msg []byte) bool {
	wctx, cancel := context.WithTimeout(ctx, remoteWriteTimeout)
	defer cancel()
	v.writing.Store(true)
	err := v.conn.Write(wctx, typ, msg)
	v.writing.Store(false)
	if err != nil {
		if errors.Is(wctx.Err(), context.DeadlineExceeded) {
			go v.conn.CloseNow() // nhooyr already drops a conn whose write timed out: the client sees 1006
		}
		return false
	}
	return true
}

// writeLoop is the viewer's writer goroutine: its mailboxes, and a ping every 20 s.
func (r *remoteHub) writeLoop(ctx context.Context, v *remoteViewer) {
	ping := time.NewTicker(remotePingEvery)
	defer ping.Stop()
	for {
		for {
			typ, msg, kind := r.pop(v)
			if msg == nil {
				break
			}
			if !v.write(ctx, typ, msg) {
				return
			}
			switch kind {
			case remoteKindFrame:
				v.frames++
			case remoteKindStill:
				v.stills++
			}
			if typ == websocket.MessageBinary {
				v.bytes += int64(len(msg))
				r.bytes.Add(int64(len(msg)))
			}
		}
		select {
		case <-v.wake:
		case <-ping.C:
			if !v.write(ctx, websocket.MessageText, remotePing) {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// keepAlive pings conn at the websocket level every pingEvery and closes it when a pong does not come within
// pingTimeout. A peer that vanished without a FIN (a sleeping PC behind nginx) still takes the JSON pings into
// buffers, so only an unanswered control ping shows it dead. nhooyr answers pongs only while a reader runs: both
// handlers read the whole time. It runs in its own goroutine, so a stuck write never holds up the writer. Closing
// the socket ends the handler's read loop, which detaches the agent or leaves the viewer.
func (r *remoteHub) keepAlive(ctx context.Context, conn *websocket.Conn, what string, id int64) {
	t := time.NewTicker(r.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(ctx, r.pingTimeout)
		err := conn.Ping(pctx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn().Err(err).Str("socket", what).Int64("id", id).Msg("remote socket did not answer a ping: closing it")
			conn.CloseNow()
			return
		}
	}
}

// closeCode closes the remote viewers of a revoked agent with 4404 (they could otherwise keep watching it).
func (r *remoteHub) closeCode(codeID int64) {
	r.mu.Lock()
	var hit []*remoteViewer
	for k, s := range r.streams {
		if k.codeID != codeID {
			continue
		}
		for _, v := range s.viewers {
			v.closing = true
			hit = append(hit, v)
		}
	}
	for k := range r.holds { // a revoked agent's holds end with it
		if k.codeID == codeID {
			delete(r.holds, k)
			r.dirty = append(r.dirty, k)
		}
	}
	r.mu.Unlock()
	r.flushDirty()
	for _, v := range hit {
		go v.conn.Close(statusRemoteNoWindow, "agent revoked")
	}
}

// ── hub: the agent socket ─────────────────────────────────────────────────────

// sendLocked queues a message to the agent. A full FIFO (the agent stopped reading) closes its socket with 1011;
// it reconnects and gets every view on again. remote.mu must be held.
func (a *remoteAgent) sendLocked(msg []byte) {
	if a.closing {
		return
	}
	select {
	case a.out <- msg:
	default:
		a.closing = true
		log.Warn().Int64("code", a.codeID).Msg("remote agent send queue full: closing its socket")
		go a.conn.Close(websocket.StatusInternalError, "send queue full")
	}
}

// attachAgent makes a the code's remote socket, closes the older one, and sends view on for every watched window.
func (r *remoteHub) attachAgent(a *remoteAgent) {
	r.mu.Lock()
	old := r.agents[a.codeID]
	a.opened = r.now()
	r.agents[a.codeID] = a
	if old != nil {
		old.closing = true
	}
	for k, h := range r.holds { // the new socket adopts what the agent still holds, or they go in 120 s (§4.1)
		if k.codeID == a.codeID && !h.detached {
			h.detached, h.detachedAt = true, r.now()
		}
	}
	for k, s := range r.streams {
		if k.codeID != a.codeID {
			continue
		}
		s.lastState, s.liveState, s.lastFrame, s.gwState = nil, false, nil, ""
		for req, p := range s.sharps { // the old socket will never answer them
			delete(s.sharps, req)
			p.viewer.pushLocked(remoteSharpErrorMsg("agent_offline"))
		}
		s.q = s.effectiveQ()
		a.sendLocked(remoteViewMsg(k.window, true, s.q))
	}
	r.ensureSweepLockedIfHolds()
	r.mu.Unlock()
	if old != nil {
		// Close waits for the peer's close frame; do not hold up the new socket's handler.
		go old.conn.Close(websocket.StatusNormalClosure, remoteReplacedReason)
	}
}

// detachAgent forgets a if it is still its code's remote socket: each stream's state and last frame are dropped,
// pending Sharps answered agent_offline, and the viewers get the gateway's state.
func (r *remoteHub) detachAgent(a *remoteAgent, pres remotePresence) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.agents[a.codeID] != a {
		return
	}
	delete(r.agents, a.codeID)
	for k, h := range r.holds { // kept 120 s for the agent's adoption (§4.1)
		if k.codeID == a.codeID && !h.detached {
			h.detached, h.detachedAt = true, r.now()
		}
	}
	r.ensureSweepLockedIfHolds()
	st := gwStateOf(pres)
	for k, s := range r.streams {
		if k.codeID != a.codeID {
			continue
		}
		s.lastState, s.liveState, s.lastFrame, s.q, s.gwState = nil, false, nil, "", st
		for req, p := range s.sharps {
			delete(s.sharps, req)
			p.viewer.pushLocked(remoteSharpErrorMsg("agent_offline"))
		}
		msg := remoteStateMsg(k.window, st, "")
		for _, v := range s.viewers {
			v.pushStateLocked(msg)
		}
		r.ctlAllLocked(k, nil, "") // on:true can:false while a hold is kept
	}
}

// onBinary routes one frame or still of the agent (G3). It never blocks.
func (r *remoteHub) onBinary(a *remoteAgent, b []byte) {
	kind, hdr, err := parseRemoteFrame(b)
	if err != nil {
		r.dropped.Add(1)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.streams[streamKey{a.codeID, hdr.WindowID}]
	if r.agents[a.codeID] != a || s == nil || len(s.viewers) == 0 {
		r.dropped.Add(1)
		return
	}
	if kind == remoteKindStill {
		p := s.sharps[hdr.Req]
		if p == nil {
			r.dropped.Add(1)
			return
		}
		delete(s.sharps, hdr.Req)
		if !p.viewer.closing {
			p.viewer.still = b
			p.viewer.wakeUp()
		}
		return
	}
	s.lastFrame = b
	for _, v := range s.viewers {
		if !v.closing {
			if v.frame != nil {
				r.dropped.Add(1) // a backed-up viewer: the older frame is replaced, nothing is buffered (G7)
			}
			v.frame = b
			v.wakeUp()
		}
	}
}

// remoteAgentText is a text message of the agent.
type remoteAgentText struct {
	Type     string  `json:"type"`
	WindowID string  `json:"window_id"`
	State    string  `json:"state"`
	Host     *string `json:"host"`
	Title    *string `json:"title"`
	Why      *string `json:"why"`
	Req      string  `json:"req"`
	Sid      string  `json:"sid"`
	On       *bool   `json:"on"`
	N        *int    `json:"n"`
}

// onText handles the agent's viewState and sharpError; anything else is ignored.
func (r *remoteHub) onText(a *remoteAgent, b []byte) {
	if len(b) > remoteAgentTextMax {
		r.dropped.Add(1)
		return
	}
	var m remoteAgentText
	if err := json.Unmarshal(b, &m); err != nil {
		r.dropped.Add(1)
		return
	}
	switch m.Type {
	case "viewState":
		r.onViewState(a, m)
	case "sharpError":
		r.onSharpError(a, m)
	case "controlState":
		r.onControlState(a, m)
	case "inputDrop":
		r.onInputDrop(a, m)
	}
}

func (r *remoteHub) onViewState(a *remoteAgent, m remoteAgentText) {
	ok := remoteWindowRe.MatchString(m.WindowID) && remoteAgentStates[m.State] &&
		(m.Title == nil || utf8.RuneCountInString(*m.Title) <= 200) &&
		(m.Why == nil || utf8.RuneCountInString(*m.Why) <= 200)
	if !ok {
		r.dropped.Add(1)
		return
	}
	if m.Host != nil && !remoteHostRe.MatchString(*m.Host) {
		m.Host = nil // not a hostname: the field is dropped, the state still passes
	}
	// Passed through with the known fields only.
	out, _ := json.Marshal(struct {
		Type     string  `json:"type"`
		WindowID string  `json:"window_id"`
		State    string  `json:"state"`
		Host     *string `json:"host,omitempty"`
		Title    *string `json:"title,omitempty"`
		Why      *string `json:"why,omitempty"`
	}{"viewState", m.WindowID, m.State, m.Host, m.Title, m.Why})
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.streams[streamKey{a.codeID, m.WindowID}]
	if r.agents[a.codeID] != a || s == nil {
		r.dropped.Add(1)
		return
	}
	first := s.lastState == nil
	s.lastState, s.liveState, s.gwState = out, m.State == remoteStateLive, ""
	for _, v := range s.viewers {
		v.pushStateLocked(out)
	}
	if first {
		r.ctlAllLocked(s.key, nil, "") // the controlState follows the first viewState (§3.4)
	}
}

func (r *remoteHub) onSharpError(a *remoteAgent, m remoteAgentText) {
	if !remoteWindowRe.MatchString(m.WindowID) || m.Why == nil || !remoteAgentSharpWhys[*m.Why] {
		r.dropped.Add(1)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.streams[streamKey{a.codeID, m.WindowID}]
	if r.agents[a.codeID] != a || s == nil || s.sharps[m.Req] == nil {
		r.dropped.Add(1)
		return
	}
	p := s.sharps[m.Req]
	delete(s.sharps, m.Req)
	p.viewer.pushLocked(remoteSharpErrorMsg(*m.Why))
}

// agentWriteLoop writes the agent's FIFO and a ping every 20 s, each bounded to 10 s.
func (a *remoteAgent) writeLoop(ctx context.Context) {
	ping := time.NewTicker(remotePingEvery)
	defer ping.Stop()
	write := func(msg []byte) bool {
		wctx, cancel := context.WithTimeout(ctx, remoteWriteTimeout)
		defer cancel()
		if err := a.conn.Write(wctx, websocket.MessageText, msg); err != nil {
			a.conn.CloseNow()
			return false
		}
		return true
	}
	for {
		select {
		case msg := <-a.out:
			if !write(msg) {
				return
			}
		case <-ping.C:
			if !write(remotePing) {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// ── frames ────────────────────────────────────────────────────────────────────

// remoteHeader is a frame or still message's header (§3.2).
type remoteHeader struct {
	WindowID string
	Seq      int64
	W, H     int
	At       int64
	Zoom     float64
	Req      string // a still's only
}

var errRemoteFrame = errors.New("bad remote frame")

// parseRemoteFrame checks a binary message of the agent against §1 and §3.2: the kind, its size, the header
// length and JSON, and the JPEG's start.
func parseRemoteFrame(b []byte) (kind byte, hdr remoteHeader, err error) {
	if len(b) < 3 {
		return 0, hdr, errRemoteFrame
	}
	kind = b[0]
	switch kind {
	case remoteKindFrame:
		if len(b) > remoteFrameMax {
			return 0, hdr, errRemoteFrame
		}
	case remoteKindStill:
		if len(b) > remoteStillMax {
			return 0, hdr, errRemoteFrame
		}
	default:
		return 0, hdr, errRemoteFrame
	}
	n := int(binary.BigEndian.Uint16(b[1:3]))
	if n < 1 || n > remoteHeaderMax || len(b) < 3+n+2 {
		return 0, hdr, errRemoteFrame
	}
	raw, jpeg := b[3:3+n], b[3+n:]
	if jpeg[0] != 0xFF || jpeg[1] != 0xD8 || !utf8.Valid(raw) {
		return 0, hdr, errRemoteFrame
	}
	var h struct {
		WindowID *string  `json:"window_id"`
		Seq      *int64   `json:"seq"`
		W        *int     `json:"w"`
		H        *int     `json:"h"`
		At       *int64   `json:"at"`
		Zoom     *float64 `json:"zoom"`
		Req      *string  `json:"req"`
	}
	if json.Unmarshal(raw, &h) != nil || h.WindowID == nil || h.Seq == nil || h.W == nil || h.H == nil || h.At == nil || h.Zoom == nil {
		return 0, hdr, errRemoteFrame
	}
	if !remoteWindowRe.MatchString(*h.WindowID) || *h.Seq < 1 || *h.W < 1 || *h.W > 4096 || *h.H < 1 || *h.H > 4096 ||
		*h.At < 1 || *h.Zoom < 0.25 || *h.Zoom > 5 {
		return 0, hdr, errRemoteFrame
	}
	hdr = remoteHeader{WindowID: *h.WindowID, Seq: *h.Seq, W: *h.W, H: *h.H, At: *h.At, Zoom: *h.Zoom}
	if kind == remoteKindStill {
		if h.Req == nil || !remoteReqRe.MatchString(*h.Req) {
			return 0, hdr, errRemoteFrame
		}
		hdr.Req = *h.Req
	} else if h.Req != nil {
		return 0, hdr, errRemoteFrame // req appears only on a still
	}
	return kind, hdr, nil
}

// ── handlers ──────────────────────────────────────────────────────────────────

// remoteAgentHandler serves /ws/remote/agent?ticket=… (§2.1).
func (b *botHub) remoteAgentHandler(gate *wsGate) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !secureRequest(r, b.loginsAllowHTTP) {
			accounts.WriteError(w, http.StatusForbidden, "https_required")
			return
		}
		t := r.URL.Query().Get("ticket")
		if t == "" {
			accounts.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		p, ok := gate.acc.RedeemTicket(t)
		if !ok {
			accounts.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if p.UserID == 0 || p.CodeID == 0 || p.CodeKind != accounts.KindBot {
			accounts.WriteError(w, http.StatusForbidden, "bot_code_required")
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // the agent sends no Origin
		if err != nil {
			log.Error().Err(err).Msg("remote agent accept failed")
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(remoteAgentReadLimit)
		client := &Client{conn: conn, principal: p} // needs nothing: the agent's sockets stay open without bots (needOf)
		gate.track(client)
		defer gate.untrack(client)
		if err := gate.stillValid(p); err != nil {
			conn.Close(websocket.StatusPolicyViolation, invalidClose(err))
			return
		}
		if v, bad := gate.recheck(client); bad { // a plan change between admit and track
			conn.Close(v.status, v.reason)
			return
		}
		a := &remoteAgent{conn: conn, userID: p.UserID, codeID: p.CodeID, out: make(chan []byte, remoteQueueMax)}
		b.remote.attachAgent(a)
		b.remotePresenceChanged(p.UserID, p.CodeID) // protocol and `can`
		opened := time.Now()
		log.Info().Int64("code", p.CodeID).Msg("remote agent open")
		ctx, cancel := context.WithCancel(r.Context())
		done := make(chan struct{})
		go func() { a.writeLoop(ctx); close(done) }()
		go b.remote.keepAlive(ctx, conn, "agent", p.CodeID)
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				break
			}
			if typ == websocket.MessageBinary {
				b.remote.onBinary(a, data)
			} else {
				b.remote.onText(a, data)
			}
		}
		b.remote.detachAgent(a, b.remotePresenceOf(p.UserID, p.CodeID))
		cancel()
		<-done
		log.Info().Int64("code", p.CodeID).Dur("dur", time.Since(opened).Round(time.Second)).Msg("remote agent close")
	}
}

// remoteViewHandler serves /ws/remote/view?agent=…&window=…&q=… (§2.2).
func (b *botHub) remoteViewHandler(gate *wsGate) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !secureRequest(r, b.loginsAllowHTTP) {
			accounts.WriteError(w, http.StatusForbidden, "https_required")
			return
		}
		if o := r.Header.Get("Origin"); o == "" || !accounts.SameHost(o, r) {
			accounts.WriteError(w, http.StatusForbidden, "bad_origin")
			return
		}
		qs := r.URL.Query()
		if qs.Has("ticket") || r.Header.Get("Authorization") != "" {
			accounts.WriteError(w, http.StatusForbidden, "session_required")
			return
		}
		var p accounts.Principal
		if c, err := r.Cookie(accounts.CookieName); err == nil && c.Value != "" {
			var ok bool
			if p, ok, err = gate.acc.AuthenticateSession(c.Value); err != nil {
				log.Error().Err(err).Msg("remote view auth failed")
				accounts.WriteError(w, http.StatusInternalServerError, "internal")
				return
			} else if !ok {
				p = accounts.Principal{}
			}
		}
		if p.UserID == 0 || p.SessionID == 0 {
			accounts.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !p.Ent.Has(accounts.EntBots) { // the app's side needs bots (the agent's side needs nothing: needOf)
			accounts.WriteError(w, http.StatusForbidden, "plan_required")
			return
		}
		agentS, window, q := qs.Get("agent"), qs.Get("window"), qs.Get("q")
		if q == "" && !qs.Has("q") {
			q = remoteQNormal
		}
		codeID, _ := strconv.ParseInt(agentS, 10, 64)
		if !remoteAgentRe.MatchString(agentS) || codeID < 1 || !remoteWindowRe.MatchString(window) || (q != remoteQNormal && q != remoteQLow) {
			accounts.WriteError(w, http.StatusBadRequest, "bad_request")
			return
		}
		mine, err := b.agentOf(p.UserID, codeID) // the admin role grants nothing here
		if err != nil {
			log.Error().Err(err).Msg("remote view agent lookup failed")
			accounts.WriteError(w, http.StatusInternalServerError, "internal")
			return
		}
		if !mine {
			accounts.WriteError(w, http.StatusNotFound, "unknown_agent")
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // the Origin was checked above
		if err != nil {
			log.Error().Err(err).Msg("remote view accept failed")
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(remoteViewReadLimit)
		client := &Client{conn: conn, principal: p, need: accounts.EntBots} // a plan without bots closes it 1008
		gate.track(client)
		defer gate.untrack(client)
		if err := gate.stillValid(p); err != nil {
			conn.Close(websocket.StatusPolicyViolation, invalidClose(err))
			return
		}
		if v, bad := gate.recheck(client); bad { // a plan change between admit and track
			conn.Close(v.status, v.reason)
			return
		}
		v := &remoteViewer{conn: conn, userID: p.UserID, key: streamKey{codeID, window}, q: q, wake: make(chan struct{}, 1)}
		if why := b.remote.join(v, b.remotePresenceOf(p.UserID, codeID)); why != "" {
			log.Info().Int64("user", p.UserID).Int64("agent", codeID).Str("window", window).Str("why", why).Msg("remote view refused")
			wctx, cancel := context.WithTimeout(r.Context(), remoteWriteTimeout)
			err := conn.Write(wctx, websocket.MessageText, remoteStateMsg(window, "refused", why))
			cancel()
			if err == nil {
				code := statusRemoteTooMany
				if why == "no_window" {
					code = statusRemoteNoWindow
				}
				conn.Close(code, why)
			}
			return
		}
		// The presence read before join may be stale (a bot socket attached or left meanwhile and found no stream to
		// tell): read it again now that the stream exists. remote.mu is not held, so b.mu may be taken.
		b.remote.presenceChanged(codeID, b.remotePresenceOf(p.UserID, codeID))
		opened := time.Now()
		log.Info().Int64("user", p.UserID).Int64("agent", codeID).Str("window", window).Str("q", q).Msg("remote view open")
		ctx, cancel := context.WithCancel(r.Context())
		done := make(chan struct{})
		go func() { b.remote.writeLoop(ctx, v); close(done) }()
		go b.remote.keepAlive(ctx, conn, "view", p.UserID)
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				break
			}
			var m struct {
				Type string `json:"type"`
				Q    string `json:"q"`
				On   *bool  `json:"on"`
				Dev  string `json:"dev"`
			}
			// Input has its own budget (50 forwarded, 100 close); everything else shares the phase 1 20 per second.
			isInput, bad := false, false
			if typ == websocket.MessageText {
				if len(data) > remoteInputMax {
					isInput = true
				} else if json.Unmarshal(data, &m) != nil {
					bad = true // a partly decoded message is never acted on
				} else {
					isInput = m.Type == "input"
				}
			}
			if isInput {
				if !b.remote.remoteInput(v, data) {
					conn.Close(websocket.StatusPolicyViolation, "too many messages")
					break
				}
				continue
			}
			if v.appRate.add(time.Now()) > remoteAppRate {
				conn.Close(websocket.StatusPolicyViolation, "too many messages")
				break
			}
			if typ != websocket.MessageText || len(data) > remoteAppTextMax || bad {
				continue
			}
			switch m.Type {
			case "q":
				if m.Q == remoteQNormal || m.Q == remoteQLow {
					b.remote.setQ(v, m.Q)
				}
			case "sharp":
				b.remote.sharp(v)
			case "control":
				if m.On == nil || !b.remote.ctlAllowed(v) {
					break
				}
				if !*m.On {
					b.remote.back(v)
				} else if m.Dev == "desktop" || m.Dev == "phone" {
					b.remoteTake(v, m.Dev)
				}
			}
		}
		b.remote.leave(v)
		cancel()
		<-done
		log.Info().Int64("user", p.UserID).Int64("agent", codeID).Str("window", window).
			Dur("dur", time.Since(opened).Round(time.Second)).Int64("frames", v.frames).Int64("bytes", v.bytes).
			Int64("stills", v.stills).Msg("remote view close")
	}
}

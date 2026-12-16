package main

// Remote view, phase 2 (control, protocol 16): contract
// ../surebetter-common/docs/superpowers/plans/2026-12-16-remote-view-phase2-contract.md (§3–§5, §9).
//
// The gateway keeps one hold record per held window (remoteHub.holds, under remote.mu) and mirrors "a record
// exists" into botHub.remoteHeld (under b.mu), which the scheduler reads. Input is validated field by field and
// re-marshalled; the original bytes are never passed on. Keys and text are never logged, only counts and reasons.
//
// Lock order: ctlMu → b.mu (released) → remote.mu. ctlMu serialises everything that sets remoteHeld, so
// remoteHeld[w] always equals "a record for w exists" once the step that changed it has run its syncHeld. Nothing
// ever takes b.mu or ctlMu while holding remote.mu.

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// remoteControlProto is the agent protocol of remote control.
const remoteControlProto = 16

const (
	remoteInputMax     = 8192 // an input message's JSON, bytes
	remoteInputEvents  = 64
	remoteInputRate    = 50  // input messages per second forwarded; more are dropped
	remoteInputFlood   = 100 // more in one second closes the viewer with 1008
	remoteCtlRate      = 2   // take / back messages per second per viewer
	remoteGrantTimeout = 10 * time.Second
	remoteViewersGone  = 120 * time.Second
	remoteDetachKeep   = 120 * time.Second
	remoteInputFIFOCap = 48 // input is dropped once this many messages wait for the agent
	remoteAdoptWindow  = 5 * time.Second
	remoteTextRunes    = 256
	remoteKeyChars     = 32
)

var remoteCodeRe = regexp.MustCompile(`^[A-Za-z0-9]{0,24}$`)
var remoteSidRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// remoteCtlWhys are the `why` values of a controlState (§3.5): refusals and ends.
var remoteCtlWhys = map[string]bool{
	"agent_old": true, "agent_offline": true, "not_live": true, "order": true, "busy": true, "login": true,
	"window_command": true, "other_hold": true, "chrome_down": true, "blocked": true, "no_tab": true,
	"tab_changed": true, "no_window": true, "stopping": true, "timeout": true, "failed": true,
	"back": true, "idle": true, "viewers_gone": true, "tab_gone": true, "press_failed": true, "agent_stop": true,
}

// remoteDropWhys are the agent's inputDrop reasons.
var remoteDropWhys = map[string]bool{
	"stale_frame": true, "outside": true, "moved": true, "zoom_changed": true, "page_scaled": true,
	"modifier_click": true, "blocked_key": true, "not_live": true, "backlog": true, "bad_event": true,
}

// input drop counters, by gateway_remote_input_dropped_total{why}.
const (
	dropSchema = iota
	dropSize
	dropRate
	dropNotController
	dropQueue
	dropKinds
)

var dropNames = [dropKinds]string{"schema", "size", "rate", "not_controller", "queue"}

// remoteHold is one held window (§4.1).
type remoteHold struct {
	userID        int64
	sid           string
	on            bool // false = pending (a grant in flight)
	controller    *remoteViewer
	dev           string
	since         time.Time
	askedAt       time.Time // the take's send time: the 10 s grant timeout
	viewersGoneAt time.Time // the window's last viewer left; zero = a viewer is there
	detached      bool      // the agent's remote socket is closed (kept 120 s)
	detachedAt    time.Time
	prevSid       string    // the sid of the controller before a change, while the new sid is unanswered
	acked         bool      // the agent answered `sid` with on:true (or adopted it)
	offAt         time.Time // a control off was sent and not answered yet
	offWhy        string
	msgs, events  int64
}

// ctlRefusalLocked is the controlState a refused requester gets: on:false whatever the window's state (§3.5); the
// window's other viewers are told nothing.
func (r *remoteHub) ctlRefusalLocked(v *remoteViewer, why string) []byte {
	m := struct {
		Type     string `json:"type"`
		WindowID string `json:"window_id"`
		On       bool   `json:"on"`
		Mine     bool   `json:"mine"`
		Can      bool   `json:"can"`
		Why      string `json:"why,omitempty"`
	}{"controlState", v.key.window, false, false, r.canLocked(v.key.codeID), why}
	b, _ := json.Marshal(m)
	return b
}

// pushCtlLocked sends a controlState to v after its first state message and never the same one twice in a row; one
// with a why (a refusal or an end) is always sent.
func (v *remoteViewer) pushCtlLocked(msg []byte, why string) {
	if !v.gotState {
		v.ctlHeld = msg
		return
	}
	if why == "" && bytes.Equal(v.lastCtl, msg) {
		return
	}
	v.lastCtl = msg
	v.pushLocked(msg)
}

// pushStateLocked sends a viewState (the agent's or the gateway's) and releases a controlState held back for it.
func (v *remoteViewer) pushStateLocked(msg []byte) {
	v.pushLocked(msg)
	v.gotState = true
	if m := v.ctlHeld; m != nil {
		v.ctlHeld = nil
		v.pushCtlLocked(m, "")
	}
}

// tombLocked remembers that a Back ended sid: its adoption is answered with control off.
func (r *remoteHub) tombLocked(key streamKey, sid string) {
	now := r.now()
	for k, t := range r.tombs {
		if !now.Before(t.until) {
			delete(r.tombs, k)
		}
	}
	r.tombs[key] = remoteTomb{sid, now.Add(remoteDetachKeep)}
}

func randomSid() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// ── messages ──────────────────────────────────────────────────────────────────

func remoteControlMsg(window string, on bool, sid, dev, why string) []byte {
	m := struct {
		Type     string `json:"type"`
		WindowID string `json:"window_id"`
		On       bool   `json:"on"`
		Sid      string `json:"sid"`
		Dev      string `json:"dev,omitempty"`
		Why      string `json:"why,omitempty"`
	}{"control", window, on, sid, dev, why}
	b, _ := json.Marshal(m)
	return b
}

// canLocked: control is possible at all: the agent is online at protocol ≥ 16 with its remote socket open.
func (r *remoteHub) canLocked(codeID int64) bool {
	return r.agents[codeID] != nil && r.protos[codeID] >= remoteControlProto
}

// ctlMsgLocked is the controlState for viewer v of its window.
func (r *remoteHub) ctlMsgLocked(v *remoteViewer, why string) []byte {
	h := r.holds[v.key]
	m := struct {
		Type     string `json:"type"`
		WindowID string `json:"window_id"`
		On       bool   `json:"on"`
		Mine     bool   `json:"mine"`
		Can      bool   `json:"can"`
		Pending  bool   `json:"pending,omitempty"`
		Dev      string `json:"dev,omitempty"`
		Why      string `json:"why,omitempty"`
	}{Type: "controlState", WindowID: v.key.window, Can: r.canLocked(v.key.codeID), Why: why}
	if h != nil {
		m.On = h.on
		m.Mine = h.on && h.controller == v
		m.Pending = !h.on && h.controller == v
		if h.on {
			m.Dev = h.dev
		}
	}
	b, _ := json.Marshal(m)
	return b
}

// ctlAllLocked sends every viewer of key's window its controlState; why goes to the viewer it concerns only.
func (r *remoteHub) ctlAllLocked(key streamKey, concerned *remoteViewer, why string) {
	s := r.streams[key]
	if s == nil {
		return
	}
	s.can = r.canLocked(key.codeID)
	for _, v := range s.viewers {
		w := ""
		if v == concerned {
			w = why
		}
		v.pushCtlLocked(r.ctlMsgLocked(v, w), w)
	}
}

func (r *remoteHub) ensureSweepLocked() {
	if !r.sweeping {
		r.sweeping = true
		go r.sweepLoop()
	}
}

// ── set / sync of remoteHeld ──────────────────────────────────────────────────

// setRemoteHeld is the scheduler's mark of a window (b.mu).
func (b *botHub) setRemoteHeld(codeID int64, window string, held bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if held {
		if b.remoteHeld[codeID] == nil {
			b.remoteHeld[codeID] = map[string]bool{}
		}
		b.remoteHeld[codeID][window] = true
		return
	}
	delete(b.remoteHeld[codeID], window)
	if len(b.remoteHeld[codeID]) == 0 {
		delete(b.remoteHeld, codeID)
	}
}

// syncHeldLocked mirrors "a record exists" for key into remoteHeld. ctlMu must be held; remote.mu must not.
func (r *remoteHub) syncHeldCtl(key streamKey) {
	r.mu.Lock()
	exists := r.holds[key] != nil
	r.mu.Unlock()
	if r.setHeld != nil {
		r.setHeld(key.codeID, key.window, exists)
	}
}

// flushDirty syncs every window whose record was created or deleted under remote.mu. Call it after unlocking.
func (r *remoteHub) flushDirty() {
	r.mu.Lock()
	keys := r.dirty
	r.dirty = nil
	r.mu.Unlock()
	if len(keys) == 0 {
		return
	}
	r.ctlMu.Lock()
	defer r.ctlMu.Unlock()
	for _, k := range keys {
		r.syncHeldCtl(k)
	}
}

// ── take / back ───────────────────────────────────────────────────────────────

// takeCheck is §4.1 step 2 under b.mu; "" = passed (and remoteHeld is set in this same section).
func (b *botHub) takeCheck(v *remoteViewer) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.presenceLocked(v.userID, v.key.codeID)
	if p == nil || p.proto == 0 {
		return "agent_offline"
	}
	if p.proto < remoteControlProto {
		return "agent_old"
	}
	var win *botWindow
	for i := range p.windows {
		if p.windows[i].ID == v.key.window {
			win = &p.windows[i]
		}
	}
	switch {
	case win == nil:
		return "no_window"
	case b.reservedLocked(v.userID)[v.key.codeID][v.key.window] != "":
		return "order"
	case b.commandWindowsLocked(v.userID)[v.key.codeID][v.key.window]:
		return "window_command"
	case win.State == "busy":
		return "busy"
	case win.State == "logging_in":
		return "login"
	}
	if b.remoteHeld[v.key.codeID] == nil {
		b.remoteHeld[v.key.codeID] = map[string]bool{}
	}
	b.remoteHeld[v.key.codeID][v.key.window] = true
	return ""
}

// remoteTake is the viewer's {"type":"control","on":true,"dev":…} (§4.1 Take).
func (b *botHub) remoteTake(v *remoteViewer, dev string) {
	r := b.remote
	r.ctlMu.Lock()
	defer r.ctlMu.Unlock()
	why := b.takeCheck(v)
	r.mu.Lock()
	if why == "" {
		why = r.takeLocked(v, dev)
	}
	if why != "" {
		v.pushLocked(r.ctlMsgLocked(v, why))
	}
	r.mu.Unlock()
	r.syncHeldCtl(v.key) // a refusal clears what step 2 set, unless a hold exists
	if why != "" {
		log.Info().Int64("user", v.userID).Int64("agent", v.key.codeID).Str("window", v.key.window).Str("why", why).
			Msg("remote control refused")
	}
}

// takeLocked is §4.1 step 3. "" = the take went out (or became a change of controller).
func (r *remoteHub) takeLocked(v *remoteViewer, dev string) string {
	key := v.key
	a := r.agents[key.codeID]
	if a == nil {
		return "agent_offline"
	}
	s := r.streams[key]
	if s == nil || !s.liveState {
		return "not_live"
	}
	for k, h := range r.holds {
		if h.userID == v.userID && k != key {
			return "other_hold"
		}
	}
	now := r.now()
	h := r.holds[key]
	if h != nil && h.detached { // an unadopted record of a dead socket: start afresh
		delete(r.holds, key)
		h = nil
	}
	sid := r.newSid()
	if h == nil {
		h = &remoteHold{userID: v.userID, since: now}
		r.holds[key] = h
		r.dirty = append(r.dirty, key)
	}
	if h.acked { // a change of controller: the old sid is the agent's until it answers the new one
		h.prevSid = h.sid
	}
	h.sid, h.controller, h.dev, h.askedAt, h.acked = sid, v, dev, now, false
	h.offAt, h.offWhy = time.Time{}, ""
	h.viewersGoneAt = time.Time{}
	a.sendLocked(remoteControlMsg(key.window, true, sid, dev, ""))
	r.ensureSweepLocked()
	r.ctlAllLocked(key, nil, "")
	return ""
}

// back is the viewer's {"type":"control","on":false}: any viewer of the window may end the hold.
func (r *remoteHub) back(v *remoteViewer) {
	defer r.flushDirty()
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.holds[v.key]
	if h == nil {
		return
	}
	a := r.agents[v.key.codeID]
	if a == nil || h.detached { // the agent may re-adopt the sid: it is answered with control off
		r.tombLocked(v.key, h.sid)
		r.endLocked(v.key, h, "back")
		return
	}
	r.offLocked(a, v.key, h, "back")
}

// offLocked sends the agent control off and waits for its answer (10 s, then the record goes anyway).
func (r *remoteHub) offLocked(a *remoteAgent, key streamKey, h *remoteHold, why string) {
	if !h.offAt.IsZero() {
		return
	}
	h.offAt, h.offWhy = r.now(), why
	a.sendLocked(remoteControlMsg(key.window, false, h.sid, "", why))
}

// endLocked deletes the record and tells the window's viewers; why goes to the controller (or requester).
func (r *remoteHub) endLocked(key streamKey, h *remoteHold, why string) {
	delete(r.holds, key)
	if why == "back" {
		r.tombLocked(key, h.sid)
	}
	r.dirty = append(r.dirty, key)
	r.ctlAllLocked(key, h.controller, why)
	dur := r.now().Sub(h.since).Round(time.Second)
	if h.on {
		log.Info().Int64("user", h.userID).Int64("agent", key.codeID).Str("window", key.window).Str("why", why).
			Dur("dur", dur).Int64("msgs", h.msgs).Int64("events", h.events).Msg("remote control off")
	} else {
		log.Info().Int64("user", h.userID).Int64("agent", key.codeID).Str("window", key.window).Str("why", why).
			Msg("remote control refused")
	}
}

// ── agent texts ───────────────────────────────────────────────────────────────

// onControlState is the agent's {"type":"controlState"} (§3.3, §4.1 Answer, §4.6 adoption).
func (r *remoteHub) onControlState(a *remoteAgent, m remoteAgentText) {
	if !remoteWindowRe.MatchString(m.WindowID) || !remoteSidRe.MatchString(m.Sid) || m.On == nil ||
		(m.Why != nil && !remoteCtlWhys[*m.Why]) || (*m.On && m.Why != nil) {
		r.dropped.Add(1)
		return
	}
	known, status := true, false
	if r.knownWindow != nil {
		known, status = r.knownWindow(a.codeID, m.WindowID) // b.mu, before remote.mu
	}
	why := "failed"
	if m.Why != nil {
		why = *m.Why
	}
	key := streamKey{a.codeID, m.WindowID}
	defer r.flushDirty()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.agents[a.codeID] != a {
		r.dropped.Add(1)
		return
	}
	h := r.holds[key]
	now := r.now()
	adopting := now.Sub(a.opened) <= remoteAdoptWindow || (!a.statusAt.IsZero() && now.Sub(a.statusAt) <= remoteAdoptWindow)
	switch {
	case h == nil:
		if !*m.On {
			return // a late answer of a grant that already timed out: its control off was sent
		}
		if t, ok := r.tombs[key]; ok && now.Before(t.until) && t.sid == m.Sid { // ended by Back: let go again
			a.sendLocked(remoteControlMsg(m.WindowID, false, m.Sid, "", "back"))
			return
		}
		// Adoption creates a record: protocol 16 (when known), in the first 5 s, and the window in the agent's status
		// (or no status seen yet: the bot socket and this one are separate).
		if p := r.protos[a.codeID]; !adopting || (p != 0 && p < remoteControlProto) || (!known && status) {
			return
		}
		for k, o := range r.holds {
			if k != key && o.userID == a.userID { // the user holds another window: this one must let go
				a.sendLocked(remoteControlMsg(m.WindowID, false, m.Sid, "", "back"))
				return
			}
		}
		h = &remoteHold{userID: a.userID, sid: m.Sid, on: true, acked: true, since: now}
		if s := r.streams[key]; s == nil || len(s.viewers) == 0 {
			h.viewersGoneAt = now
		}
		r.holds[key] = h
		r.dirty = append(r.dirty, key)
		r.ensureSweepLocked()
		log.Info().Int64("user", a.userID).Int64("agent", a.codeID).Str("window", m.WindowID).Msg("remote control adopted")
		r.ctlAllLocked(key, nil, "")
	case m.Sid != h.sid:
		switch {
		case !*m.On && !h.acked && h.prevSid != "" && m.Sid == h.prevSid:
			// The agent let go of the old controller's hold by itself before it answered the new sid: the record is
			// pending again and the 10 s grant timeout starts now.
			h.on, h.prevSid, h.askedAt = false, "", now
			r.ctlAllLocked(key, nil, "")
		case *m.On && adopting && h.detached: // another sid than the record's wins
			a.sendLocked(remoteControlMsg(m.WindowID, false, m.Sid, "", "back"))
		}
		// else: an answer to an older sid (a replaced request): ignored
	case *m.On:
		if !h.offAt.IsZero() { // a Back not delivered (the socket dropped): send it again, never undo it
			h.detached = false
			a.sendLocked(remoteControlMsg(m.WindowID, false, h.sid, "", h.offWhy))
			return
		}
		wasOn := h.on
		h.on, h.detached, h.acked, h.prevSid = true, false, true, ""
		if !wasOn {
			h.since = now
			log.Info().Int64("user", h.userID).Int64("agent", a.codeID).Str("window", m.WindowID).Str("dev", h.dev).
				Msg("remote control on")
		}
		r.ctlAllLocked(key, nil, "")
	default:
		r.endLocked(key, h, why)
	}
}

// onInputDrop is the agent's {"type":"inputDrop"}: forwarded to the controller only.
func (r *remoteHub) onInputDrop(a *remoteAgent, m remoteAgentText) {
	if !remoteWindowRe.MatchString(m.WindowID) || !remoteSidRe.MatchString(m.Sid) || m.Why == nil || !remoteDropWhys[*m.Why] ||
		m.N == nil || *m.N < 1 || *m.N > 10000 {
		r.dropped.Add(1)
		return
	}
	out, _ := json.Marshal(struct {
		Type string `json:"type"`
		Why  string `json:"why"`
		N    int    `json:"n"`
	}{"inputDrop", *m.Why, *m.N})
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.holds[streamKey{a.codeID, m.WindowID}]
	if r.agents[a.codeID] != a || h == nil || h.sid != m.Sid || h.controller == nil || !h.on {
		r.dropped.Add(1)
		return
	}
	h.controller.pushLocked(out)
}

// ── sweep: grant timeout, back timeout, viewers gone, detached records ────────

func (r *remoteHub) sweepHoldsLocked(now time.Time) {
	for key, h := range r.holds {
		a := r.agents[key.codeID]
		switch {
		case !h.acked && h.offAt.IsZero() && !now.Before(h.askedAt.Add(remoteGrantTimeout)):
			if a != nil {
				a.sendLocked(remoteControlMsg(key.window, false, h.sid, "", "timeout"))
			}
			r.endLocked(key, h, "timeout")
		case !h.offAt.IsZero() && !now.Before(h.offAt.Add(remoteGrantTimeout)):
			r.endLocked(key, h, h.offWhy)
		case h.detached && !now.Before(h.detachedAt.Add(remoteDetachKeep)):
			r.endLocked(key, h, "agent_offline")
		case h.offAt.IsZero() && !h.detached && !h.viewersGoneAt.IsZero() && !now.Before(h.viewersGoneAt.Add(remoteViewersGone)):
			if s := r.streams[key]; s != nil && len(s.viewers) > 0 {
				h.viewersGoneAt = time.Time{}
				continue
			}
			if a != nil {
				r.offLocked(a, key, h, "viewers_gone")
			}
		}
	}
}

// ── input ─────────────────────────────────────────────────────────────────────

type remoteEventIn struct {
	K    string   `json:"k"`
	T    *float64 `json:"t"`
	X    *float64 `json:"x"`
	Y    *float64 `json:"y"`
	F    *float64 `json:"f"`
	B    *float64 `json:"b"`
	Mods *float64 `json:"mods"`
	N    *float64 `json:"n"`
	Dx   *float64 `json:"dx"`
	Dy   *float64 `json:"dy"`
	Key  *string  `json:"key"`
	Code *string  `json:"code"`
	Text *string  `json:"text"`
}

type remoteInputIn struct {
	Type   string          `json:"type"`
	Seq    *float64        `json:"seq"`
	Ts     *float64        `json:"ts"`
	Events []remoteEventIn `json:"events"`
}

type remoteEventOut struct {
	K    string   `json:"k"`
	T    int64    `json:"t"`
	X    *float64 `json:"x,omitempty"`
	Y    *float64 `json:"y,omitempty"`
	F    *int64   `json:"f,omitempty"`
	B    *int64   `json:"b,omitempty"`
	Mods *int64   `json:"mods,omitempty"`
	N    *int64   `json:"n,omitempty"`
	Dx   *float64 `json:"dx,omitempty"`
	Dy   *float64 `json:"dy,omitempty"`
	Key  *string  `json:"key,omitempty"`
	Code *string  `json:"code,omitempty"`
	Text *string  `json:"text,omitempty"`
}

type remoteInputOut struct {
	Type     string           `json:"type"`
	WindowID string           `json:"window_id"`
	Sid      string           `json:"sid"`
	Seq      int64            `json:"seq"`
	Ts       int64            `json:"ts"`
	Events   []remoteEventOut `json:"events"`
}

const remoteMaxInt = 1 << 53

// intIn reads an integer-valued number in [lo, hi].
func intIn(p *float64, lo, hi int64) (int64, bool) {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) || *p != math.Trunc(*p) || *p < float64(lo) || *p > float64(hi) {
		return 0, false
	}
	return int64(*p), true
}

func unitIn(p *float64, lo, hi float64) (float64, bool) {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) || *p < lo || *p > hi {
		return 0, false
	}
	return *p, true
}

// textOK: 1–256 runes, no control characters (U+0000–U+001F, U+007F–U+009F) and no line breaks.
func textOK(s string) bool {
	n := utf8.RuneCountInString(s)
	if n < 1 || n > remoteTextRunes {
		return false
	}
	for _, c := range s {
		if c < 0x20 || (c >= 0x7F && c <= 0x9F) || c == 0x2028 || c == 0x2029 || c == utf8.RuneError {
			return false
		}
	}
	return true
}

// convertEvent validates one event against §5.1 and builds its outgoing form; fields of another kind are refused.
func convertEvent(e remoteEventIn) (remoteEventOut, bool) {
	var o remoteEventOut
	t, ok := intIn(e.T, 0, 1000)
	if !ok {
		return o, false
	}
	o.K, o.T = e.K, t
	none := func(ps ...*float64) bool {
		for _, p := range ps {
			if p != nil {
				return false
			}
		}
		return true
	}
	pointer := func() bool {
		x, ok1 := unitIn(e.X, 0, 1)
		y, ok2 := unitIn(e.Y, 0, 1)
		f, ok3 := intIn(e.F, 1, remoteMaxInt)
		if !ok1 || !ok2 || !ok3 {
			return false
		}
		o.X, o.Y, o.F = &x, &y, &f
		return true
	}
	mods := func() bool {
		var m int64
		if e.Mods != nil {
			var ok bool
			if m, ok = intIn(e.Mods, 0, 15); !ok {
				return false
			}
		}
		o.Mods = &m
		return true
	}
	noStrings := e.Key == nil && e.Code == nil && e.Text == nil
	switch e.K {
	case "move":
		return o, none(e.B, e.Mods, e.N, e.Dx, e.Dy) && noStrings && pointer()
	case "down", "up":
		b, ok := intIn(e.B, 0, 0)
		if !ok || !none(e.N, e.Dx, e.Dy) || !noStrings || !pointer() || !mods() {
			return o, false
		}
		o.B = &b
		return o, true
	case "wheel":
		if !none(e.B) || !noStrings || !pointer() || !mods() {
			return o, false
		}
		if e.N != nil {
			n, ok := intIn(e.N, -10, 10)
			if !ok || n == 0 || e.Dx != nil || e.Dy != nil {
				return o, false
			}
			o.N = &n
			return o, true
		}
		dx, ok1 := unitIn(e.Dx, -2, 2)
		dy, ok2 := unitIn(e.Dy, -2, 2)
		o.Dx, o.Dy = &dx, &dy
		return o, ok1 && ok2
	case "keydown", "keyup":
		if !none(e.X, e.Y, e.F, e.B, e.N, e.Dx, e.Dy) || e.Text != nil || e.Key == nil {
			return o, false
		}
		if n := utf8.RuneCountInString(*e.Key); n < 1 || n > remoteKeyChars {
			return o, false
		}
		code := ""
		if e.Code != nil {
			code = *e.Code
		}
		if !remoteCodeRe.MatchString(code) || !mods() {
			return o, false
		}
		key := *e.Key
		o.Key, o.Code = &key, &code
		return o, true
	case "text":
		if !none(e.X, e.Y, e.F, e.B, e.Mods, e.N, e.Dx, e.Dy) || e.Key != nil || e.Code != nil || e.Text == nil || !textOK(*e.Text) {
			return o, false
		}
		txt := *e.Text
		o.Text = &txt
		return o, true
	}
	return o, false
}

// parseRemoteInput validates an input message (§5.1) and returns the outgoing message without window and sid.
func parseRemoteInput(data []byte) (remoteInputOut, bool) {
	var out remoteInputOut
	var in remoteInputIn
	if len(data) > remoteInputMax || json.Unmarshal(data, &in) != nil || in.Type != "input" {
		return out, false
	}
	seq, ok1 := intIn(in.Seq, 1, remoteMaxInt)
	ts, ok2 := intIn(in.Ts, 0, remoteMaxInt)
	if !ok1 || !ok2 || len(in.Events) < 1 || len(in.Events) > remoteInputEvents {
		return out, false
	}
	var last int64
	for _, e := range in.Events {
		o, ok := convertEvent(e)
		if !ok || o.T < last {
			return out, false
		}
		last = o.T
		out.Events = append(out.Events, o)
	}
	out.Type, out.Seq, out.Ts = "input", seq, ts
	return out, true
}

// remoteInput handles one input message of viewer v; false = close the viewer with 1008 (flood).
func (r *remoteHub) remoteInput(v *remoteViewer, data []byte) bool {
	now := time.Now() // a rate is real time
	n := v.inRate.add(now)
	r.inMsgs.Add(1)
	switch {
	case n > remoteInputFlood:
		return false
	case n > remoteInputRate:
		r.inDrop[dropRate].Add(1)
		return true
	case len(data) > remoteInputMax:
		r.inDrop[dropSize].Add(1)
		return true
	}
	out, ok := parseRemoteInput(data)
	if !ok || out.Seq <= v.lastSeq || out.Ts < v.lastTs {
		r.inDrop[dropSchema].Add(1)
		return true
	}
	v.lastSeq, v.lastTs = out.Seq, out.Ts
	out.WindowID = v.key.window
	r.mu.Lock()
	defer r.mu.Unlock()
	h, a := r.holds[v.key], r.agents[v.key.codeID]
	if h == nil || !h.on || h.controller != v || h.detached || a == nil || r.protos[v.key.codeID] < remoteControlProto {
		r.inDrop[dropNotController].Add(1)
		return true
	}
	if len(a.out) >= remoteInputFIFOCap {
		r.inDrop[dropQueue].Add(1)
		return true
	}
	out.Sid = h.sid
	b, _ := json.Marshal(out)
	h.msgs++
	h.events += int64(len(out.Events))
	a.sendLocked(b)
	return true
}

// ctlAllowed is the viewer's budget of take / back messages: 2 per second, more are dropped.
func (r *remoteHub) ctlAllowed(v *remoteViewer) bool {
	now := time.Now()
	return v.ctlRate.add(now) <= remoteCtlRate
}

// holdCount is the number of hold records (/metrics).
func (r *remoteHub) holdCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.holds)
}

// ensureSweepLockedIfHolds starts the sweep loop when a hold record exists (its timers need it).
func (r *remoteHub) ensureSweepLockedIfHolds() {
	if len(r.holds) > 0 {
		r.ensureSweepLocked()
	}
}

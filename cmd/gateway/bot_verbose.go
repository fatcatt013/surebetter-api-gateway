package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The verbose log (contract 2026-12-05-bot-verbose-log-contract.md, gateway part §1, §2, §3, §5): a per-agent switch
// (bot_agents.verbose_until, Unix ms; 0 or past = off) that makes a protocol-11 agent post verbose log lines
// ("verbose": true) and makes the gateway log its auto-mode decisions for that agent. Every reader compares the stored
// time with now: nothing switches it off. The stored times are cached in memory (verboseState, loaded at start by
// loadVerbose, written by the PUT), so the hot paths (a log post, an auto evaluation) never read the database for it.

// verboseProto is the agent protocol that gets {"type":"verbose","until"} (on the PUT and on its socket's first
// protocol-11 status).
const verboseProto = 11

const (
	// verboseGrace: a verbose line arriving this long after the switch ended (or was turned off) is still stored (lines
	// in flight).
	verboseGrace = 60 * time.Second
	// verboseCapWindow: the cap's rolling window.
	verboseCapWindow = time.Hour
	// verboseRetention: verbose lines and verbose screenshots are pruned after it (ordinary ones keep botRetention).
	verboseRetention = 48 * time.Hour
	// verboseSummaryEvery: the auto-mode summary line's period.
	verboseSummaryEvery = time.Minute
	// maxVerboseDetailBytes: a verbose line's detail (any JSON object, kept as sent) after compaction.
	maxVerboseDetailBytes = 4000
	// maxVerboseBody: the PUT body.
	maxVerboseBody = 1 << 10
)

// verboseCap is the most verbose lines an agent may post per rolling hour (a var so a test can lower it).
var verboseCap = 3000

// verboseMinutes are the PUT's accepted durations (0 = off).
var verboseMinutes = map[int]bool{0: true, 60: true, 180: true, 360: true}

// verboseShotSuffix names a screenshot uploaded with ?verbose=1 (<id>.v.jpg next to the ordinary <id>.jpg): prune
// removes those after verboseRetention.
const verboseShotSuffix = ".v.jpg"

// verboseState is the verbose switch's memory. mu is a leaf lock: it may be taken under botHub.mu, never the other
// way round, and nothing else is locked or read from the database while it is held. putMu orders the PUT's database
// write and cache update.
type verboseState struct {
	mu     sync.Mutex
	loaded bool                      // loadVerbose read the database once
	until  map[int64]map[int64]int64 // user id → code id → stored verbose_until
	caps   map[int64]*verboseCapLog  // code id → its accepted verbose lines of the last hour
	summ   map[int64]*verboseSumm    // user id → the auto summary's last snapshot (a user with a verbose agent on)
	// summing is len(summ), read without mu by the auto evaluation (most users never have a verbose agent).
	summing atomic.Int32
	putMu   sync.Mutex
}

// verboseCapLog is one agent's accepted verbose lines (arrival, Unix ms, oldest first) and the last cap line's time.
type verboseCapLog struct {
	times   []int64
	notedAt int64
}

// verboseSumm is one user's auto summary state: the totals at the last summary, when it was, and the arbs seen and
// passed since (distinct arb keys).
type verboseSumm struct {
	at         int64
	base       autoTotals
	arbs       map[string]bool
	passedArbs map[string]bool
}

func newVerboseState() *verboseState {
	return &verboseState{until: map[int64]map[int64]int64{}, caps: map[int64]*verboseCapLog{}, summ: map[int64]*verboseSumm{}}
}

// loadVerbose fills the cache from the database once (call without botHub.mu): every agent whose switch ends after
// now − grace. An entry the PUT wrote meanwhile is kept. A read error is logged and retried on the next call.
func (b *botHub) loadVerbose() {
	v := b.verbose
	v.mu.Lock()
	loaded := v.loaded
	v.mu.Unlock()
	if loaded || b.acc == nil {
		return
	}
	rows, err := b.acc.VerboseBotAgents(b.now().Add(-verboseGrace).UnixMilli())
	if err != nil {
		log.Error().Err(err).Msg("bot verbose: reading the agents' switches failed")
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, a := range rows {
		if _, ok := v.until[a.UserID][a.CodeID]; !ok {
			v.setLocked(a.UserID, a.CodeID, a.Until)
		}
	}
	v.loaded = true
}

func (v *verboseState) setLocked(userID, codeID, until int64) {
	if v.until[userID] == nil {
		v.until[userID] = map[int64]int64{}
	}
	v.until[userID][codeID] = until
}

// stored is codeID's stored verbose_until (0 = none).
func (v *verboseState) stored(userID, codeID int64) int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.until[userID][codeID]
}

// activeUntil is codeID's verbose_until while it is on at nowMs, else 0 (what the agent and the app are told).
func (v *verboseState) activeUntil(userID, codeID, nowMs int64) int64 {
	if u := v.stored(userID, codeID); u > nowMs {
		return u
	}
	return 0
}

// activeCodes are userID's agents with verbose on at nowMs, by code id.
func (v *verboseState) activeCodes(userID, nowMs int64) []int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []int64
	for code, u := range v.until[userID] {
		if u > nowMs {
			out = append(out, code)
		}
	}
	slices.Sort(out)
	return out
}

// accept counts n verbose lines codeID posts at nowMs against its switch and its cap: how many of them may be stored
// (0 while off and past the grace), and, when some are dropped by the cap and no cap line was stored in the last
// hour, the time the cap frees a line again (capUntil > 0: store the cap line).
func (v *verboseState) accept(userID, codeID int64, n int, nowMs int64) (k int, capUntil int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if n == 0 || nowMs >= v.until[userID][codeID]+verboseGrace.Milliseconds() {
		return 0, 0
	}
	c := v.caps[codeID]
	if c == nil {
		c = &verboseCapLog{}
		v.caps[codeID] = c
	}
	window := verboseCapWindow.Milliseconds()
	i := 0
	for i < len(c.times) && c.times[i] <= nowMs-window {
		i++
	}
	c.times = c.times[i:]
	k = min(n, max(verboseCap-len(c.times), 0))
	for range k {
		c.times = append(c.times, nowMs)
	}
	if k < n && nowMs-c.notedAt >= window {
		c.notedAt = nowMs
		capUntil = nowMs + window
		if len(c.times) > 0 {
			capUntil = c.times[0] + window
		}
	}
	return k, capUntil
}

// refund takes back the last k lines accept counted for codeID (they were not stored).
func (v *verboseState) refund(codeID int64, k int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if c := v.caps[codeID]; c != nil && k > 0 {
		c.times = c.times[:max(len(c.times)-k, 0)]
	}
}

// forget drops the cap logs with nothing in the last hour, and the switches that ended over the grace ago.
func (v *verboseState) forget(now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	nowMs := now.UnixMilli()
	window := verboseCapWindow.Milliseconds()
	for code, c := range v.caps {
		if (len(c.times) == 0 || c.times[len(c.times)-1] <= nowMs-window) && c.notedAt <= nowMs-window {
			delete(v.caps, code)
		}
	}
	for user, codes := range v.until {
		for code, u := range codes {
			if u+verboseGrace.Milliseconds() <= nowMs {
				delete(codes, code)
			}
		}
		if len(codes) == 0 {
			delete(v.until, user)
		}
	}
}

// forgetCode drops a revoked code's switch and cap.
func (v *verboseState) forgetCode(codeID int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.caps, codeID)
	for user, codes := range v.until {
		delete(codes, codeID)
		if len(codes) == 0 {
			delete(v.until, user)
		}
	}
}

// verboseMsg is the {"type":"verbose","until"} message.
func verboseMsg(until int64) []byte {
	return []byte(fmt.Sprintf(`{"type":"verbose","until":%d}`, until))
}

// sendVerboseLocked sends {"type":"verbose","until"} to codeID's bot socket when it is online with protocol 11 or
// later. b.mu must be held.
func (b *botHub) sendVerboseLocked(userID, codeID, until int64) {
	if p := b.presenceLocked(userID, codeID); p != nil && p.proto >= verboseProto {
		if !p.client.trySend(verboseMsg(until)) {
			log.Warn().Int64("user", userID).Int64("code", codeID).Msg("bot verbose not sent: socket does not take it")
		}
	}
}

// handlePutVerbose is PUT /api/me/bot/agents/{agentId}/verbose {"minutes": 0|60|180|360}: verbose on for that long
// from now, or off (0). Answers {"verboseUntil": ms} (0 for off), tells the agent ({"type":"verbose","until"},
// protocol 11) and the app ({"type":"bot"}). Off stores the earlier of the stored time and now, so lines in flight keep
// their grace. 404 unknown_agent (checked first; a bot code that never connected has no agent row); 400 bad_verbose.
func (b *botHub) handlePutVerbose(w http.ResponseWriter, r *http.Request) {
	codeID, ok := b.limitAgent(w, r)
	if !ok {
		return
	}
	var in struct {
		Minutes *int `json:"minutes"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxVerboseBody))
	if err := dec.Decode(&in); err != nil || dec.More() || in.Minutes == nil || !verboseMinutes[*in.Minutes] {
		accounts.WriteError(w, http.StatusBadRequest, "bad_verbose")
		return
	}
	b.loadVerbose()
	userID := principalOf(r).UserID
	v := b.verbose
	v.putMu.Lock()
	nowMs := b.now().UnixMilli()
	until, stored := int64(0), int64(0)
	if *in.Minutes > 0 {
		until = nowMs + int64(*in.Minutes)*time.Minute.Milliseconds()
		stored = until
	} else {
		stored = min(v.stored(userID, codeID), nowMs)
	}
	found, err := b.acc.SetBotAgentVerbose(userID, codeID, stored)
	if err == nil && found {
		v.mu.Lock()
		v.setLocked(userID, codeID, stored)
		v.mu.Unlock()
	}
	v.putMu.Unlock()
	if err != nil {
		log.Error().Err(err).Msg("bot verbose save failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	if !found {
		accounts.WriteError(w, http.StatusNotFound, "unknown_agent")
		return
	}
	log.Info().Int64("user", userID).Int64("code", codeID).Int("minutes", *in.Minutes).Msg("bot verbose switched")
	b.mu.Lock()
	b.sendVerboseLocked(userID, codeID, until)
	b.mu.Unlock()
	b.changed(userID)
	accounts.WriteJSON(w, http.StatusOK, map[string]int64{"verboseUntil": until})
}

// verboseDetailOf is a verbose line's detail: any JSON object, compacted ("" for none or {}). false: not an object or
// over maxVerboseDetailBytes.
func verboseDetailOf(raw json.RawMessage) (string, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return "", true
	}
	var obj map[string]json.RawMessage
	if t[0] != '{' || json.Unmarshal(t, &obj) != nil {
		return "", false
	}
	if len(obj) == 0 {
		return "", true
	}
	var buf bytes.Buffer
	if json.Compact(&buf, t) != nil || buf.Len() > maxVerboseDetailBytes {
		return "", false
	}
	return buf.String(), true
}

// verboseFilter applies codeID's switch and cap to the verbose lines of a validated batch: kept while on (plus the
// grace) up to the cap, in order; the others dropped. A cap that drops lines adds the cap line (once per hour). kept
// is how many lines accept counted (refund them if the batch is not stored).
func (b *botHub) verboseFilter(userID, codeID int64, lines []accounts.BotLogLine, now time.Time) (out []accounts.BotLogLine, kept int) {
	n := 0
	for _, l := range lines {
		if l.Verbose {
			n++
		}
	}
	if n == 0 {
		return lines, 0
	}
	k, capUntil := b.verbose.accept(userID, codeID, n, now.UnixMilli())
	out = make([]accounts.BotLogLine, 0, len(lines)-n+k+1)
	left := k
	for _, l := range lines {
		if l.Verbose {
			if left == 0 {
				continue
			}
			left--
		}
		out = append(out, l)
	}
	if capUntil > 0 {
		out = append(out, accounts.BotLogLine{TS: now.UnixMilli(), Level: "info", Step: "verbose", Verbose: true,
			Msg: "verbose cap reached · lines dropped until " + time.UnixMilli(capUntil).In(prague).Format("15:04")})
		log.Warn().Int64("user", userID).Int64("code", codeID).Msg("bot verbose cap reached")
	}
	return out, k
}

// ── auto-mode decisions (§5) ─────────────────────────────────────────────────

// autoTotals are a user's evaluation totals since the gateway started (never reset: neither by the Prague day nor by
// clearing the skip log), counted where the skip log counts; the verbose summary is their per-minute difference.
type autoTotals struct {
	checks    int64            // evaluations (stage 1 reached)
	passed    int64            // that passed stage 1
	wouldSend int64            // would_send evaluations
	sent      int64            // orders sent
	skips     map[string]int64 // reason code → evaluations that failed there (both stages)
}

func (t autoTotals) clone() autoTotals {
	c := t
	c.skips = make(map[string]int64, len(t.skips))
	for k, n := range t.skips {
		c.skips[k] = n
	}
	return c
}

// noteArb records an evaluated arb (passed: it passed stage 1) for userID's next summary, while one is being kept.
func (v *verboseState) noteArb(userID int64, key string, passed bool) {
	if v.summing.Load() == 0 {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if s := v.summ[userID]; s != nil {
		s.arbs[key] = true
		if passed {
			s.passedArbs[key] = true
		}
	}
}

// summaryDue is userID's summary at now from its totals: the first call keeps a baseline (no line); later, every
// verboseSummaryEvery, the difference from the last one (ok) and a new baseline. keep false (no verbose agent on any
// more) forgets the user's state.
func (v *verboseState) summaryDue(userID int64, tot autoTotals, nowMs int64, keep bool) (d autoSummaryDelta, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	defer func() { v.summing.Store(int32(len(v.summ))) }()
	s := v.summ[userID]
	if !keep {
		delete(v.summ, userID)
		return d, false
	}
	if s == nil {
		v.summ[userID] = &verboseSumm{at: nowMs, base: tot, arbs: map[string]bool{}, passedArbs: map[string]bool{}}
		return d, false
	}
	if nowMs-s.at < verboseSummaryEvery.Milliseconds() {
		return d, false
	}
	d = autoSummaryDelta{Arbs: len(s.arbs), PassedArbs: len(s.passedArbs), Checks: tot.checks - s.base.checks,
		Passed: tot.passed - s.base.passed, Sent: tot.sent - s.base.sent, WouldSend: tot.wouldSend - s.base.wouldSend,
		Skipped: map[string]int64{}}
	for k, n := range tot.skips {
		if x := n - s.base.skips[k]; x > 0 {
			d.Skipped[k] = x
		}
	}
	s.at, s.base, s.arbs, s.passedArbs = nowMs, tot, map[string]bool{}, map[string]bool{}
	return d, true
}

// autoSummaryDelta is one minute of a user's auto evaluations: the summary line's detail.
type autoSummaryDelta struct {
	Arbs       int              `json:"arbs"`       // distinct arbs evaluated
	PassedArbs int              `json:"passedArbs"` // distinct arbs that passed stage 1 (the rules)
	Checks     int64            `json:"checks"`     // evaluations (each arb is evaluated every second and on each change)
	Passed     int64            `json:"passed"`     // evaluations that passed stage 1
	Sent       int64            `json:"sent"`
	WouldSend  int64            `json:"wouldSend"`
	Skipped    map[string]int64 `json:"skipped"` // reason code → evaluations
}

// msg is the summary line: `auto · 38 arbs seen · 4 passed rules · 1 sent · 2280 checks · skipped: profit_min 1200,
// books 600` (would send only when there were any; reasons by count, then by code; skipped left out when empty).
func (d autoSummaryDelta) msg() string {
	s := fmt.Sprintf("auto · %d arbs seen · %d passed rules · %d sent", d.Arbs, d.PassedArbs, d.Sent)
	if d.WouldSend > 0 {
		s += fmt.Sprintf(" · %d would send", d.WouldSend)
	}
	s += fmt.Sprintf(" · %d checks", d.Checks)
	type rc struct {
		code string
		n    int64
	}
	var rs []rc
	for k, n := range d.Skipped {
		rs = append(rs, rc{k, n})
	}
	slices.SortFunc(rs, func(a, b rc) int {
		if a.n != b.n {
			return cmp.Compare(b.n, a.n)
		}
		return strings.Compare(a.code, b.code)
	})
	if len(rs) > 0 {
		parts := make([]string, len(rs))
		for i, r := range rs {
			parts[i] = fmt.Sprintf("%s %d", r.code, r.n)
		}
		s += " · skipped: " + strings.Join(parts, ", ")
	}
	return truncRunes(s, 500)
}

// verboseTick stores each due auto summary (from tick, without botHub.mu): for every user with a verbose agent on and
// auto mode running, one line per such agent every verboseSummaryEvery.
func (b *botHub) verboseTick() {
	b.loadVerbose()
	now := b.now()
	nowMs := now.UnixMilli()
	v := b.verbose
	v.mu.Lock()
	users := map[int64]bool{}
	for user := range v.summ {
		users[user] = false
	}
	for user, codes := range v.until {
		for _, u := range codes {
			if u > nowMs {
				users[user] = true
			}
		}
	}
	v.mu.Unlock()
	if len(users) == 0 {
		return
	}
	running := map[int64]bool{}
	b.mu.Lock()
	for user := range users {
		running[user] = b.auto.users[user]
	}
	b.mu.Unlock()
	ids := make([]int64, 0, len(users))
	for user := range users {
		ids = append(ids, user)
	}
	slices.Sort(ids)
	for _, user := range ids {
		d, ok := v.summaryDue(user, b.auto.totalsOf(user), nowMs, users[user])
		if !ok || !running[user] || b.acc == nil {
			continue
		}
		detail := mustJSON(d)
		for _, code := range v.activeCodes(user, nowMs) {
			line := accounts.BotLogLine{TS: nowMs, Level: "info", Step: "auto", Msg: d.msg(), Detail: detail, Verbose: true}
			if err := b.acc.AddBotLogs(user, code, []accounts.BotLogLine{line}); err != nil {
				log.Error().Err(err).Int64("user", user).Msg("bot verbose: auto summary insert failed")
			}
		}
	}
}

// autoVerboseDetail is a stage-2 auto line's detail.
type autoVerboseDetail struct {
	Kind      string       `json:"kind"`
	Reason    string       `json:"reason,omitempty"`
	ArbKey    string       `json:"arbKey"`
	Match     string       `json:"match"`
	Market    string       `json:"market"`
	Sport     string       `json:"sport"`
	Live      bool         `json:"live"`
	ProfitPct float64      `json:"profitPct"`
	Legs      []autoLogLeg `json:"legs"`
}

// verboseAutoLineLocked queues one verbose line per verbose agent of userID for a new skip-log line (a stage-2 skip,
// would_send or sent: one per arb life and reason, like the skip log; a repeat counts up there and writes nothing
// here). b.mu must be held.
func (b *botHub) verboseAutoLineLocked(userID int64, line autoLogLine, now time.Time, fx *effects) {
	if b.acc == nil {
		return
	}
	codes := b.verbose.activeCodes(userID, now.UnixMilli())
	if len(codes) == 0 {
		return
	}
	detail := mustJSON(autoVerboseDetail{Kind: line.Kind, Reason: line.Reason, ArbKey: line.ArbKey, Match: line.Match, Market: line.Market,
		Sport: line.Sport, Live: line.Live, ProfitPct: line.ProfitPct, Legs: slices.Clone(line.Legs)})
	l := accounts.BotLogLine{TS: now.UnixMilli(), Level: "info", Step: "auto", OrderID: line.OrderID, Msg: truncRunes(line.Text+" · "+line.ArbKey, 500),
		Detail: detail, Verbose: true}
	for _, code := range codes {
		fx.write(func() error { return b.acc.AddBotLogs(userID, code, []accounts.BotLogLine{l}) })
	}
}

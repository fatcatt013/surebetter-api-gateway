package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
)

// Event is one arb-hub transition: an upsert (apply) or a removal (explicit or evicted).
type Event struct {
	Key     string // gateway oppStateKey
	Arb     Arb
	Removed bool
	Evicted bool // with Removed: the hub evicted it (no update for its TTL) rather than the engine removing it
}

type enqueuer interface{ Enqueue(Job) }

// Options tune the notifier; zero values get defaults.
type Options struct {
	EditInterval   time.Duration // TELEGRAM_EDIT_INTERVAL_S (default 10s)
	ReconcileEvery time.Duration // default 30s
	StartupGrace   time.Duration // no reconcile before this; EVICTION_TTL_S + 5s (default 125s)
	SendPause      time.Duration // pause new sends after a permanent send failure (default 60s)
	// GoneDeleteAfter: a gone arb's message shows GONE this long, then is deleted. 0 deletes it at
	// once without the GONE edit (TELEGRAM_GONE_DELETE_AFTER_S). With the config's keep_messages on, it
	// shows GONE and stays until keep_messages is switched off (or it is too old to delete).
	GoneDeleteAfter time.Duration
	Present         func(key string) bool // is the arb still in the gateway's hub? (hub.Has)
	Now             func() time.Time
	Stats           Recorder // nil: no statistics
}

// Status is GET /api/telegram/status.
type Status struct {
	Configured  bool   `json:"configured"`
	Enabled     bool   `json:"enabled"`
	PresetName  string `json:"preset_name"`
	Tracked     int64  `json:"tracked"`
	Kept        int64  `json:"kept"` // ended messages still in the chat (GONE, delete pending or kept)
	SentTotal   int64  `json:"sent_total"`
	EditsTotal  int64  `json:"edits_total"`
	LastSentAt  int64  `json:"last_sent_at"`
	LastError   string `json:"last_error"`
	LastErrorAt int64  `json:"last_error_at"`
}

type entryState int

const (
	stateSending entryState = iota // sendMessage in flight, no message id yet
	stateLive
	stateGone // GONE edit (or, with GoneDeleteAfter 0, the delete) queued
)

type entry struct {
	Tracked
	state   entryState
	removed bool   // a Remove arrived while the send was in flight
	dirty   bool   // a change waits for the edit interval
	text    string // text of the in-flight send

	sent      Arb    // the arb the in-flight send rendered (its stats row)
	userID    int64  // the config's updated_by at send time
	endAt     int64  // with removed: when the arb ended, for its stats row
	endReason string // with removed: why
	restored  bool   // loaded at start and not seen since: an absence says nothing about when it ended

	resume *endedRun // the in-flight send continues this ended run (its stats row is reopened, not a new one)
}

// ResumeGrace: an arb that ended and comes back under the same key with the same legs (the set of
// bookmaker:outcome_id of the arb as the preset's books play it) within this time of its end is the
// same opportunity. Its message continues — the GONE message is edited back to live, or, when it was
// already deleted, a new message is sent — and its stats row is reopened instead of a new row. A live arb
// whose legs went quiet for the hub's eviction TTL (8 s) or whose engine run was cut by a removal comes
// back within seconds; 5 minutes covers that with room and is still far shorter than any real
// re-detection of a new price. See surebetter-common/docs/telegram-stats.md.
const ResumeGrace = 5 * time.Minute

// endedRun is the last ended message of a key, kept ResumeGrace for a comeback of the same arb.
type endedRun struct {
	Tracked           // the message as it ended (id, send time, run start, peak, bankroll, preset)
	at      time.Time // when the arb ended
	legs    string    // legSet of the arb it ended with
}

// legSet is an arb's identity for ResumeGrace: its legs' bookmaker:outcome_id, sorted.
func legSet(a Arb) string {
	legs := make([]string, len(a.Stakes))
	for i, s := range a.Stakes {
		legs[i] = s.Bookmaker + ":" + s.OutcomeID
	}
	slices.Sort(legs)
	return strings.Join(legs, ",")
}

// continued is a as the message shows it: a message that continued an earlier run shows (and ages) the
// run from its start.
func (e *entry) continued(a Arb) Arb {
	if e.RunStart != 0 && (a.FirstSeen() == 0 || a.FirstSeen() > e.RunStart) {
		a.FirstDetectedAt = e.RunStart
	}
	return a
}

// fade is a message already edited to GONE; it is deleted GoneDeleteAfter later, or, with keep_messages on,
// once keep_messages is switched off.
type fade struct {
	Tracked
	queued bool
}

const fadePrefix = "gone:"

// deletableFor is how long after its send Telegram lets a bot delete a message (48 h). A kept message older
// than this is forgotten: it stays in the chat for good.
const deletableFor = 48 * time.Hour

// orphanProbeMax bounds how many message ids after an ambiguous send are probed. One ambiguous
// send posts at most one orphan (sends are not retried); the slack covers a few in a row.
const orphanProbeMax = 10

const orphanPrefix = "orphan:"

// Notifier owns the per-arb lifecycle. handle/onResult/tick/reconcile run only on the Run goroutine.
type Notifier struct {
	store  Store
	out    enqueuer
	render *Renderer
	opts   Options

	events  chan Event
	results chan Result

	cfgMu sync.RWMutex
	cfg   BotConfig

	seen       map[string]Arb // last-seen arb per key still in the hub (min-age / enable candidates)
	tracked    map[string]*entry
	fading     map[string]*fade    // "gone:<message_id>" → a GONE message waiting for its delete
	ended      map[string]endedRun // key → its last ended message, for ResumeGrace
	startedAt  time.Time
	pauseUntil time.Time

	// Orphan recovery. A send that timed out may have been posted without us learning its id.
	// Channel message ids are sequential, so it lies between the last id we know (maxMsgID at the
	// failure) and the id of the next successful send; probeOrphans closes whatever is ours there.
	maxMsgID     int64  // highest message id this bot is known to have posted
	suspectAfter int64  // >0: an ambiguous send may have posted an id above this
	suspect      *entry // the arb of that send, for the orphan's GONE text

	trackedN, keptN, sentN, editsN, errorsN, droppedN atomic.Int64

	stMu       sync.Mutex
	lastSentAt int64
	lastErr    string
	lastErrAt  int64
}

func NewNotifier(store Store, out enqueuer, render *Renderer, opts Options) *Notifier {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.EditInterval <= 0 {
		opts.EditInterval = 10 * time.Second
	}
	if opts.ReconcileEvery <= 0 {
		opts.ReconcileEvery = 30 * time.Second
	}
	if opts.StartupGrace <= 0 {
		opts.StartupGrace = 125 * time.Second
	}
	if opts.SendPause <= 0 {
		opts.SendPause = 60 * time.Second
	}
	if opts.Present == nil {
		opts.Present = func(string) bool { return true }
	}
	return &Notifier{
		store: store, out: out, render: render, opts: opts,
		events: make(chan Event, 1024), results: make(chan Result, 256),
		seen: map[string]Arb{}, tracked: map[string]*entry{}, fading: map[string]*fade{}, ended: map[string]endedRun{}, startedAt: opts.Now(),
	}
}

// Observe hands an event to the notifier without ever blocking the hub; it drops on overflow.
func (n *Notifier) Observe(ev Event) {
	select {
	case n.events <- ev:
	default:
		n.droppedN.Add(1)
	}
}

// Deliver is the outbox result callback.
func (n *Notifier) Deliver(r Result) { n.results <- r }

// Load reads config and tracked messages. Call before Run.
func (n *Notifier) Load(ctx context.Context) error {
	cfg, err := n.store.LoadConfig(ctx)
	if err != nil {
		return fmt.Errorf("telegram config: %w", err)
	}
	cfg.Normalize()
	if !slices.Contains(botMatchStates, cfg.Filter.MatchState) {
		// an auto-mode-only value (only_interrupted, stored on 2026-12-01 before it became one): the bot reads it as all
		cfg.Filter.MatchState = "all"
	}
	n.cfgMu.Lock()
	n.cfg = cfg
	n.cfgMu.Unlock()
	msgs, err := n.store.LoadMessages(ctx)
	if err != nil {
		return fmt.Errorf("telegram messages: %w", err)
	}
	now := n.opts.Now()
	for key, t := range msgs {
		n.maxMsgID = max(n.maxMsgID, t.MessageID)
		if now.Sub(time.UnixMilli(t.SentAt)) > deletableFor {
			_ = n.store.DeleteMessage(ctx, key)
			continue
		}
		if strings.HasPrefix(key, fadePrefix) {
			n.fading[key] = &fade{Tracked: t}
			continue
		}
		n.tracked[key] = &entry{Tracked: t, state: stateLive, restored: true}
	}
	n.trackedN.Store(int64(len(n.tracked)))
	n.keptN.Store(int64(len(n.fading)))
	if n.opts.Stats != nil {
		keep := make([]int64, 0, len(n.tracked))
		for _, e := range n.tracked {
			keep = append(keep, e.MessageID)
		}
		slices.Sort(keep)
		n.opts.Stats.RecordSweep(keep)
	}
	n.startedAt = now
	return nil
}

// Run is the notifier's event loop.
func (n *Notifier) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	rec := time.NewTicker(n.opts.ReconcileEvery)
	defer rec.Stop()
	for {
		select {
		case ev := <-n.events:
			n.handle(ctx, ev, n.opts.Now())
		case r := <-n.results:
			n.onResult(ctx, r, n.opts.Now())
		case <-tick.C:
			n.tick(n.opts.Now())
		case <-rec.C:
			n.reconcile(n.opts.Now())
		case <-ctx.Done():
			return
		}
	}
}

func (n *Notifier) handle(_ context.Context, ev Event, now time.Time) {
	if ev.Removed {
		delete(n.seen, ev.Key)
		if e := n.tracked[ev.Key]; e != nil {
			reason := EndRemoved
			if ev.Evicted {
				reason = EndEvicted
			}
			n.goGone(ev.Key, e, now, reason)
		}
		return
	}
	n.seen[ev.Key] = ev.Arb
	e := n.tracked[ev.Key]
	if e == nil {
		n.maybeSend(ev.Key, ev.Arb, now)
		return
	}
	if e.state == stateGone {
		return
	}
	// A posted arb shows the prices the preset's bookmakers can play. When they no longer make
	// it an arb (an outcome lost its last price at those books, or the re-picked profit is ≤ 0),
	// it ended for this preset, like an engine removal.
	a, ok := ForBooks(ev.Arb, n.Config().Filter)
	if fs := ev.Arb.FirstSeen(); e.FirstDetectedAt != 0 && fs != 0 && fs != e.FirstDetectedAt {
		// The engine re-detected it: the old opportunity ended without a removal reaching us. With
		// the same legs it is the same arb back within the hub's eviction TTL (else the hub would have
		// dropped it), well inside ResumeGrace: the message continues. Not for a message restored at
		// start: the gap may be the whole downtime.
		if !ok || e.restored || legSet(a) != legSet(e.Arb) {
			n.goGone(ev.Key, e, now, EndRedetected)
			return
		}
		e.RunStart = e.runStart()
		e.FirstDetectedAt = fs
	}
	if !ok {
		n.goGone(ev.Key, e, now, EndRemoved)
		return
	}
	e.restored = false
	a = e.continued(a)
	e.Arb = a
	if a.ProfitPct > e.PeakProfit {
		e.PeakProfit = a.ProfitPct
	}
	if e.state == stateLive {
		n.maybeEdit(ev.Key, e, now)
	}
}

func (n *Notifier) view(e *entry, now time.Time, gone bool) View {
	return View{Arb: e.Arb, Bankroll: e.Bankroll, PresetName: e.PresetName, Now: now, Gone: gone, GoneAt: now, PeakProfit: e.PeakProfit}
}

func (n *Notifier) maybeSend(key string, a Arb, now time.Time) {
	if now.Before(n.pauseUntil) {
		return
	}
	cfg := n.Config()
	if !cfg.Enabled || cfg.Preset == nil {
		return
	}
	engineFirst := a.FirstSeen()
	prev := n.resumable(key, a, cfg.Filter, now)
	if prev != nil && prev.runStart() != 0 {
		a.FirstDetectedAt = prev.runStart() // the run continues: the min age and "found" count from its start
	}
	a, ok := Select(a, cfg.Filter, cfg.Bankroll, now.UnixMilli())
	if !ok {
		return
	}
	delete(n.ended, key)
	if prev != nil && n.reclaim(key, prev, a, engineFirst, now) {
		return
	}
	e := &entry{
		Tracked: Tracked{FirstDetectedAt: engineFirst, PeakProfit: a.ProfitPct, Arb: a, Bankroll: cfg.Bankroll, PresetName: cfg.Preset.Name},
		state:   stateSending,
		sent:    a,
		userID:  cfg.UpdatedBy,
	}
	if prev != nil {
		// Its GONE message is no longer in the chat (deleted at once, or its delete is under way):
		// a new message, but the run's stats row continues.
		e.RunStart, e.PeakProfit, e.resume = prev.runStart(), max(a.ProfitPct, prev.PeakProfit), prev
	}
	e.text = n.render.Render(n.view(e, now, false))
	n.tracked[key] = e
	n.trackedN.Add(1)
	n.out.Enqueue(Job{Kind: JobSend, Key: key, Text: e.text})
}

// resumable is key's last ended message when a (as the preset's books play it) is the same arb back
// within ResumeGrace, else nil.
func (n *Notifier) resumable(key string, a Arb, f Filter, now time.Time) *endedRun {
	prev, ok := n.ended[key]
	if !ok || now.Sub(prev.at) > ResumeGrace {
		return nil
	}
	if b, ok := ForBooks(a, f); !ok || legSet(b) != prev.legs {
		return nil
	}
	return &prev
}

// reclaim continues prev's message when it is still in the chat (GONE, kept or waiting for its delete):
// it is edited back to live with a, tracked under key again and its stats row reopened. false when the
// message is gone or its delete is already queued.
func (n *Notifier) reclaim(key string, prev *endedRun, a Arb, engineFirst int64, now time.Time) bool {
	fk := fadePrefix + strconv.FormatInt(prev.MessageID, 10)
	if f := n.fading[fk]; f == nil || f.queued {
		return false
	}
	n.forgetFade(context.Background(), fk)
	t := prev.Tracked
	t.Arb, t.FirstDetectedAt, t.RunStart = a, engineFirst, prev.runStart()
	t.PeakProfit = max(t.PeakProfit, a.ProfitPct)
	t.LastTextSHA, t.LastEditAt, t.GoneAt = "", 0, 0
	e := &entry{Tracked: t, state: stateLive}
	n.tracked[key] = e
	n.trackedN.Add(1)
	n.persist(context.Background(), key, e)
	if n.opts.Stats != nil {
		n.opts.Stats.RecordResume(SentResume{MessageID: t.MessageID, NewMessageID: t.MessageID})
	}
	n.maybeEdit(key, e, now)
	return true
}

func (n *Notifier) maybeEdit(key string, e *entry, now time.Time) {
	text := n.render.Render(n.view(e, now, false))
	sum := digest(text)
	if sum == e.LastTextSHA {
		e.dirty = false
		return
	}
	if now.Sub(time.UnixMilli(e.LastEditAt)) < n.opts.EditInterval {
		e.dirty = true
		return
	}
	e.dirty = false
	e.LastEditAt = now.UnixMilli()
	e.LastTextSHA = sum // optimistic; reset on failure
	n.out.Enqueue(Job{Kind: JobEdit, Key: key, MessageID: e.MessageID, Text: text})
}

// goGone closes the message of an arb that ended (reason: End*; "" when a removal that arrived
// during the send already set it).
func (n *Notifier) goGone(key string, e *entry, now time.Time, reason string) {
	switch e.state {
	case stateSending:
		if !e.removed {
			e.removed, e.endAt, e.endReason = true, now.UnixMilli(), reason
		}
	case stateLive:
		at := now.UnixMilli()
		if e.endReason != "" {
			at, reason = e.endAt, e.endReason
		}
		n.recordEnd(e, at, reason)
		if _, r := effectiveEnd(e, at, reason); r != EndUnknown {
			n.ended[key] = endedRun{Tracked: e.Tracked, at: time.UnixMilli(at), legs: legSet(e.Arb)}
		}
		e.state = stateGone
		if n.opts.GoneDeleteAfter <= 0 && !n.Config().KeepMessages {
			n.out.Enqueue(Job{Kind: JobDelete, Key: key, MessageID: e.MessageID})
			return
		}
		n.out.Enqueue(Job{Kind: JobGone, Key: key, MessageID: e.MessageID, Text: n.render.Render(n.view(e, now, true))})
	}
}

func (n *Notifier) onResult(ctx context.Context, r Result, now time.Time) {
	key := r.Job.Key
	if r.Job.Kind == JobOrphan {
		n.onOrphanProbe(ctx, r, now)
		return
	}
	if r.Job.Kind == JobDelete {
		// "not found" = deleted by hand; anything else (e.g. >48h, can't be deleted) leaves it as is.
		if r.Err != nil && !descContains(r.Err, "message to delete not found") {
			n.recordErr(r.Err, now)
		}
		if _, ok := n.fading[key]; ok {
			n.forgetFade(ctx, key)
		} else if n.tracked[key] != nil {
			n.untrack(ctx, key, true)
		}
		return
	}
	if r.Job.Kind == JobDeleteMany {
		n.onDeleteMany(ctx, r, now)
		return
	}
	e := n.tracked[key]
	if e == nil {
		return
	}
	switch r.Job.Kind {
	case JobSend:
		if r.Err != nil {
			n.recordErr(r.Err, now)
			if retryable(r.Err) { // a timeout or 5xx: the message may have been posted anyway
				n.noteSuspect(e)
			}
			n.pauseUntil = now.Add(n.opts.SendPause)
			n.untrack(ctx, key, false)
			if e.resume != nil {
				n.ended[key] = *e.resume // the next send can still continue the run
			}
			return
		}
		n.probeOrphans(r.MessageID, now)
		n.maxMsgID = max(n.maxMsgID, r.MessageID)
		e.MessageID, e.SentAt = r.MessageID, now.UnixMilli()
		e.LastEditAt, e.LastTextSHA, e.text = e.SentAt, digest(e.text), ""
		e.state = stateLive
		n.sentN.Add(1)
		n.stMu.Lock()
		n.lastSentAt = e.SentAt
		n.stMu.Unlock()
		n.persist(ctx, key, e)
		if n.opts.Stats != nil {
			if e.resume != nil {
				n.opts.Stats.RecordResume(SentResume{MessageID: e.resume.MessageID, NewMessageID: e.MessageID})
			} else {
				n.opts.Stats.RecordSent(sentArb(key, e.sent, e.Bankroll, e.userID, e.MessageID, e.SentAt))
			}
		}
		e.sent, e.resume = Arb{}, nil
		if e.removed {
			n.goGone(key, e, now, "")
		}
	case JobEdit:
		if e.state != stateLive {
			return
		}
		if r.Err != nil {
			n.recordErr(r.Err, now)
			if isMessageGone(r.Err) {
				n.recordEnd(e, 0, EndUnknown)
				n.untrack(ctx, key, true)
				return
			}
			e.LastTextSHA, e.dirty = "", true
			return
		}
		n.editsN.Add(1)
		n.persist(ctx, key, e)
	case JobGone:
		if r.Err != nil {
			n.recordErr(r.Err, now)
		} else {
			n.editsN.Add(1)
		}
		n.untrack(ctx, key, true) // the key is free for a re-detected arb right away
		if r.Err != nil && isMessageGone(r.Err) {
			return
		}
		fk := fadePrefix + strconv.FormatInt(e.MessageID, 10)
		f := &fade{Tracked: Tracked{MessageID: e.MessageID, SentAt: e.SentAt, GoneAt: now.UnixMilli()}}
		n.fading[fk] = f
		n.keptN.Store(int64(len(n.fading)))
		n.persist(ctx, fk, &entry{Tracked: f.Tracked})
	}
}

// onDeleteMany: the batch is done (Telegram skips ids already deleted by hand). A batch refused as a whole
// (e.g. one message no longer deletable) is retried one message at a time, so the rest still go.
func (n *Notifier) onDeleteMany(ctx context.Context, r Result, now time.Time) {
	if r.Err != nil && !retryable(r.Err) && len(r.Job.Keys) > 1 {
		log.Warn().Err(r.Err).Int("messages", len(r.Job.Keys)).Msg("telegram: batch delete refused, deleting one by one")
		for i, key := range r.Job.Keys {
			n.out.Enqueue(Job{Kind: JobDelete, Key: key, MessageID: r.Job.MessageIDs[i]})
		}
		return
	}
	if r.Err != nil {
		n.recordErr(r.Err, now)
	}
	for _, key := range r.Job.Keys {
		if _, ok := n.fading[key]; ok {
			n.forgetFade(ctx, key)
		}
	}
}

func (n *Notifier) forgetFade(ctx context.Context, key string) {
	delete(n.fading, key)
	n.keptN.Store(int64(len(n.fading)))
	n.dropStored(ctx, key)
}

// noteSuspect records an ambiguous send. Without a known id to start from the gap cannot be
// bounded, so nothing is probed.
func (n *Notifier) noteSuspect(e *entry) {
	if n.maxMsgID == 0 {
		log.Warn().Msg("telegram: a send may have posted a message, but no earlier message id is known to bound it")
		return
	}
	if n.suspectAfter == 0 {
		n.suspectAfter = n.maxMsgID
	}
	n.suspect = &entry{Tracked: e.Tracked}
}

// probeOrphans runs on the first successful send (id next) after an ambiguous one: every id in
// the gap is edited to GONE. Only the bot's own messages accept the edit; anyone else's post
// rejects it and is left alone.
func (n *Notifier) probeOrphans(next int64, now time.Time) {
	if n.suspectAfter == 0 {
		return
	}
	from, to := n.suspectAfter+1, min(next-1, n.suspectAfter+orphanProbeMax)
	text := n.render.Render(n.view(n.suspect, now, true))
	n.suspectAfter, n.suspect = 0, nil
	for id := from; id <= to; id++ {
		n.out.Enqueue(Job{Kind: JobOrphan, Key: orphanPrefix + strconv.FormatInt(id, 10), MessageID: id, Text: text})
	}
}

// onOrphanProbe: an accepted edit means the id was our orphan; it then fades like any GONE
// message. A rejected edit is expected (someone else's post, or no orphan there) and not an error.
func (n *Notifier) onOrphanProbe(ctx context.Context, r Result, now time.Time) {
	id := r.Job.MessageID
	if r.Err != nil {
		log.Debug().Err(r.Err).Int64("message_id", id).Msg("telegram: orphan probe rejected")
		return
	}
	n.editsN.Add(1)
	log.Info().Int64("message_id", id).Msg("telegram: closed a message posted by an ambiguous send")
	fk := fadePrefix + strconv.FormatInt(id, 10)
	f := &fade{Tracked: Tracked{MessageID: id, SentAt: now.UnixMilli(), GoneAt: now.UnixMilli()}}
	n.fading[fk] = f
	n.keptN.Store(int64(len(n.fading)))
	n.persist(ctx, fk, &entry{Tracked: f.Tracked})
}

// tick sends throttled edits whose interval has passed, and posts untracked arbs that now match
// (they reached min age, or the bot was just enabled).
func (n *Notifier) tick(now time.Time) {
	for key, e := range n.tracked {
		if e.state == stateLive && e.dirty {
			n.maybeEdit(key, e, now)
		}
	}
	for key, a := range n.seen {
		if _, ok := n.tracked[key]; !ok {
			n.maybeSend(key, a, now)
		}
	}
	for key, r := range n.ended {
		if now.Sub(r.at) > ResumeGrace {
			delete(n.ended, key)
		}
	}
	n.deleteFades(now)
}

// deleteFades deletes the GONE messages whose time is up: one JobDelete, or batches of deleteManyMax when
// several are due at once (keep_messages just switched off). With keep_messages on nothing is deleted; a
// kept message Telegram no longer lets us delete is forgotten.
func (n *Notifier) deleteFades(now time.Time) {
	keep := n.Config().KeepMessages
	var due []string
	for fk, f := range n.fading {
		switch {
		case f.queued:
		case keep && now.Sub(time.UnixMilli(f.SentAt)) >= deletableFor:
			n.forgetFade(context.Background(), fk)
		case keep:
		case now.Sub(time.UnixMilli(f.GoneAt)) >= n.opts.GoneDeleteAfter:
			due = append(due, fk)
		}
	}
	if len(due) == 1 {
		f := n.fading[due[0]]
		f.queued = true
		n.out.Enqueue(Job{Kind: JobDelete, Key: due[0], MessageID: f.MessageID})
		return
	}
	slices.Sort(due)
	for len(due) > 0 {
		chunk := due[:min(len(due), deleteManyMax)]
		due = due[len(chunk):]
		j := Job{Kind: JobDeleteMany, Keys: chunk, MessageIDs: make([]int64, len(chunk))}
		for i, fk := range chunk {
			f := n.fading[fk]
			f.queued = true
			j.MessageIDs[i] = f.MessageID
		}
		n.out.Enqueue(j)
	}
}

// reconcile closes messages whose arb the hub no longer holds (a dropped Remove, or a restart).
func (n *Notifier) reconcile(now time.Time) {
	if now.Sub(n.startedAt) < n.opts.StartupGrace {
		return
	}
	for key := range n.seen {
		if !n.opts.Present(key) {
			delete(n.seen, key)
		}
	}
	for key, e := range n.tracked {
		if e.state == stateLive && !n.opts.Present(key) {
			n.goGone(key, e, now, EndAbsent)
		}
	}
}

// recordEnd reports the end of a posted arb's row. A message restored at start and not seen since
// that is found absent or re-detected ended during the downtime: its end time is unknown.
func (n *Notifier) recordEnd(e *entry, at int64, reason string) {
	if n.opts.Stats == nil {
		return
	}
	at, reason = effectiveEnd(e, at, reason)
	n.opts.Stats.RecordEnd(SentEnd{MessageID: e.MessageID, EndedAt: at, Reason: reason})
}

// effectiveEnd is the end recordEnd stores: a restored message's absent or redetected end is unknown.
func effectiveEnd(e *entry, at int64, reason string) (int64, string) {
	if e.restored && (reason == EndAbsent || reason == EndRedetected) {
		return 0, EndUnknown
	}
	return at, reason
}

func (n *Notifier) untrack(ctx context.Context, key string, stored bool) {
	delete(n.tracked, key)
	n.trackedN.Add(-1)
	if stored {
		n.dropStored(ctx, key)
	}
}

func (n *Notifier) dropStored(ctx context.Context, key string) {
	if err := n.store.DeleteMessage(ctx, key); err != nil {
		log.Warn().Err(err).Str("key", key).Msg("telegram: deleting tracked message failed")
	}
}

func (n *Notifier) persist(ctx context.Context, key string, e *entry) {
	if err := n.store.SaveMessage(ctx, key, e.Tracked); err != nil {
		log.Warn().Err(err).Str("key", key).Msg("telegram: saving tracked message failed")
	}
}

func (n *Notifier) recordErr(err error, now time.Time) {
	n.errorsN.Add(1)
	n.stMu.Lock()
	n.lastErr, n.lastErrAt = err.Error(), now.UnixMilli()
	n.stMu.Unlock()
	log.Warn().Err(err).Msg("telegram call failed")
}

// Config returns the current bot config.
func (n *Notifier) Config() BotConfig {
	n.cfgMu.RLock()
	defer n.cfgMu.RUnlock()
	return n.cfg
}

// SetConfig validates, stores and applies a config (future sends only).
func (n *Notifier) SetConfig(ctx context.Context, c BotConfig) (BotConfig, error) {
	c.Normalize()
	if err := c.Validate(); err != nil {
		return BotConfig{}, &ValidationError{Err: err}
	}
	c.UpdatedAt = n.opts.Now().UnixMilli()
	if err := n.store.SaveConfig(ctx, c); err != nil {
		return BotConfig{}, err
	}
	n.cfgMu.Lock()
	n.cfg = c
	n.cfgMu.Unlock()
	return c, nil
}

// Status reports counters for the popover.
func (n *Notifier) Status() Status {
	c := n.Config()
	n.stMu.Lock()
	defer n.stMu.Unlock()
	s := Status{
		Configured: true, Enabled: c.Enabled, Tracked: n.trackedN.Load(), Kept: n.keptN.Load(),
		SentTotal: n.sentN.Load(), EditsTotal: n.editsN.Load(),
		LastSentAt: n.lastSentAt, LastError: n.lastErr, LastErrorAt: n.lastErrAt,
	}
	if c.Preset != nil {
		s.PresetName = c.Preset.Name
	}
	return s
}

// SendTest posts the sample arb with a TEST prefix, bypassing the tracker.
func (n *Notifier) SendTest(ctx context.Context) (int64, error) {
	c := n.Config()
	now := n.opts.Now()
	bk := c.Bankroll
	if bk.Mode == "" {
		bk = DefaultBankroll
	}
	name := ""
	if c.Preset != nil {
		name = c.Preset.Name
	}
	text := n.render.Render(View{Arb: SampleArb(now), Bankroll: bk, PresetName: name, Now: now, Test: true})
	reply := make(chan Result, 1)
	n.out.Enqueue(Job{Kind: JobTest, Text: text, Reply: reply})
	select {
	case r := <-reply:
		if r.Err != nil {
			n.recordErr(r.Err, now)
		}
		return r.MessageID, r.Err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// WriteMetrics appends the bot's Prometheus counters to the gateway's /metrics.
func (n *Notifier) WriteMetrics(w io.Writer) {
	fmt.Fprintf(w, "gateway_telegram_sent_total %d\ngateway_telegram_edits_total %d\ngateway_telegram_errors_total %d\ngateway_telegram_events_dropped_total %d\ngateway_telegram_tracked %d\n",
		n.sentN.Load(), n.editsN.Load(), n.errorsN.Load(), n.droppedN.Load(), n.trackedN.Load())
	if m, ok := n.opts.Stats.(interface{ WriteMetrics(io.Writer) }); ok {
		m.WriteMetrics(w)
	}
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

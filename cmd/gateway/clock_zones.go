package main

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
)

// No-bet zones by match clock (roadmap 1d, spec surebetter-common/docs/superpowers/specs/
// 2026-12-13-no-bet-clock-zones-design.md): per sport, zones of the match clock in which the bots do not bet. The
// auto mode skips an arb inside one (clock_zone, clock_unknown), an order by hand shows it, and an order sent outside
// carries the zones and the clock readings so the agent checks them again at its commit (protocol 14).
// The clock is the matchstats service's timeline (matchstats:tl:{event_id}), read by clockCache.

const (
	// clockZoneProto is the agent protocol that checks an order's clock_zones; an order with zones goes only to it.
	clockZoneProto = 14
	// clockFreshMs: a reading older than this is stale (the timeline samples a running clock once a minute).
	clockFreshMs = 90_000
	// clockWantMs: the cache keeps reading an event this long after it was last asked about.
	clockWantMs = 2 * 60_000
	// clockPollEvery: the cache's read interval.
	clockPollEvery = 2 * time.Second
	// Zone limits (PUT /api/me/bot/auto).
	maxZoneSports = 20
	maxZonesSport = 10
	maxZoneMinute = 200
	maxZonePeriod = 9
)

// clockZone is one no-bet zone: match minutes [From, To) (To nil = until the period ends; with Period 0, until the
// match ends), in period Period (0 = any).
type clockZone struct {
	Period int  `json:"period"`
	From   int  `json:"from"`
	To     *int `json:"to"`
}

var zoneSportRe = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// validClockZones: at most 20 sports of [a-z0-9-]{1,40}, at most 10 zones each, period 0–9, from 0–200, to null or
// from < to ≤ 200.
func validClockZones(z map[string][]clockZone) bool {
	if len(z) > maxZoneSports {
		return false
	}
	for sport, zones := range z {
		if !zoneSportRe.MatchString(sport) || len(zones) > maxZonesSport {
			return false
		}
		for _, c := range zones {
			if c.Period < 0 || c.Period > maxZonePeriod || c.From < 0 || c.From > maxZoneMinute ||
				(c.To != nil && (*c.To <= c.From || *c.To > maxZoneMinute)) {
				return false
			}
		}
	}
	return true
}

// normalizedClockZones is z without sports that have no zone; never nil.
func normalizedClockZones(z map[string][]clockZone) map[string][]clockZone {
	out := map[string][]clockZone{}
	for sport, zones := range z {
		if len(zones) > 0 {
			out[sport] = zones
		}
	}
	return out
}

// clockReading is one book's match clock: ClockS seconds from the start of the match at At (Unix ms, the timeline's
// clock_at), in Period (0 = the book gives none). AgeMs is set only in an order message: now − At when it was built
// (the agent counts from it, never from At: its own clock may differ).
type clockReading struct {
	Book   string `json:"book"`
	Period int    `json:"period,omitempty"`
	ClockS int64  `json:"clock_s"`
	At     int64  `json:"at"`
	AgeMs  int64  `json:"age_ms"`
}

// Zone check results.
const (
	zoneOut     = ""
	zoneIn      = "clock_zone"
	zoneUnknown = "clock_unknown"
)

// zoneCheck is the check of an arb whose sport has zones: zoneIn when some zone holds for some fresh reading, zoneOut
// when every zone is decided by at least one fresh reading and none holds, else zoneUnknown (no fresh reading, or a
// period zone no reading with a period can decide). A reading stands for [ClockS, ClockS + (now − At)]; a zone holds
// when that meets [From, To) and its period is 0 or the reading's. text is the skip / order text.
func zoneCheck(zones []clockZone, readings []clockReading, nowMs int64) (result, text string) {
	if len(zones) == 0 {
		return zoneOut, ""
	}
	decided := make([]bool, len(zones))
	for _, r := range readings {
		age := nowMs - r.At
		if age > clockFreshMs {
			continue
		}
		lo, hi := r.ClockS, r.ClockS+max(age, 0)/1000
		for i, z := range zones {
			if z.Period != 0 && r.Period == 0 {
				continue // a reading without a period decides only zones of any period
			}
			if z.Period != 0 && z.Period != r.Period {
				// Another period's zone. Periods only advance: an earlier one's zone is over. A later one's zone is out
				// only while the clock cannot have reached its From (the match clock counts from the start of the match
				// and never runs faster than time, across a period change too); else the period may have changed since
				// the reading (ice hockey's overtime starts a minute or two after 60:00) and this reading cannot decide.
				if z.Period < r.Period || hi < int64(z.From)*60 {
					decided[i] = true
				}
				continue
			}
			decided[i] = true
			if hi >= int64(z.From)*60 && (z.To == nil || lo < int64(*z.To)*60) {
				return zoneIn, "No-bet zone · " + bookLabel(r.Book) + " " + strconv.FormatInt(hi/60, 10) + "′ · " + zoneText(z)
			}
		}
	}
	if slices.Contains(decided, false) {
		return zoneUnknown, "No-bet zone · clock unknown"
	}
	return zoneOut, ""
}

// zoneText is a zone as the texts name it: "from 85′", "40′–45′", "P1 from 40′".
func zoneText(z clockZone) string {
	s := "from " + strconv.Itoa(z.From) + "′"
	if z.To != nil {
		s = strconv.Itoa(z.From) + "′–" + strconv.Itoa(*z.To) + "′"
	}
	if z.Period != 0 {
		s = "P" + strconv.Itoa(z.Period) + " " + s
	}
	return s
}

// ── the clock cache ───────────────────────────────────────────────────────────

// clockSource is where the hub reads the readings (the cache; a fake in tests). Peek never blocks.
type clockSource interface {
	// Peek is the event's readings as last read (fresh or not; zoneCheck decides), and marks the event wanted.
	Peek(eventID string, nowMs int64) []clockReading
	// Prefetch marks the event wanted and, when it was never read, reads it now (at most 1 s). Not under b.mu.
	Prefetch(ctx context.Context, eventID string)
}

// clockCache keeps each wanted event's newest counting-up clock per book, read from matchstats:tl:{event_id}
// incrementally every clockPollEvery. Its mutex is a leaf (taken under botHub.mu by Peek, never the other way).
type clockCache struct {
	rdb *redis.Client
	now func() time.Time

	mu     sync.Mutex
	events map[string]*clockEvent
}

type clockEvent struct {
	lastID string // the newest stream id folded ("" = none yet)
	loaded bool
	wanted int64 // Unix ms it was last asked about
	books  map[string]clockReading
}

func newClockCache(rdb *redis.Client, now func() time.Time) *clockCache {
	return &clockCache{rdb: rdb, now: now, events: map[string]*clockEvent{}}
}

func (c *clockCache) Peek(eventID string, nowMs int64) []clockReading {
	if eventID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ev := c.events[eventID]
	if ev == nil {
		ev = &clockEvent{books: map[string]clockReading{}}
		c.events[eventID] = ev
	}
	ev.wanted = nowMs
	out := make([]clockReading, 0, len(ev.books))
	for _, r := range ev.books {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b clockReading) int { return strings.Compare(a.Book, b.Book) })
	return out
}

func (c *clockCache) Prefetch(ctx context.Context, eventID string) {
	if eventID == "" {
		return
	}
	c.Peek(eventID, c.now().UnixMilli())
	c.mu.Lock()
	loaded := c.events[eventID].loaded
	c.mu.Unlock()
	if loaded {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	c.read(ctx, []string{eventID})
}

// run reads the wanted events every clockPollEvery until ctx ends.
func (c *clockCache) run(ctx context.Context) {
	t := time.NewTicker(clockPollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.poll(ctx)
		}
	}
}

// poll forgets the events not wanted for clockWantMs and reads the others.
func (c *clockCache) poll(ctx context.Context) {
	nowMs := c.now().UnixMilli()
	c.mu.Lock()
	ids := make([]string, 0, len(c.events))
	for id, ev := range c.events {
		if nowMs-ev.wanted > clockWantMs {
			delete(c.events, id)
			continue
		}
		ids = append(ids, id)
	}
	c.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c.read(ctx, ids)
}

// clockFirstRead is how many newest entries an event's first read takes (a running clock writes one a minute per book).
const clockFirstRead = 200

// read reads ids' new timeline entries in one pipeline and folds them (a failed read leaves the event as it was).
func (c *clockCache) read(ctx context.Context, ids []string) {
	c.mu.Lock()
	from := make(map[string]string, len(ids))
	for _, id := range ids {
		if ev := c.events[id]; ev != nil {
			from[id] = ev.lastID
		}
	}
	c.mu.Unlock()
	pipe := c.rdb.Pipeline()
	cmds := make(map[string]*redis.XMessageSliceCmd, len(from))
	for id, last := range from {
		key := "matchstats:tl:" + id
		if last == "" {
			cmds[id] = pipe.XRevRangeN(ctx, key, "+", "-", clockFirstRead)
		} else {
			cmds[id] = pipe.XRangeN(ctx, key, "("+last, "+", 1000)
		}
	}
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		log.Debug().Err(err).Int("events", len(cmds)).Msg("clock zones: timeline read failed")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, cmd := range cmds {
		msgs, err := cmd.Result()
		ev := c.events[id]
		if err != nil || ev == nil || ev.lastID != from[id] {
			continue // failed, forgotten, or folded by another read meanwhile
		}
		if from[id] == "" {
			slices.Reverse(msgs) // XREVRANGE: oldest first to fold
		}
		for _, m := range msgs {
			foldClock(ev.books, m.Values)
			ev.lastID = m.ID
		}
		ev.loaded = true
	}
}

// foldClock takes one timeline entry: a counting-up clock (clock_s, clock_dir "up", clock_at) replaces its book's
// reading unless that one is newer. Anything else (no clock, a count-down clock, an entry written before clock_dir)
// is not a reading.
func foldClock(books map[string]clockReading, v map[string]any) {
	book, _ := v["book"].(string)
	if book == "" || msStr(v, "clock_dir") != "up" {
		return
	}
	cs, err1 := strconv.ParseInt(msStr(v, "clock_s"), 10, 64)
	at, err2 := strconv.ParseInt(msStr(v, "clock_at"), 10, 64)
	if err1 != nil || err2 != nil || cs < 0 || at <= 0 {
		return
	}
	r := clockReading{Book: book, ClockS: cs, At: at}
	if p, err := strconv.Atoi(msStr(v, "period")); err == nil && p > 0 {
		r.Period = p
	}
	if old, ok := books[book]; ok && old.At > at {
		return
	}
	books[book] = r
}

// readingsWithAge is the fresh readings (the ones zoneCheck used), each with its age at nowMs (an order message).
func readingsWithAge(rs []clockReading, nowMs int64) []clockReading {
	out := make([]clockReading, 0, len(rs))
	for _, r := range rs {
		if nowMs-r.At <= clockFreshMs {
			r.AgeMs = max(nowMs-r.At, 0)
			out = append(out, r)
		}
	}
	return out
}

// lateClockSports are the base sports whose live orders carry the clock readings even without zones: the bot's
// late-game rules (surebettor-bot src/flows/lateGame.ts, owner 2026-12-13) read them. Ice hockey is not one (never late).
var lateClockSports = map[string]bool{"football": true, "futsal": true, "handball": true, "basketball": true, "american-football": true}

// clocksFor: a live order or arb of sport (the base sport) reads the match clock: the sport has zones or a late part.
func clocksFor(cfg autoSettings, sport string) bool {
	return len(zonesFor(cfg, sport)) > 0 || lateClockSports[sport]
}

// zonesFor is the user's zones for an order or arb of sport (the base sport), nil = none.
func zonesFor(cfg autoSettings, sport string) []clockZone {
	return cfg.ClockZones[sport]
}

// noZoneAgentText: an order with no-bet zones and no protocol-14 agent online (its wait reason, auto's no_agent).
const noZoneAgentText = "Needs a bot update (no-bet zones)"

// zoneAgentLocked: some agent of userID takes orders with no-bet zones (protocol 14). b.mu must be held.
func (b *botHub) zoneAgentLocked(userID int64) bool {
	for _, p := range b.agents[userID] {
		if p.proto >= clockZoneProto {
			return true
		}
	}
	return false
}

// withClockAges is msg with each clock reading's age at nowMs (the agent counts from it, never from its own clock).
func (o *botOrder) withClockAges(msg botOrderMsg, nowMs int64) botOrderMsg {
	if len(msg.Clocks) > 0 {
		cs := make([]clockReading, len(msg.Clocks))
		for i, r := range msg.Clocks {
			r.AgeMs = max(nowMs-r.At, 0)
			cs[i] = r
		}
		msg.Clocks = cs
	}
	return msg
}

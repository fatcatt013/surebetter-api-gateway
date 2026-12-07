package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
	"github.com/surebetter/api-gateway/internal/arbfilter"
)

// The live arb log (migration 24, live-match-stats design phase 4): one live_arb_log row per live arb that carries
// score data (a score_check or a leg score), written from the arb hub's transitions so the odds / score studies have
// data. The listener only updates memory and queues a write on a bounded channel (dropped and counted when full); one
// writer goroutine owns every SQLite statement, so the hub and the broadcast never wait on the database.
const (
	liveLogWriteEvery  = 30 * time.Second
	liveLogQueue       = 2048
	liveLogDisagreeGap = 15 * time.Second // longest gap that counts as disagreeing time between two updates
	liveLogKeepDays    = 120
	// liveLogRejoin: an arb re-detected within this long after its removal continues its row (odds jitter
	// removes and re-detects an arb every few seconds; one row per episode, not per flicker).
	liveLogRejoin = 60 * time.Second
)

type liveArbTrack struct {
	seq       int64
	row       accounts.LiveArbRow // the row as of the last update (ID unused here)
	lastWrite time.Time
	lastAt    time.Time
	disagree  bool      // the last snapshot's score_check.disagree
	goneAt    time.Time // removed at, the end not yet written (zero = live); finalized by sweep after liveLogRejoin
}

type liveLogOp struct {
	seq int64
	row accounts.LiveArbRow
}

type liveArbLog struct {
	acc     *accounts.Service
	now     func() time.Time
	mu      sync.Mutex
	tracks  map[string]*liveArbTrack
	nextSeq int64
	ops     chan liveLogOp
	dropped atomic.Int64
}

func newLiveArbLog(acc *accounts.Service) *liveArbLog {
	return &liveArbLog{acc: acc, now: time.Now, tracks: map[string]*liveArbTrack{}, ops: make(chan liveLogOp, liveLogQueue)}
}

// observe is the arb hub's change listener. It never blocks.
func (l *liveArbLog) observe(key string, opp ArbOpportunity, removed, evicted bool) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tracks[key]
	if removed || opp.Removed {
		if t != nil && t.goneAt.IsZero() {
			t.goneAt = now
		}
		return
	}
	if !arbfilter.IsLive(opp.Sport) {
		return
	}
	a := toTelegramArb(opp)
	if !arbfilter.HasScore(a) {
		return
	}
	snap := arbfilter.ScoreSnapshot(a, now.UnixMilli())
	if t != nil && !t.goneAt.IsZero() {
		if now.Sub(t.goneAt) > liveLogRejoin {
			l.end(key, t)
			t = nil
		} else {
			t.goneAt, t.lastAt = time.Time{}, time.Time{} // the gap is not disagreeing time
		}
	}
	if t == nil {
		l.nextSeq++
		t = &liveArbTrack{seq: l.nextSeq, lastWrite: now, row: accounts.LiveArbRow{
			ArbKey: key, EventID: opp.EventID, Sport: arbfilter.BaseSport(opp.Sport), MarketType: opp.MarketType, Line: opp.Line,
			FirstSeen: now.UnixMilli(), FirstProfit: opp.ProfitPct, MaxProfit: opp.ProfitPct, FirstJSON: snap}}
		l.tracks[key] = t
		t.apply(opp, snap, now)
		l.push(t)
		return
	}
	t.apply(opp, snap, now)
	if now.Sub(t.lastWrite) >= liveLogWriteEvery {
		t.lastWrite = now
		l.push(t)
	}
}

// end writes the row's end (at its removal) and forgets the track. l.mu is held.
func (l *liveArbLog) end(key string, t *liveArbTrack) {
	delete(l.tracks, key)
	t.row.EndedAt, t.row.EndReason = t.goneAt.UnixMilli(), "removed"
	l.push(t)
}

// sweep ends the rows removed more than liveLogRejoin ago.
func (l *liveArbLog) sweep() {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, t := range l.tracks {
		if !t.goneAt.IsZero() && now.Sub(t.goneAt) > liveLogRejoin {
			l.end(k, t)
		}
	}
}

// apply folds one update into the track.
func (t *liveArbTrack) apply(opp ArbOpportunity, snap string, now time.Time) {
	if t.disagree && !t.lastAt.IsZero() {
		t.row.DisagreeMs += min(now.Sub(t.lastAt), liveLogDisagreeGap).Milliseconds()
	}
	t.lastAt = now
	t.disagree = opp.ScoreCheck != nil && opp.ScoreCheck.Disagree
	t.row.LastSeen, t.row.LastJSON = now.UnixMilli(), snap
	t.row.MaxProfit = max(t.row.MaxProfit, opp.ProfitPct)
	t.row.Updates++
}

// push queues the track's row; drops it (counted) when the writer is behind. l.mu is held.
func (l *liveArbLog) push(t *liveArbTrack) {
	select {
	case l.ops <- liveLogOp{seq: t.seq, row: t.row}:
	default:
		l.dropped.Add(1)
	}
}

// run is the writer: it closes the rows a previous process left open, writes the queued rows, and prunes daily.
func (l *liveArbLog) run(ctx context.Context) {
	if n, err := l.acc.CloseOpenLiveArbs(); err != nil {
		log.Error().Err(err).Msg("live arb log: closing the open rows failed")
	} else if n > 0 {
		log.Info().Int64("closed", n).Msg("live arb log: rows left open by the previous process closed")
	}
	ids := map[int64]int64{} // seq → row id
	prune := time.NewTicker(24 * time.Hour)
	defer prune.Stop()
	report := time.NewTicker(time.Minute)
	defer report.Stop()
	sweep := time.NewTicker(10 * time.Second)
	defer sweep.Stop()
	l.prune()
	for {
		select {
		case <-ctx.Done():
			return
		case op := <-l.ops:
			l.write(ids, op)
		case <-sweep.C:
			l.sweep()
		case <-prune.C:
			l.prune()
		case <-report.C:
			if n := l.dropped.Swap(0); n > 0 {
				log.Warn().Int64("dropped", n).Msg("live arb log: writer behind, rows dropped")
			}
		}
	}
}

// write inserts the row the first time its seq is seen (or when the insert was dropped), else updates it.
func (l *liveArbLog) write(ids map[int64]int64, op liveLogOp) {
	id, ok := ids[op.seq]
	var err error
	if ok {
		op.row.ID = id
		err = l.acc.UpdateLiveArb(op.row)
	} else if id, err = l.acc.InsertLiveArb(op.row); err == nil {
		ids[op.seq] = id
	}
	if err != nil {
		log.Error().Err(err).Msg("live arb log: write failed")
		return
	}
	if op.row.EndedAt != 0 {
		delete(ids, op.seq)
	}
}

func (l *liveArbLog) prune() {
	cutoff := l.now().Add(-liveLogKeepDays * 24 * time.Hour).UnixMilli()
	if n, err := l.acc.PruneLiveArbLog(cutoff); err != nil {
		log.Error().Err(err).Msg("live arb log: prune failed")
	} else if n > 0 {
		log.Info().Int64("deleted", n).Msg("live arb log pruned")
	}
}

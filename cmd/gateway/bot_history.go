package main

import (
	"encoding/json"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/arbfilter"
)

// The live order history the measured limits and the stake room read (roadmap 1b): each user's live orders that ended
// in the last histWindow, one histLeg per leg, loaded from bot_orders once (loadHistory, before b.mu) and kept in
// memory (botHub.hist, guarded by mu); every live order that ends adds its legs (histOnEndLocked). A leg later proven
// not placed (late events, a manual result) is not taken back: the stake room stays conservative until a restart.

// histWindow is how far back the history reaches (the measured limits' samples; the stake room reads roomWindow of it).
const histWindow = 90 * 24 * time.Hour

// histLeg is one leg of an ended live order.
type histLeg struct {
	orderID    string
	codeID     int64
	windowID   string
	book       string
	sport      string // the base sport (arbfilter.BaseSport)
	marketType string
	live       bool
	line       float64
	eventID    string
	sourceID   string
	outcomeID  string
	stake      float64
	mayBeOn    bool      // its money may be on the bookmaker (legMayBeOn)
	place      *placeObs // how its Place press was answered; nil = none reported
	ended      int64     // the order's end, Unix ms
}

// legMayBeOn: a live leg of an order that ended in state may have its stake on the bookmaker, as countedStake counts
// it: reported placed; not reported and not stopped; or any played leg of an outcome_unknown order. A released leg
// (rule 5's other leg, never played) never.
func legMayBeOn(l storedLeg, state string) bool {
	switch {
	case l.Released:
		return false
	case l.Placed == nil:
		return state != "stopped"
	default:
		return *l.Placed || state == "outcome_unknown"
	}
}

// histLegsOf is the history of one ended live order (nil for a dry run or an order never sent).
func histLegsOf(id string, codeID int64, state string, dryRun bool, info orderInfo, eventID string, legs []storedLeg, ended int64) []histLeg {
	if dryRun || codeID == 0 {
		return nil
	}
	line := 0.0
	if info.Line != nil {
		line = *info.Line
	}
	out := make([]histLeg, 0, len(legs))
	for _, l := range legs {
		out = append(out, histLeg{orderID: id, codeID: codeID, windowID: l.WindowID, book: l.Bookmaker, sport: arbfilter.BaseSport(info.Sport),
			marketType: info.MarketType, live: info.IsLive || info.Live, line: line, eventID: eventID, sourceID: l.SourceID,
			outcomeID: l.OutcomeID, stake: l.Stake, mayBeOn: legMayBeOn(l, state), place: l.Place, ended: ended})
	}
	return out
}

// loadHistory caches userID's history if it is not cached yet (call without b.mu). A read error leaves it uncached
// (the measured levels are none and a stake room with a cap is 0 until a later load succeeds). The legs of orders that
// ended meanwhile (histPending) are merged in, each order once.
func (b *botHub) loadHistory(userID int64) {
	b.mu.Lock()
	_, ok := b.hist[userID]
	b.mu.Unlock()
	if ok {
		return
	}
	var legs []histLeg
	if b.acc != nil {
		rows, err := b.acc.LiveBotOrdersEndedSince(userID, b.now().Add(-histWindow).UnixMilli())
		if err != nil {
			log.Error().Err(err).Int64("user", userID).Msg("bot order history read failed")
			return
		}
		for _, r := range rows {
			var info orderInfo
			var stored []storedLeg
			if json.Unmarshal([]byte(r.InfoJSON), &info) != nil || json.Unmarshal([]byte(r.LegsJSON), &stored) != nil {
				continue
			}
			legs = append(legs, histLegsOf(r.ID, r.CodeID, r.State, r.DryRun, info, r.EventID, stored, r.EndedAt)...)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.hist[userID]; ok {
		return
	}
	seen := map[string]bool{}
	for _, l := range legs {
		seen[l.orderID] = true
	}
	for _, l := range b.histPending[userID] {
		if !seen[l.orderID] {
			legs = append(legs, l)
		}
	}
	delete(b.histPending, userID)
	if legs == nil {
		legs = []histLeg{}
	}
	b.hist[userID] = legs
}

// histOnEndLocked adds the legs of o, which just ended in state at now (ms), to its user's history (to histPending
// while the history is not loaded), dropping the legs older than histWindow. b.mu must be held.
func (b *botHub) histOnEndLocked(o *botOrder, state string, now int64) {
	legs := histLegsOf(o.id, o.codeID, state, o.dryRun, o.info, o.eventID, o.legs, now)
	if len(legs) == 0 {
		return
	}
	h, ok := b.hist[o.userID]
	if !ok {
		b.histPending[o.userID] = append(b.histPending[o.userID], legs...)
		return
	}
	from := now - histWindow.Milliseconds()
	i := 0
	for i < len(h) && h[i].ended < from {
		i++
	}
	b.hist[o.userID] = append(h[i:], legs...)
}

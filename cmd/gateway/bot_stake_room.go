package main

import (
	"math"
	"time"
)

// Stake room per selection (roadmap 1b, spec 2026-12-13-bot-1b-measured-limits-stake-room-design.md §3): Betano and
// Fortuna cap the sum of an account's bets on one selection. For each account (agent × window) the gateway keeps what
// may be staked on a selection (the history's legs that may be on, plus the running orders' legs) and the room left
// under the user's cap for the bookmaker (Settings → Bookmaker limits → Stake per selection) and under a maximum the
// bookmaker revealed. The window pick takes a window only when its room covers the leg's stake; auto mode sizes its
// stakes down to the best room. No cap and no reveal: no limit (the behaviour before 1b).

// roomWindow is how long a leg counts on its selection ("until the event ends", spec Q5).
const roomWindow = 72 * time.Hour

// selection is what a leg bets on: its bookmaker's own id (sourceID) and the canonical selection (event, market type,
// line, outcome).
type selection struct {
	book       string
	sourceID   string
	eventID    string
	marketType string
	line       float64
	outcomeID  string
}

// selOf is the selection of o's leg i.
func selOf(o *botOrder, i int) selection {
	l := o.legs[i]
	line := 0.0
	if o.info.Line != nil {
		line = *o.info.Line
	}
	return selection{book: l.Bookmaker, sourceID: l.SourceID, eventID: o.eventID, marketType: o.info.MarketType, line: line, outcomeID: l.OutcomeID}
}

// matches: a leg at book with these ids bets on s: the same bookmaker and the same bookmaker id, or the same canonical
// selection (an id may change from prematch to live). Empty ids never match.
func (s selection) matches(book, sourceID, eventID, marketType string, line float64, outcomeID string) bool {
	if book != s.book {
		return false
	}
	if s.sourceID != "" && sourceID == s.sourceID {
		return true
	}
	return s.eventID != "" && eventID == s.eventID && marketType == s.marketType && line == s.line && s.outcomeID != "" && outcomeID == s.outcomeID
}

// roomLocked is the stake room of agent codeID's window windowID on sel for userID: Kč, limited false = no limit (no
// cap for the bookmaker and no maximum revealed). The order skip (being picked) is left out of the running orders.
// A cap with the user's history not loaded is room 0 (never unlimited). b.mu must be held.
func (b *botHub) roomLocked(userID, codeID int64, windowID string, sel selection, skip string) (room float64, limited bool) {
	capKc := bookLimitsFrom(b.settingsLocked(userID).LimitsJSON).SelectionCaps[sel.book]
	hist, loaded := b.hist[userID]
	if !loaded {
		if capKc > 0 {
			return 0, true
		}
		return 0, false
	}
	if capKc <= 0 && !anyReveal(hist, sel.book) {
		return 0, false // no cap and no reveal: no limit, without walking the running orders (the defaults' hot path)
	}
	from := b.now().Add(-roomWindow).UnixMilli()
	type stakeAt struct {
		stake float64
		at    int64
	}
	var stakes []stakeAt
	var reveal *stakeAt // the latest maximum revealed on sel at this account
	for _, h := range hist {
		if h.ended < from || h.codeID != codeID || h.windowID != windowID ||
			!sel.matches(h.book, h.sourceID, h.eventID, h.marketType, h.line, h.outcomeID) {
			continue
		}
		if h.mayBeOn {
			stakes = append(stakes, stakeAt{h.stake, h.ended})
		}
		if h.place != nil && h.place.MaxStake > 0 && (reveal == nil || h.ended >= reveal.at) {
			reveal = &stakeAt{h.place.MaxStake, h.ended}
		}
	}
	running := math.MaxInt64 // after every reveal
	for _, o := range b.orders {
		if o.userID != userID || o.state != orderRunning || o.codeID != codeID || o.id == skip {
			continue
		}
		for i, l := range o.legs {
			if l.Released || l.WindowID != windowID {
				continue
			}
			s := selOf(o, i)
			if sel.matches(s.book, s.sourceID, s.eventID, s.marketType, s.line, s.outcomeID) {
				stakes = append(stakes, stakeAt{l.Stake, int64(running)})
			}
		}
	}
	room = math.Inf(1)
	if capKc > 0 {
		limited = true
		staked := 0.0
		for _, s := range stakes {
			staked += s.stake
		}
		room = float64(capKc) - staked
	}
	if reveal != nil {
		limited = true
		after := 0.0
		for _, s := range stakes {
			if s.at > reveal.at {
				after += s.stake
			}
		}
		room = math.Min(room, reveal.stake-after)
	}
	if !limited {
		return 0, false
	}
	return math.Max(0, room), true
}

// anyReveal: one of hist's legs at book carries a revealed maximum stake (none until an adapter reads one, spec §4).
func anyReveal(hist []histLeg, book string) bool {
	for i := range hist {
		if p := hist[i].place; p != nil && p.MaxStake > 0 && hist[i].book == book {
			return true
		}
	}
	return false
}

// roomMayLimitLocked: userID's stake room may limit a leg at one of books (a cap for it, a revealed maximum there, or
// the history not loaded with a cap). false: the room is no limit for any of them, as before roadmap 1b. b.mu must be held.
func (b *botHub) roomMayLimitLocked(userID int64, books ...string) bool {
	caps := bookLimitsFrom(b.settingsLocked(userID).LimitsJSON).SelectionCaps
	hist := b.hist[userID]
	for _, book := range books {
		if caps[book] > 0 || anyReveal(hist, book) {
			return true
		}
	}
	return false
}

// roomOK: agent codeID's window windowID has room for o's leg i (no limit, or a room ≥ its stake). b.mu must be held.
func (b *botHub) roomOK(codeID int64, windowID string, o *botOrder, i int) bool {
	room, limited := b.roomLocked(o.userID, codeID, windowID, selOf(o, i), o.id)
	return !limited || room >= o.legs[i].Stake
}

// bestRoomLocked is the largest room for o's leg i among the windows of its bookmaker of userID's agents (protocol
// ≥ botProto, a window idle, busy or logging in); +Inf: one of them has no limit, or there is no such window. b.mu
// must be held.
func (b *botHub) bestRoomLocked(o *botOrder, i int) float64 {
	best, any := 0.0, false
	sel := selOf(o, i)
	for codeID, p := range b.agents[o.userID] {
		if !agentTakes(p, o) {
			continue
		}
		for _, w := range p.windows {
			if w.Bookmaker != sel.book || (w.State != "idle" && w.State != "busy" && w.State != "logging_in") {
				continue
			}
			any = true
			room, limited := b.roomLocked(o.userID, codeID, w.ID, sel, o.id)
			if !limited {
				return math.Inf(1)
			}
			best = math.Max(best, room)
		}
	}
	if !any {
		return math.Inf(1)
	}
	return best
}

// fitRoomLocked sizes o's stakes down to the room (auto mode): when a leg's stake is over bestRoomLocked, every stake
// is scaled by the same factor and rounded down to rounding (≥ 1 Kč). stakes is changed in place. ok false: no room
// (a stake would be 0); leg and room name the leg that set the factor (-1 when none was over its room). b.mu must
// be held.
func (b *botHub) fitRoomLocked(o *botOrder, stakes []float64, rounding int) (ok bool, leg int, room float64) {
	f, leg := 1.0, -1
	for i := range o.legs {
		if i >= len(stakes) || stakes[i] <= 0 {
			continue
		}
		if r := b.bestRoomLocked(o, i); r < stakes[i] && r/stakes[i] < f {
			f, leg, room = r/stakes[i], i, r
		}
	}
	if leg < 0 {
		return true, -1, 0
	}
	r := float64(max(rounding, 1))
	ok = true
	for i := range stakes {
		stakes[i] = math.Floor(stakes[i]*f/r) * r
		if stakes[i] <= 0 {
			ok = false
		}
	}
	return ok, leg, room
}

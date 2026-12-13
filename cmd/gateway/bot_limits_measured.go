package main

import (
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
	"github.com/surebetter/api-gateway/internal/arbfilter"
)

// Measured limit levels (roadmap 1b, spec 2026-12-13-bot-1b-measured-limits-stake-room-design.md §2): rule 3's level of a
// leg's bookmaker measured from how the agent's own live Place presses were answered (histLeg.place), per bookmaker ×
// sport × market type × live/prematch, decayed, with a minimum sample and a fallback to wider scopes. Used only when the
// user's Measured limits switch is on and the hand-set limit index has no entry for the leg (limitLevelsLocked).

// The measurement's constants (spec §6 Q7: the owner's to tune).
const (
	measuredHalfLife = 14 * 24 * time.Hour // a sample's weight halves every 14 days
	measuredMinN     = 8.0                 // the weighted samples a scope needs
	measuredSlowMs   = 6000                // a confirmation this slow (ms) counts as slow
	measuredStrictL  = 0.25                // limited share for Strict (2)
	measuredSomeL    = 0.10                // limited share for Some limits (1)
	measuredSomeQ    = 0.25                // re-quoted share for Some limits
	measuredSomeS    = 0.50                // slow share for Some limits
)

// The scopes a measured level comes from, narrowest first.
const (
	scopeCell  = "cell"      // bookmaker × sport × market type × live
	scopeSport = "sport"     // bookmaker × sport × live
	scopeBook  = "bookmaker" // bookmaker × live
)

// measuredStats sums the weighted samples of a scope: N all, Limited refused / trimmed / a maximum revealed, Requoted
// odds changed at Place, Slow unconfirmed or confirmed after measuredSlowMs.
type measuredStats struct {
	N, Limited, Requoted, Slow float64
}

// add counts one sample of weight w.
func (s *measuredStats) add(p *placeObs, w float64) {
	s.N += w
	if p.Result == "refused" || p.Trimmed || p.MaxStake > 0 {
		s.Limited += w
	}
	if p.Result == "odds_changed" {
		s.Requoted += w
	}
	if p.Result == "unconfirmed" || (p.Result == "confirmed" && p.Ms != nil && *p.Ms >= measuredSlowMs) {
		s.Slow += w
	}
}

// level is s's level (0 Normal, 1 Some limits, 2 Strict); ok false below measuredMinN.
func (s measuredStats) level() (int, bool) {
	if s.N < measuredMinN {
		return 0, false
	}
	l, q, sl := s.Limited/s.N, s.Requoted/s.N, s.Slow/s.N
	switch {
	case l >= measuredStrictL:
		return 2, true
	case l >= measuredSomeL || q >= measuredSomeQ || sl >= measuredSomeS:
		return 1, true
	}
	return 0, true
}

// sampleWeight is a sample's weight at nowMs for an order that ended at ended (ms): 0 outside histWindow.
func sampleWeight(ended, nowMs int64) float64 {
	age := nowMs - ended
	if age < 0 {
		age = 0
	}
	if age > histWindow.Milliseconds() {
		return 0
	}
	return math.Pow(0.5, float64(age)/float64(measuredHalfLife.Milliseconds()))
}

// isSample: h is one of agent codeID's samples (a Place observation other than error).
func isSample(h histLeg, codeID int64) bool {
	return h.codeID == codeID && h.place != nil && h.place.Result != "error"
}

// measuredLevel is agent codeID's measured level of book for sport (base), marketType and live in legs at nowMs: the
// narrowest scope with measuredMinN weighted samples (cell, then sport, then bookmaker); ok false: none has.
func measuredLevel(legs []histLeg, codeID int64, book, sport, marketType string, live bool, nowMs int64) (level int, scope string, ok bool) {
	var cell, sp, bk measuredStats
	for _, h := range legs {
		if !isSample(h, codeID) || h.book != book || h.live != live {
			continue
		}
		w := sampleWeight(h.ended, nowMs)
		if w == 0 {
			continue
		}
		bk.add(h.place, w)
		if h.sport == sport {
			sp.add(h.place, w)
			if h.marketType == marketType {
				cell.add(h.place, w)
			}
		}
	}
	for _, c := range []struct {
		s     measuredStats
		scope string
	}{{cell, scopeCell}, {sp, scopeSport}, {bk, scopeBook}} {
		if lv, ok := c.s.level(); ok {
			return lv, c.scope, true
		}
	}
	return 0, "", false
}

// measuredCell is one cell of GET …/limit-index/measured: its own weighted samples and shares (rounded), and the level
// a leg in it gets with the scope it comes from (scope "" and level 0: not enough samples anywhere).
type measuredCell struct {
	Bookmaker  string  `json:"bookmaker"`
	Sport      string  `json:"sport"`
	MarketType string  `json:"marketType"`
	Live       bool    `json:"live"`
	N          float64 `json:"n"`
	Limited    float64 `json:"limited"`
	Requoted   float64 `json:"requoted"`
	Slow       float64 `json:"slow"`
	Level      int     `json:"level"`
	Scope      string  `json:"scope"`
}

// measuredCellsOf lists agent codeID's cells with samples in legs at nowMs, by bookmaker, sport, market type, live.
func measuredCellsOf(legs []histLeg, codeID int64, nowMs int64) []measuredCell {
	type key struct {
		book, sport, mt string
		live            bool
	}
	stats := map[key]*measuredStats{}
	for _, h := range legs {
		if !isSample(h, codeID) {
			continue
		}
		w := sampleWeight(h.ended, nowMs)
		if w == 0 {
			continue
		}
		k := key{h.book, h.sport, h.marketType, h.live}
		if stats[k] == nil {
			stats[k] = &measuredStats{}
		}
		stats[k].add(h.place, w)
	}
	r2 := func(v float64) float64 { return math.Round(v*100) / 100 }
	out := []measuredCell{}
	for k, s := range stats {
		lv, scope, _ := measuredLevel(legs, codeID, k.book, k.sport, k.mt, k.live, nowMs)
		out = append(out, measuredCell{Bookmaker: k.book, Sport: k.sport, MarketType: k.mt, Live: k.live, N: r2(s.N), Limited: r2(s.Limited / s.N),
			Requoted: r2(s.Requoted / s.N), Slow: r2(s.Slow / s.N), Level: lv, Scope: scope})
	}
	slices.SortFunc(out, func(a, b measuredCell) int {
		if c := strings.Compare(a.Bookmaker, b.Bookmaker); c != 0 {
			return c
		}
		if c := strings.Compare(a.Sport, b.Sport); c != 0 {
			return c
		}
		if c := strings.Compare(a.MarketType, b.MarketType); c != 0 {
			return c
		}
		if a.Live == b.Live {
			return 0
		}
		if !a.Live {
			return -1
		}
		return 1
	})
	return out
}

// legLevelLocked is the limit_level of a leg at book in o for agent codeID: the hand-set limit index entry when one
// matches (always wins, also at Normal), 0 while the index is not cached, else the measured level when the user's Measured limits switch is on and a
// scope has enough samples, else 0. b.mu must be held.
func (b *botHub) legLevelLocked(codeID int64, o *botOrder, book string) int {
	idx, cached := b.limits[codeID]
	if lv, ok := limitLevelOf(idx, book, o.info.Sport, o.info.MarketType); ok {
		return lv
	}
	if !cached {
		return 0 // the hand-set index could not be read: as before 1b, never a measured level that one of its entries might override
	}
	if !bookLimitsFrom(b.settingsLocked(o.userID).LimitsJSON).Measured {
		return 0
	}
	lv, _, _ := measuredLevel(b.hist[o.userID], codeID, book, arbfilter.BaseSport(o.info.Sport), o.info.MarketType, o.info.IsLive || o.info.Live,
		b.now().UnixMilli())
	return lv
}

// measuredView is the GET /api/me/bot/agents/{agentId}/limit-index/measured body: the switch and the cells.
type measuredView struct {
	Measured bool           `json:"measured"`
	Cells    []measuredCell `json:"cells"`
}

// handleGetMeasured is GET /api/me/bot/agents/{agentId}/limit-index/measured: the agent's measured cells (only cells
// with samples) and whether the user's Measured limits switch is on. 404 unknown_agent.
func (b *botHub) handleGetMeasured(w http.ResponseWriter, r *http.Request) {
	codeID, ok := b.limitAgent(w, r)
	if !ok {
		return
	}
	userID := principalOf(r).UserID
	if err := b.loadSettings(userID); err != nil {
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	b.mu.Lock()
	v := measuredView{Measured: bookLimitsFrom(b.settingsLocked(userID).LimitsJSON).Measured,
		Cells: measuredCellsOf(b.hist[userID], codeID, b.now().UnixMilli())}
	b.mu.Unlock()
	accounts.WriteJSON(w, http.StatusOK, v)
}

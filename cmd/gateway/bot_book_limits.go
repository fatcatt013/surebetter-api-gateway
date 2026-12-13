package main

import (
	"encoding/json"
	"maps"
)

// Roadmap 1b (spec surebetter-common/docs/superpowers/specs/2026-12-13-bot-1b-measured-limits-stake-room-design.md):
// the bookmaker limits of the bot settings and the agent's Place observation.

// bookLimits is the settings' bookLimits part (bot_settings.limits_json, migration 25): Measured switches the measured
// limit levels on for rule 3 (off by default: only the hand-set limit index counts); SelectionCaps is the most an
// account may have staked on one selection at each bookmaker (Kč; a bookmaker absent = no cap, the default for all).
type bookLimits struct {
	Measured      bool             `json:"measured"`
	SelectionCaps map[string]int64 `json:"selectionCaps"`
}

// maxSelectionCaps is the most bookmakers with a selection cap.
const maxSelectionCaps = 20

// bookLimitsFrom decodes a stored limits_json; "" or anything unreadable or out of range is the defaults (off, no
// caps). SelectionCaps is never nil.
func bookLimitsFrom(js string) bookLimits {
	var bl bookLimits
	if js == "" || json.Unmarshal([]byte(js), &bl) != nil || !validSelectionCaps(bl.SelectionCaps) {
		return bookLimits{SelectionCaps: map[string]int64{}}
	}
	if bl.SelectionCaps == nil {
		bl.SelectionCaps = map[string]int64{}
	}
	return bl
}

// validSelectionCaps: at most maxSelectionCaps bookmakers [a-z0-9]{1,40}, each cap 1–maxKc Kč.
func validSelectionCaps(caps map[string]int64) bool {
	if len(caps) > maxSelectionCaps {
		return false
	}
	for book, kc := range caps {
		if !bookmakerPattern.MatchString(book) || kc < 1 || kc > maxKc {
			return false
		}
	}
	return true
}

// bookLimitsIn is the PUT body's bookLimits: any subset (absent or null = unchanged). selectionCaps replaces the whole
// map; a cap of 0 leaves that bookmaker without one.
type bookLimitsIn struct {
	Measured      *bool             `json:"measured"`
	SelectionCaps *map[string]int64 `json:"selectionCaps"`
}

// apply returns js (a stored limits_json) with in's fields as JSON; false: a cap out of range (0–maxKc, a bookmaker
// not [a-z0-9]{1,40}, more than maxSelectionCaps).
func (in bookLimitsIn) apply(js string) (string, bool) {
	bl := bookLimitsFrom(js)
	if in.Measured != nil {
		bl.Measured = *in.Measured
	}
	if in.SelectionCaps != nil {
		caps := map[string]int64{}
		for book, kc := range *in.SelectionCaps {
			if kc < 0 || kc > maxKc || !bookmakerPattern.MatchString(book) {
				return js, false
			}
			if kc > 0 {
				caps[book] = kc
			}
		}
		if !validSelectionCaps(caps) {
			return js, false
		}
		bl.SelectionCaps = caps
	}
	return mustJSON(bl), true
}

// view is bl as the settings answer it (a copy of the caps).
func (bl bookLimits) view() bookLimits {
	return bookLimits{Measured: bl.Measured, SelectionCaps: maps.Clone(bl.SelectionCaps)}
}

// placeObs is how a leg's live Place press was answered (a final event's legs[].place, the bot's PlaceObservation):
// result confirmed, placed, unconfirmed, refused, odds_changed or error; Ms the press → the answer; Trimmed the
// confirmation showed less than was typed; MaxStake the maximum the site revealed (0 = none).
type placeObs struct {
	Result   string  `json:"result"`
	Ms       *int64  `json:"ms,omitempty"`
	Trimmed  bool    `json:"trimmed,omitempty"`
	MaxStake float64 `json:"max_stake,omitempty"`
}

// placeResults are the results a placeObs may carry.
var placeResults = map[string]bool{"confirmed": true, "placed": true, "unconfirmed": true, "refused": true, "odds_changed": true, "error": true}

// maxPlaceMs is the longest press → answer time kept (an hour).
const maxPlaceMs = 3_600_000

// placeObsOf is p as it is kept: nil when absent or its result is unknown; an ms out of 0–maxPlaceMs and a max_stake
// out of (0, maxKc] are dropped.
func placeObsOf(p *placeObs) *placeObs {
	if p == nil || !placeResults[p.Result] {
		return nil
	}
	out := &placeObs{Result: p.Result, Trimmed: p.Trimmed}
	if p.Ms != nil && *p.Ms >= 0 && *p.Ms <= maxPlaceMs {
		ms := *p.Ms
		out.Ms = &ms
	}
	if p.MaxStake > 0 && p.MaxStake <= maxKc {
		out.MaxStake = p.MaxStake
	}
	return out
}

// placeObsOfRaw is a final leg's raw place as it is kept (placeObsOf): nil when absent, null or not that shape.
func placeObsOfRaw(raw json.RawMessage) *placeObs {
	if len(raw) == 0 {
		return nil
	}
	var p placeObs
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return placeObsOf(&p)
}

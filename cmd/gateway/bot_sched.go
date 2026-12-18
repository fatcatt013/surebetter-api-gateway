package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
	"github.com/surebetter/api-gateway/internal/arbfilter"
)

const (
	// orderMemory is how long a running order waits for its final event before it ends outcome_unknown,
	// counted from its send and again from each flow event.
	orderMemory = 10 * time.Minute
	// waitExpiry is how long an order may wait for a free agent before it ends stopped ("Expired · …").
	waitExpiry = 20 * time.Second
)

const (
	orderWaiting = "waiting"
	orderRunning = "running"
)

// botLeg is one leg of an order, as the app sends it.
type botLeg struct {
	Bookmaker       string   `json:"bookmaker"`
	MatchURL        string   `json:"match_url"`
	SourceID        string   `json:"source_id"`
	SourceMarketRef string   `json:"source_market_ref"`
	MarketName      string   `json:"market_name"`
	Label           string   `json:"label"`
	Odds            float64  `json:"odds"`
	Stake           float64  `json:"stake"`
	OutcomeID       string   `json:"outcome_id"` // the leg's canonical side (OVER, UNDER, HOME, a team …); "" from an older app
	FairOdds        *float64 `json:"fair_odds"`  // consensus fair odds of this leg (rule 2); nil = unknown
	// LimitLevel is the leg's bookmaker's level in the chosen agent's limit index (rule 3): 0 Normal,
	// 1 Some limits, 2 Strict. The gateway sets it when the order is sent (an order body's is ignored;
	// a Try body's is used as given). nil: not sent yet, or an order older than Phase 3b.
	LimitLevel *int `json:"limit_level,omitempty"`
	// MatchState is the match's state at this leg's bookmaker as the app or auto mode sent it ("running", "break",
	// "interrupted", "unknown"; "" = not sent = unknown), MatchStateText that book's own text (at most 120
	// characters), MatchStateSince since when (Unix ms, 0 = unknown). Information for the agent; kept with the order.
	MatchState      string `json:"match_state,omitempty"`
	MatchStateText  string `json:"match_state_text,omitempty"`
	MatchStateSince int64  `json:"match_state_since,omitempty"`
}

// maxMatchStateText is the longest match_state_text an order leg may carry (characters).
const maxMatchStateText = 120

// matchStates are the match_state values an order and its legs may carry ("" = not sent = unknown).
var matchStates = map[string]bool{"": true, "running": true, "break": true, "interrupted": true, "unknown": true}

// orderMatchState is s when an order may carry it, else "" (auto mode passes the engine's value through it).
func orderMatchState(s string) string {
	if matchStates[s] {
		return s
	}
	return ""
}

// botBankroll is the app's bankroll settings when the owner sent the order (odds drop), passed to the
// agent as received: with odds drop "rearb" it sizes the stakes again from them.
type botBankroll struct {
	Mode       string  `json:"mode"`        // "split" or "maxleg"
	Total      float64 `json:"total"`       // Kč, split mode
	MaxLeg     float64 `json:"max_leg"`     // Kč, maxleg mode
	AnchorBook *string `json:"anchor_book"` // maxleg: the bookmaker that gets max_leg; null = the favourite
	Rounding   int     `json:"rounding"`    // 1, 10 or 100
}

// botOrderIn is the POST /api/me/bot/orders body. match, market, live and profit_pct are for display
// only; market_type, line, is_live, sport and rounding go to the agent (its rules), all optional;
// min_profit_pct and bankroll go to the agent too (odds drop), optional.
type botOrderIn struct {
	ArbKey     string   `json:"arb_key"`
	Legs       []botLeg `json:"legs"`
	Match      string   `json:"match"`
	Market     string   `json:"market"`
	Live       bool     `json:"live"`
	ProfitPct  float64  `json:"profit_pct"`
	MarketType string   `json:"market_type"`
	Line       *float64 `json:"line"` // nil: the market has no line
	IsLive     bool     `json:"is_live"`
	Sport      string   `json:"sport"`
	Rounding   *int     `json:"rounding"` // 1, 10 or 100; nil = 1
	// MinProfitPct is the profit % the order must keep when the odds drop (the app's filter minimum,
	// else 2); nil = none (an older app: the order goes strict).
	MinProfitPct *float64     `json:"min_profit_pct"`
	Bankroll     *botBankroll `json:"bankroll"` // nil = none (an older app: the order goes strict)
	// EventID is the arb's match (auto-mode contract §4.2, at most 128 characters); "" = read it from the arb key
	// (orderEventID).
	EventID string `json:"event_id"`
	// MatchState is the arb's match state (its match_state, see botLeg.MatchState); "" = not sent = unknown.
	MatchState string `json:"match_state"`
	// StartTime is the match's start (the arb's start_time, Unix ms; bankroll P2 contract §2.1). A value that is not a
	// positive whole number is dropped (startTimeOf), never refused.
	StartTime json.RawMessage `json:"start_time"`
}

// maxStartTime bounds a start_time (Unix ms, the year 5138): anything larger is not a time.
const maxStartTime = 1e14

// startTimeOf is a start_time as sent: a positive whole number of Unix ms, else 0 (absent, null, a string, a fraction).
func startTimeOf(raw json.RawMessage) int64 {
	var v float64
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil || !(v > 0) || v != math.Trunc(v) || v > maxStartTime {
		return 0
	}
	return int64(v)
}

// agentLeg is a leg as the agent receives it: the app's leg plus the window the gateway reserved.
type agentLeg struct {
	botLeg
	WindowID string `json:"window_id"`
}

// botOrderMsg is the order the agent's bot socket receives ({"type":"order","order":…}). dry_run,
// max_leg, rules_on, max_order and odds_drop are the user's settings when it is sent (odds_drop strict
// for an order without min_profit_pct or bankroll).
type botOrderMsg struct {
	OrderID    string     `json:"order_id"`
	ArbKey     string     `json:"arb_key"`
	DryRun     bool       `json:"dry_run"`
	Legs       []agentLeg `json:"legs"`
	MarketType string     `json:"market_type"`
	Line       *float64   `json:"line"`
	IsLive     bool       `json:"is_live"`
	Sport      string     `json:"sport"`
	Match      string     `json:"match"`
	Rounding   int        `json:"rounding"`
	MaxLeg     int64      `json:"max_leg"`  // Kč, 0 = no limit
	RulesOn    []string   `json:"rules_on"` // never null
	// Odds drop: the mode (oddsDropOf), the order's minimum profit % and bankroll (absent when the app
	// sent none) and the settings' maxOrder (Kč, 0 = no limit).
	OddsDrop     string       `json:"odds_drop"`
	MinProfitPct *float64     `json:"min_profit_pct,omitempty"`
	Bankroll     *botBankroll `json:"bankroll,omitempty"`
	MaxOrder     int64        `json:"max_order"`
	Source       string       `json:"source"` // "app" or "auto" (the automatic mode); agents that do not know it ignore it
	// MatchState is the arb's match state as the order was posted with it; omitted when it was not sent (unknown).
	MatchState string `json:"match_state,omitempty"`
	// StartTime is the match's start (Unix ms); omitted when unknown (bankroll P2 contract §2.1).
	StartTime int64 `json:"start_time,omitempty"`
	// ClockZones and Clocks (protocol 14, roadmap 1d): the no-bet zones of the order's sport and the clock readings
	// the gateway found it outside them with (each reading's age_ms set at the send); omitted when the order carries
	// no zones. The agent checks them again at its commit. A live order of a sport with a late part (lateClockSports)
	// carries Clocks also without zones (the agent's late-game rules; an older agent ignores them).
	ClockZones []clockZone    `json:"clock_zones,omitempty"`
	Clocks     []clockReading `json:"clocks,omitempty"`
}

// orderInfo is an order's display fields and the arb's fields the agent gets (bot_orders.info_json).
type orderInfo struct {
	Match      string   `json:"match"`
	Market     string   `json:"market"`
	Live       bool     `json:"live"`
	ProfitPct  float64  `json:"profitPct"`
	MarketType string   `json:"marketType"`
	Line       *float64 `json:"line"`
	IsLive     bool     `json:"isLive"`
	Sport      string   `json:"sport"`
	Rounding   int      `json:"rounding"` // 0 in rows older than Phase 3
	// Bankroll is the app's bankroll settings (odds drop); nil = none. MinProfitPct is the order's
	// minimum profit % (0 = none), kept in its own column (bot_orders.min_profit_pct), not in info_json.
	Bankroll     *botBankroll `json:"bankroll,omitempty"`
	MinProfitPct float64      `json:"-"`
	// FirstDetectedAt is the arb's first_detected_at when an auto order was made of it (auto mode's "same prices"
	// rule reads it back after a restart); 0 for app orders.
	FirstDetectedAt int64 `json:"firstDetectedAt,omitempty"`
	// MatchState is the arb's match state the order was posted with ("" = not sent = unknown).
	MatchState string `json:"matchState,omitempty"`
	// StartTime is the match's start (Unix ms, 0 = unknown): the bankroll's expected end of a leg (legExpectedEnd).
	StartTime int64 `json:"startTime,omitempty"`
	// ClockZone is the no-bet zone text of an order sent by hand inside a zone or with its clock unknown
	// (clock_zones.go: "No-bet zone · Tipsport 86′ · from 85′"); "" = none. Shown only, the order went.
	ClockZone string `json:"clockZone,omitempty"`
}

// infoOf is in's display and arb fields as info_json keeps them (rounding 1 when absent), with its
// odds-drop fields.
func infoOf(in botOrderIn) orderInfo {
	rounding := 1
	if in.Rounding != nil {
		rounding = *in.Rounding
	}
	info := orderInfo{Match: in.Match, Market: in.Market, Live: in.Live, ProfitPct: in.ProfitPct, MarketType: in.MarketType, Line: in.Line,
		IsLive: in.IsLive, Sport: in.Sport, Rounding: rounding, Bankroll: in.Bankroll, MatchState: in.MatchState,
		StartTime: startTimeOf(in.StartTime)}
	if in.MinProfitPct != nil {
		info.MinProfitPct = *in.MinProfitPct
	}
	return info
}

// oddsDropOf is the odds-drop mode an order with info goes with under st: the setting, but strict
// when the order lacks min_profit_pct or bankroll (an older app).
func oddsDropOf(st accounts.BotSettings, info orderInfo) string {
	if oddsDropMode(st.OddsDrop) == oddsDropRearb && info.MinProfitPct > 0 && info.Bankroll != nil {
		return oddsDropRearb
	}
	return oddsDropStrict
}

// oddsDropUnder is the odds-drop mode o goes with under st: oddsDropOf, but strict for an order whose stakes auto mode
// scaled down to the stake room (roomSized): keep mode would size it again from the order's full bankroll, over the room.
func (o *botOrder) oddsDropUnder(st accounts.BotSettings) string {
	if o.roomSized {
		return oddsDropStrict
	}
	return oddsDropOf(st, o.info)
}

// storedLeg is a leg as bot_orders.legs_json keeps it: the app's leg, its window and its last step.
// A final event that reports the legs replaces Stake and Odds with what was really staked (odds 0
// in the report keeps the ordered odds) and sets Placed.
type storedLeg struct {
	botLeg
	WindowID string `json:"windowId"`
	Step     string `json:"step"`
	StepAt   int64  `json:"stepAt"` // Unix ms; 0 = no step yet
	Placed   *bool  `json:"placed"` // nil: not reported (running, or an agent older than Phase 3)
	// TicketID is the ticket number the site's slip confirmation showed for this leg (a final event's ticket_id,
	// bankroll P2 contract §2.2); "" = none.
	TicketID string `json:"ticketId,omitempty"`
	// Released: the agent will never play this leg (leg_step "released", rule 5); its window is no
	// longer reserved and Placed is false.
	Released bool `json:"released,omitempty"`
	// Place is how the leg's live Place press was answered (a final event's legs[].place, roadmap 1b; placeObsOf):
	// the measured limits' sample and a revealed maximum stake. nil = none reported. Never sent to an agent.
	Place *placeObs `json:"place,omitempty"`
	// Cashout is the confirmed cashout amount of this placed leg (Kč), from a cashed_out final event's legs[].cashout
	// (stuck mode's or the giant error's in-pair cashout, bot 2026-12-13); nil = none reported. The ledger stores it as
	// the leg's result (cashed_out, payout = Cashout) when the order ends. Never sent to an agent.
	Cashout *float64 `json:"cashout,omitempty"`
}

// botOrder is a waiting or running order, in memory until its final state.
type botOrder struct {
	id     string
	userID int64
	codeID int64 // the agent it was sent to; only it may post the order's events. 0 while waiting
	arbKey string
	boot   string // that agent's boot id when the order was sent; "" = none
	state  string // orderWaiting or orderRunning
	reason string // why it waits
	dryRun bool   // the setting when it was sent (while waiting: when it was posted)
	// oddsDrop: the odds-drop mode it was sent with (oddsDropOf; while waiting: when it was posted)
	oddsDrop string
	stake    int64 // Kč, the legs' stakes summed, rounded
	info     orderInfo
	legs     []storedLeg
	created  time.Time
	sent     time.Time
	// deadline: a running order without a final event by then ends outcome_unknown (send +
	// orderMemory, pushed to at least now + orderMemory by each flow event).
	deadline time.Time
	flow     string // the agent's last flow object, compact JSON; "" = none yet
	// dayChecked: the POST that created it just checked the day limit (cleared when that POST ends).
	dayChecked   bool
	accepted     bool // the agent posted "accepted" (a later stop is an order result alert)
	stuckAlerted bool // its stuck alert was raised (once per order)
	// source is "app" or "auto" (bot_orders.source); eventID its match (bot_orders.event_id, "" = unknown).
	source  string
	eventID string
	// score: the arb's score snapshot when the order was created (bot_orders.score_json; "" = none). Never sent to the agent.
	score string
	// forceDry: an auto order in auto mode Dry run goes dry whatever the controller's mode (effectiveDryRun).
	forceDry  bool
	stuckSeen bool // its first stuck flow was seen (the auto pause trigger, dry runs too)
	// roomSized: auto mode scaled its stakes down to the stake room (roadmap 1b): it goes strict (oddsDropUnder), so keep
	// mode never re-sizes it from the full bankroll back over the room.
	roomSized bool
	// clockZones and clocks: the no-bet zones it carries to the agent and the readings it was found outside them with
	// (clock_zones.go), or for a sport with a late part the readings without zones; nil = none. With zones it goes only
	// to a protocol-14 agent (agentTakes); readings alone go to any.
	clockZones []clockZone
	clocks     []clockReading
}

func (o *botOrder) legsJSON() string {
	js, _ := json.Marshal(o.legs) // plain structs: cannot fail
	return string(js)
}

// message is o as an agent receives it under the settings st, its legs in windows ("" = none) at
// levels (the agent's limit index).
func (o *botOrder) message(st accounts.BotSettings, windows [2]string, levels [2]int) botOrderMsg {
	rules := rulesOnList(st.RulesOn)
	if o.isAuto() { // rule 5 is never on for an auto order (auto-mode decision 6)
		rules = slices.DeleteFunc(rules, func(id string) bool { return id == ruleGiantError })
	}
	msg := botOrderMsg{OrderID: o.id, ArbKey: o.arbKey, DryRun: st.DryRun || o.forceDry, MarketType: o.info.MarketType, Line: o.info.Line,
		IsLive: o.info.IsLive, Sport: o.info.Sport, Match: o.info.Match, Rounding: o.info.Rounding, MaxLeg: st.MaxLeg,
		RulesOn: rules, OddsDrop: o.oddsDropUnder(st), Bankroll: o.info.Bankroll, MaxOrder: st.MaxOrder, Source: o.sourceOrApp(),
		MatchState: o.info.MatchState, StartTime: o.info.StartTime, ClockZones: o.clockZones, Clocks: o.clocks} // clock ages set by trySendLocked
	if o.info.MinProfitPct > 0 {
		min := o.info.MinProfitPct
		msg.MinProfitPct = &min
	}
	for i, l := range o.legs {
		l.LimitLevel = &levels[i]
		msg.Legs = append(msg.Legs, agentLeg{botLeg: l.botLeg, WindowID: windows[i]})
	}
	return msg
}

// ruleGiantError is rule 5's id (one unhedged leg); auto orders never carry it.
const ruleGiantError = "giant-error"

// Order sources (bot_orders.source).
const (
	sourceApp  = "app"
	sourceAuto = "auto"
)

func (o *botOrder) isAuto() bool { return o.source == sourceAuto }

// sourceOrApp is o's source, "app" when unset (an app order, a Try).
func (o *botOrder) sourceOrApp() string {
	if o.isAuto() {
		return sourceAuto
	}
	return sourceApp
}

// orderEventID is an order's match: the body's event_id, else the arb key's first two ":"-separated parts when it
// has at least four (event ids are "<sport>:<hash>", arb keys "<event_id>:<market_type>:<line>"), else "".
func orderEventID(in botOrderIn) string {
	if in.EventID != "" {
		return in.EventID
	}
	if parts := strings.Split(in.ArbKey, ":"); len(parts) >= 4 {
		return parts[0] + ":" + parts[1]
	}
	return ""
}

// effects is what a hub change must do once b.mu is released: database writes, botEvent messages
// and {"type":"bot"} notices.
type effects struct {
	writes []func() error
	events []userMsg
	users  []int64
	later  []func() // after the messages, outside both locks: the Telegram alerts (they read the link and queue a job)
}

type userMsg struct {
	userID  int64
	payload []byte
}

func (fx *effects) write(f func() error) { fx.writes = append(fx.writes, f) }

func (fx *effects) notify(userID int64) {
	if !slices.Contains(fx.users, userID) {
		fx.users = append(fx.users, userID)
	}
}

// release unlocks b.mu and carries out fx: the database writes first, in order (b.dbMu is taken
// before b.mu is released, so the writes of successive changes never overtake each other), then the
// botEvents, then one {"type":"bot"} per user. A failed write is logged.
func (b *botHub) release(fx *effects) {
	b.dbMu.Lock()
	b.mu.Unlock()
	for _, w := range fx.writes {
		if err := w(); err != nil {
			log.Error().Err(err).Msg("bot database write failed")
		}
	}
	b.dbMu.Unlock()
	for _, m := range fx.events {
		b.reg.sendUser(m.userID, m.payload)
	}
	for _, id := range fx.users {
		b.changed(id)
	}
	for _, f := range fx.later {
		f()
	}
}

// loadSettings caches userID's settings (call without b.mu). A database error is returned and
// leaves them uncached: they are never replaced by the defaults (a settings PUT answers 500, a new
// order is refused). A pause decided while they were unreadable (memPause) is applied to the
// settings read here and stored.
func (b *botHub) loadSettings(userID int64) error {
	b.loadAlertSettings(userID)
	b.loadHistory(userID) // the measured limits and the stake room (roadmap 1b), before any order is picked
	b.mu.Lock()
	_, ok := b.settings[userID]
	b.mu.Unlock()
	if ok {
		return nil
	}
	st := accounts.DefaultBotSettings()
	if b.acc != nil {
		var err error
		if st, err = b.acc.BotSettings(userID); err != nil {
			log.Error().Err(err).Int64("user", userID).Msg("bot settings read failed")
			return err
		}
	}
	b.mu.Lock()
	if _, ok := b.settings[userID]; ok {
		b.mu.Unlock()
		return nil
	}
	fx := &effects{}
	if reason, ok := b.memPause[userID]; ok {
		delete(b.memPause, userID)
		st.Paused, st.PausedReason = true, reason
		b.saveSettingsLocked(userID, st, fx)
		log.Warn().Int64("user", userID).Str("reason", reason).Msg("bots pause stored once the settings could be read")
	} else {
		b.settings[userID] = st
	}
	b.release(fx)
	return nil
}

// settingsLocked is userID's cached settings, or the defaults with a pause decided in memory while
// they were unreadable (memPause). b.mu must be held.
func (b *botHub) settingsLocked(userID int64) accounts.BotSettings {
	if st, ok := b.settings[userID]; ok {
		return st
	}
	st := accounts.DefaultBotSettings()
	if reason, ok := b.memPause[userID]; ok {
		st.Paused, st.PausedReason = true, reason
	}
	return st
}

// saveSettingsLocked caches st and queues its write. b.mu must be held.
func (b *botHub) saveSettingsLocked(userID int64, st accounts.BotSettings, fx *effects) {
	b.settings[userID] = st
	if b.acc != nil {
		fx.write(func() error { return b.acc.SaveBotSettings(userID, st) })
	}
}

// botEventMsg is the {"type":"botEvent"} message the user's non-bot /ws sockets receive.
type botEventMsg struct {
	Type      string          `json:"type"`
	OrderID   string          `json:"order_id"`
	ArbKey    string          `json:"arb_key"`
	Event     string          `json:"event"`
	Bookmaker string          `json:"bookmaker,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Step      string          `json:"step,omitempty"`
	Flow      json.RawMessage `json:"flow,omitempty"`      // event flow only
	WindowID  string          `json:"window_id,omitempty"` // proxy_safety_close only
	AgentID   int64           `json:"agent_id,omitempty"`  // proxy_safety_close only
}

// relayLocked queues ev as a botEvent of o for the user's non-bot sockets. b.mu must be held.
func (b *botHub) relayLocked(fx *effects, o *botOrder, ev botEventMsg) {
	ev.Type, ev.OrderID, ev.ArbKey = "botEvent", o.id, o.arbKey
	payload, _ := json.Marshal(ev) // plain struct: cannot fail
	fx.events = append(fx.events, userMsg{userID: o.userID, payload: payload})
}

var (
	errBotOffline   = errors.New("bot_offline")
	errBookNotReady = errors.New("book_not_ready")
	errBotsPaused   = errors.New("bots_paused")
	errOrderExists  = errors.New("order_exists")
	errLimitLeg     = errors.New("limit_leg")
	errLimitOrder   = errors.New("limit_order")
	errLimitDay     = errors.New("limit_day")
)

// validOrder checks a new order: the shape every order body has (validTry), an arb key and each
// leg's selection id.
func validOrder(o botOrderIn) bool {
	if strings.TrimSpace(o.ArbKey) == "" || !validTry(o) {
		return false
	}
	for _, l := range o.Legs {
		if strings.TrimSpace(l.SourceID) == "" {
			return false
		}
	}
	return true
}

// validTry checks the shape every order body has, a Try's too (which may leave out the arb key and
// the selection ids): an arb key of at most 256 bytes, exactly 2 legs at different bookmakers
// (non-empty, no surrounding spaces), each with odds above 1 and a stake above 0 and at most maxKc
// (so stake sums never overflow); match and market at most 200 characters, a finite profit_pct and
// the arb fields (validArbFields) and the odds-drop fields (validOddsDropFields).
func validTry(o botOrderIn) bool {
	if len(o.ArbKey) > 256 || len(o.Legs) != 2 || o.Legs[0].Bookmaker == o.Legs[1].Bookmaker || runeLen(o.Match) > 200 ||
		runeLen(o.Market) > 200 || math.IsNaN(o.ProfitPct) || math.IsInf(o.ProfitPct, 0) || !validArbFields(o) || !validOddsDropFields(o) {
		return false
	}
	for _, l := range o.Legs {
		if strings.TrimSpace(l.Bookmaker) == "" || l.Bookmaker != strings.TrimSpace(l.Bookmaker) || !(l.Odds > 1) || !(l.Stake > 0) || !(l.Stake <= maxKc) {
			return false
		}
	}
	return true
}

// validArbFields checks the fields the agent's rules read: market_type at most 64 and sport at most
// 40 characters, event_id at most 128, rounding absent or 1, 10 or 100, match_state absent or one of matchStates,
// each leg's outcome_id at most 120 characters, its fair_odds absent, null or above 1, its match_state absent or
// one of matchStates, its match_state_text at most 120 characters and its match_state_since not negative.
func validArbFields(o botOrderIn) bool {
	if runeLen(o.MarketType) > 64 || runeLen(o.Sport) > 40 || runeLen(o.EventID) > 128 || (o.Rounding != nil && *o.Rounding != 1 && *o.Rounding != 10 && *o.Rounding != 100) ||
		!matchStates[o.MatchState] {
		return false
	}
	for _, l := range o.Legs {
		if runeLen(l.OutcomeID) > 120 || (l.FairOdds != nil && !(*l.FairOdds > 1)) || !matchStates[l.MatchState] ||
			runeLen(l.MatchStateText) > maxMatchStateText || l.MatchStateSince < 0 {
			return false
		}
	}
	return true
}

// validOddsDropFields checks the odds-drop fields (each optional, null = absent): min_profit_pct
// above 0 and at most 100; bankroll with mode split or maxleg, total and max_leg 0–10 000 000 (not
// necessarily whole: the agent checks them again), anchor_book null or at most 64 characters and
// rounding 1, 10 or 100.
func validOddsDropFields(o botOrderIn) bool {
	if p := o.MinProfitPct; p != nil && !(*p > 0 && *p <= 100) {
		return false
	}
	br := o.Bankroll
	if br == nil {
		return true
	}
	return (br.Mode == "split" || br.Mode == "maxleg") && br.Total >= 0 && br.Total <= maxKc && br.MaxLeg >= 0 && br.MaxLeg <= maxKc &&
		(br.AnchorBook == nil || runeLen(*br.AnchorBook) <= 64) && (br.Rounding == 1 || br.Rounding == 10 || br.Rounding == 100)
}

// submitted is the 202 answer to a new order.
type submitted struct {
	OrderID string `json:"order_id"`
	State   string `json:"state"` // "sent" or "waiting"
	Reason  string `json:"reason,omitempty"`
	// Zone: the order was sent inside a no-bet zone of its sport, or with its clock unknown (clock_zones.go). Shown,
	// never refused.
	Zone string `json:"zone,omitempty"`
}

// submit takes a valid order: the checks (paused, same arb key, limits, agents) in the contract's
// order, then the row, then it goes now or waits.
func (b *botHub) submit(userID int64, in botOrderIn) (submitted, error) {
	if err := b.loadSettings(userID); err != nil {
		return submitted{}, err // never decided on the defaults
	}
	if b.clocks != nil && in.IsLive {
		b.mu.Lock()
		clocked := clocksFor(b.autoSettingsLocked(userID), arbfilter.BaseSport(in.Sport))
		b.mu.Unlock()
		if clocked { // read its clock now when the cache has never read it (outside b.mu, at most 1 s)
			b.clocks.Prefetch(context.Background(), orderEventID(in))
		}
	}
	b.mu.Lock()
	fx := &effects{}
	b.expireLocked(fx)
	res, err := b.submitLocked(userID, in, fx)
	b.release(fx)
	return res, err
}

func (b *botHub) submitLocked(userID int64, in botOrderIn, fx *effects) (submitted, error) {
	st := b.settingsLocked(userID)
	if st.Paused {
		return submitted{}, errBotsPaused
	}
	for _, o := range b.orders {
		if o.userID == userID && o.arbKey == in.ArbKey {
			return submitted{}, errOrderExists
		}
	}
	sum := in.Legs[0].Stake + in.Legs[1].Stake
	if st.MaxLeg > 0 && (in.Legs[0].Stake > float64(st.MaxLeg) || in.Legs[1].Stake > float64(st.MaxLeg)) {
		return submitted{}, errLimitLeg
	}
	if st.MaxOrder > 0 && sum > float64(st.MaxOrder) {
		return submitted{}, errLimitOrder
	}
	stake := int64(math.Round(sum))
	now := b.now()
	dayChecked := !st.DryRun && st.PerDay > 0 && b.acc != nil
	if dayChecked {
		from, to := pragueDayOf(now)
		b.dbMu.Lock() // the writes of earlier changes are done once it is ours
		day, err := b.acc.BotOrderDay(userID, from.UnixMilli(), to.UnixMilli())
		b.dbMu.Unlock()
		if err != nil {
			return submitted{}, err
		}
		if stake > st.PerDay-day.LiveStake {
			return submitted{}, errLimitDay
		}
	}
	online, capable := false, false
	for _, p := range b.agents[userID] {
		if p.proto < botProto {
			continue
		}
		online = true
		capable = capable || (p.hasWindow(in.Legs[0].Bookmaker) && p.hasWindow(in.Legs[1].Bookmaker))
	}
	if !online {
		return submitted{}, errBotOffline
	}
	if !capable {
		return submitted{}, errBookNotReady
	}
	o := &botOrder{id: newOrderID(), userID: userID, arbKey: in.ArbKey, state: orderWaiting, dryRun: st.DryRun, stake: stake,
		info: infoOf(in), created: now, dayChecked: dayChecked, source: sourceApp, eventID: orderEventID(in)}
	o.oddsDrop = oddsDropOf(st, o.info)
	o.score = b.currentScore(in.ArbKey)
	// The no-bet zones (clock_zones.go): inside or unknown is shown, outside goes with the zones. A sport with a late part
	// sends the readings with or without zones (the agent's late-game rules).
	if cfg, sport := b.autoSettingsLocked(userID), arbfilter.BaseSport(in.Sport); in.IsLive && clocksFor(cfg, sport) {
		readings := b.peekClocks(o.eventID, now.UnixMilli())
		inZone := false
		if zones := zonesFor(cfg, sport); len(zones) > 0 {
			if res, text := zoneCheck(zones, readings, now.UnixMilli()); res != zoneOut {
				o.info.ClockZone, inZone = text, true
			} else {
				o.clockZones = zones
			}
		}
		if !inZone || lateClockSports[sport] {
			o.clocks = readingsWithAge(readings, now.UnixMilli())
		}
	}
	for _, l := range in.Legs {
		l.LimitLevel = nil // set from the chosen agent's limit index when it is sent
		o.legs = append(o.legs, storedLeg{botLeg: l})
	}
	b.orders[o.id] = o
	if b.acc != nil {
		row := accounts.BotOrderRow{ID: o.id, UserID: userID, ArbKey: o.arbKey, State: orderWaiting, DryRun: o.dryRun, Stake: stake,
			InfoJSON: mustJSON(o.info), LegsJSON: o.legsJSON(), CreatedAt: now.UnixMilli(), OddsDrop: o.oddsDrop, MinProfitPct: o.info.MinProfitPct,
			Source: o.source, EventID: o.eventID, ScoreJSON: o.score}
		fx.write(func() error { return b.acc.InsertBotOrder(row) })
	}
	b.autoTrackLocked(o, orderWaiting)
	fx.notify(userID)
	b.dispatchLocked(userID, fx)
	o.dayChecked = false // from now on a live send checks the day limit again
	if o.state == orderRunning {
		return submitted{OrderID: o.id, State: "sent", Zone: o.info.ClockZone}, nil
	}
	return submitted{OrderID: o.id, State: orderWaiting, Reason: o.reason, Zone: o.info.ClockZone}, nil
}

// shortID is the first 8 characters of an order id, as the app shows it.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func mustJSON(v any) string {
	js, _ := json.Marshal(v) // plain structs: cannot fail
	return string(js)
}

// hasWindow reports whether the agent has a window of book that is idle, busy or logging_in (one that can become free).
func (p *botPresence) hasWindow(book string) bool {
	for _, w := range p.windows {
		if w.Bookmaker == book && (w.State == "idle" || w.State == "busy" || w.State == "logging_in") {
			return true
		}
	}
	return false
}

// windowState is the state of the agent's window id in its last status ("" = no such window).
func (p *botPresence) windowState(id string) string {
	for _, w := range p.windows {
		if w.ID == id {
			return w.State
		}
	}
	return ""
}

// reservedLocked maps userID's agents to their reserved windows: code id → window id → order id.
// A window is reserved from the moment an order is sent to it until the order's final state. b.mu
// must be held.
func (b *botHub) reservedLocked(userID int64) map[int64]map[string]string {
	out := map[int64]map[string]string{}
	for _, o := range b.orders {
		if o.userID != userID || o.state != orderRunning {
			continue
		}
		if out[o.codeID] == nil {
			out[o.codeID] = map[string]string{}
		}
		for _, l := range o.legs {
			if !l.Released { // its window was given back while the order runs
				out[o.codeID][l.WindowID] = o.id
			}
		}
	}
	return out
}

// commandWindowsLocked maps userID's agents to the windows that have a window command waiting for
// the agent's answer: code id → window ids. The scheduler leaves them alone meanwhile. b.mu must be held.
func (b *botHub) commandWindowsLocked(userID int64) map[int64]map[string]bool {
	out := map[int64]map[string]bool{}
	for _, pc := range b.commands {
		if pc.userID != userID || pc.windowID == "" {
			continue
		}
		if out[pc.codeID] == nil {
			out[pc.codeID] = map[string]bool{}
		}
		out[pc.codeID][pc.windowID] = true
	}
	return out
}

// schedBlockedLocked is the windows the scheduler leaves alone: those with a window command waiting and those held by
// remote control (remoteHeld, set in the same b.mu section as the take's order check). code id → window ids.
func (b *botHub) schedBlockedLocked(userID int64) map[int64]map[string]bool {
	out := b.commandWindowsLocked(userID)
	for codeID := range b.agents[userID] {
		for w := range b.remoteHeld[codeID] {
			if out[codeID] == nil {
				out[codeID] = map[string]bool{}
			}
			out[codeID][w] = true
		}
	}
	return out
}

// ordersLocked is userID's orders in state, oldest first (by creation, then id). b.mu must be held.
func (b *botHub) ordersLocked(userID int64, state string) []*botOrder {
	var out []*botOrder
	for _, o := range b.orders {
		if o.userID == userID && o.state == state {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(x, y *botOrder) int {
		if c := x.created.Compare(y.created); c != 0 {
			return c
		}
		return strings.Compare(x.id, y.id)
	})
	return out
}

// idleWindows is the agent's windows of book that are free as far as the scheduler goes: idle, not reserved, no window
// command pending for it.
func (p *botPresence) idleWindows(book string, reserved map[string]string, commanded map[string]bool) []*botWindow {
	var out []*botWindow
	for i := range p.windows {
		w := &p.windows[i]
		if w.Bookmaker == book && w.State == "idle" && reserved[w.ID] == "" && !commanded[w.ID] {
			out = append(out, w)
		}
	}
	return out
}

// freeWindowLocked is agent codeID's (presence p) window for o's leg i: one of idleWindows of its bookmaker that can
// pay its stake (canPay: every window of an agent below protocol 7) and has the stake room for it (roomOK, roadmap
// 1b), the one idle longest (gateway time of the first status that showed it idle and unreserved), then the lowest
// number. "" = none. b.mu must be held.
func (b *botHub) freeWindowLocked(codeID int64, p *botPresence, o *botOrder, i int, reserved map[string]string, commanded map[string]bool) string {
	var pick *botWindow
	var pickSince time.Time
	for _, w := range p.idleWindows(o.legs[i].Bookmaker, reserved, commanded) {
		if !b.canPay(p, w, o.legs[i].Stake) || !b.roomOK(codeID, w.ID, o, i) {
			continue
		}
		since, ok := p.idleSince[w.ID]
		if !ok {
			since = b.now()
		}
		if pick == nil || since.Before(pickSince) || (since.Equal(pickSince) && w.Number < pick.Number) {
			pick, pickSince = w, since
		}
	}
	if pick == nil {
		return ""
	}
	return pick.ID
}

// pickLocked chooses the agent and windows for o among userID's protocol-2 agents (except skip)
// that have a free window of both legs' bookmakers: fewest reserved windows, then the one whose
// reserved count changed longest ago, then the lowest code id. nil: none. b.mu must be held.
func (b *botHub) pickLocked(o *botOrder, reserved map[int64]map[string]string, skip map[int64]bool) (int64, *botPresence, [2]string) {
	commanded := b.schedBlockedLocked(o.userID)
	var bestID int64
	var best *botPresence
	var bestWins [2]string
	for codeID, p := range b.agents[o.userID] {
		if skip[codeID] || !agentTakes(p, o) {
			continue
		}
		w0 := b.freeWindowLocked(codeID, p, o, 0, reserved[codeID], commanded[codeID])
		w1 := b.freeWindowLocked(codeID, p, o, 1, reserved[codeID], commanded[codeID])
		if w0 == "" || w1 == "" {
			continue
		}
		n, bestN := len(reserved[codeID]), len(reserved[bestID])
		if best == nil || n < bestN || (n == bestN && (p.reservedAt.Before(best.reservedAt) ||
			(p.reservedAt.Equal(best.reservedAt) && codeID < bestID))) {
			bestID, best, bestWins = codeID, p, [2]string{w0, w1}
		}
	}
	return bestID, best, bestWins
}

// startLocked sends waiting order o if it can go now: fewer running orders than ordersAtOnce and an
// agent that can take it. Its two windows are reserved at once; the order becomes running (row,
// botEvent "sent", {"type":"bot"}). An agent whose socket does not take the order (send buffer
// full: not draining) is left out and the pick repeated. Before it is sent the settings are checked
// again (they may have changed while it waited): paused → it ends stopped · "Paused"; a leg over
// maxLeg or the legs over maxOrder → "Over the leg limit" / "Over the order limit"; sent live, it
// must still fit the day limit (overDayLocked), else "Over the day limit". false: not sent (it
// waits, or it ended). b.mu must be held.
func (b *botHub) startLocked(o *botOrder, fx *effects) bool {
	st := b.settingsLocked(o.userID)
	if len(b.ordersLocked(o.userID, orderRunning)) >= st.OrdersAtOnce {
		return false
	}
	reserved := b.reservedLocked(o.userID)
	skip := map[int64]bool{}
	for {
		codeID, p, wins := b.pickLocked(o, reserved, skip)
		if p == nil {
			return false
		}
		if reason := overSettings(o, st); reason != "" {
			b.endLocked(o, "stopped", reason, true, fx)
			return false
		}
		if !st.DryRun && st.PerDay > 0 && !o.dayChecked {
			over, err := b.overDayLocked(o, st, fx)
			if err != nil {
				log.Error().Err(err).Str("order_id", o.id).Msg("bot day limit check failed")
				return false // waits; tried again on the next trigger
			}
			if over {
				b.endLocked(o, "stopped", "Over the day limit", true, fx)
				return false
			}
		}
		if !b.trySendLocked(o, codeID, p, wins, st) {
			skip[codeID] = true
			continue
		}
		if b.acc != nil {
			id, dryRun, oddsDrop, legs, at := o.id, o.dryRun, o.oddsDrop, o.legsJSON(), o.sent.UnixMilli()
			fx.write(func() error { return b.acc.MarkBotOrderSent(id, codeID, dryRun, oddsDrop, legs, at) })
		}
		b.sentLocked(o, fx)
		return true
	}
}

// trySendLocked sends o to agent codeID (presence p) for windows wins under the settings st, without blocking. On
// success o is running there: its agent, boot, send time, mode (the setting, or dry for an auto Dry run), odds-drop
// mode, deadline, windows and limit levels are set and the windows are no longer idle. false: the socket did not
// take it (o unchanged). b.mu must be held.
func (b *botHub) trySendLocked(o *botOrder, codeID int64, p *botPresence, wins [2]string, st accounts.BotSettings) bool {
	levels := b.limitLevelsLocked(codeID, o)
	payload, _ := json.Marshal(struct {
		Type  string      `json:"type"`
		Order botOrderMsg `json:"order"`
	}{"order", o.withClockAges(o.message(st, wins, levels), b.now().UnixMilli())})
	if !p.client.trySend(payload) {
		return false
	}
	now := b.now()
	o.state, o.codeID, o.boot, o.sent, o.dryRun, o.reason = orderRunning, codeID, p.boot, now, st.DryRun || o.forceDry, ""
	o.oddsDrop = o.oddsDropUnder(st)
	o.deadline = now.Add(orderMemory)
	for i := range o.legs {
		o.legs[i].WindowID, o.legs[i].LimitLevel = wins[i], &levels[i]
		delete(p.idleSince, wins[i])
	}
	p.reservedAt = now
	return true
}

// sentLocked tells the app that o was sent (botEvent "sent", {"type":"bot"}), keeps auto mode's day current and
// logs it. b.mu must be held.
func (b *botHub) sentLocked(o *botOrder, fx *effects) {
	b.relayLocked(fx, o, botEventMsg{Event: "sent"})
	fx.notify(o.userID)
	b.autoTrackLocked(o, orderRunning)
	wins := []string{o.legs[0].WindowID, o.legs[1].WindowID}
	log.Info().Int64("user", o.userID).Int64("code", o.codeID).Str("order_id", o.id).Str("arb_key", o.arbKey).Str("source", o.sourceOrApp()).
		Strs("windows", wins).Bool("dry_run", o.dryRun).Msg("bot order sent")
}

// overSettings is why o may not be sent under st ("" = it may): paused, or over the leg or order limit.
func overSettings(o *botOrder, st accounts.BotSettings) string {
	switch {
	case st.Paused:
		return "Paused"
	case st.MaxLeg > 0 && (o.legs[0].Stake > float64(st.MaxLeg) || o.legs[1].Stake > float64(st.MaxLeg)):
		return "Over the leg limit"
	case st.MaxOrder > 0 && o.legs[0].Stake+o.legs[1].Stake > float64(st.MaxOrder):
		return "Over the order limit"
	}
	return ""
}

// overDayLocked reports whether sending o live now would take its Prague day's live stake over
// st.PerDay. The writes fx has queued so far are carried out first (under b.dbMu, as release
// would), so the query sees every order sent or ended in this change too; o's own row is counted
// only once. b.mu must be held.
func (b *botHub) overDayLocked(o *botOrder, st accounts.BotSettings, fx *effects) (bool, error) {
	if b.acc == nil {
		return false, nil
	}
	b.dbMu.Lock()
	for _, w := range fx.writes {
		if err := w(); err != nil {
			log.Error().Err(err).Msg("bot database write failed")
		}
	}
	fx.writes = nil
	from, to := pragueDayOf(o.created)
	day, err := b.acc.BotOrderDay(o.userID, from.UnixMilli(), to.UnixMilli())
	b.dbMu.Unlock()
	if err != nil {
		return false, err
	}
	used := day.LiveStake
	if !o.dryRun { // its row (posted live, still waiting) is already in the sum
		used -= o.stake
	}
	return o.stake > st.PerDay-used, nil
}

// waitReasonLocked says why o cannot go now: "Orders at once: <n> running", else what the best placed protocol-2 agent
// (blockedLocked) lacks: money at the first leg's book whose free windows cannot pay ("Not enough money at <Book>
// (<amount> Kč)" or "<Book> balance unknown"), else a free window: "Needs a free <Book> window" or "Needs a free
// <Book> and <Book> window". b.mu must be held.
func (b *botHub) waitReasonLocked(o *botOrder) string {
	st := b.settingsLocked(o.userID)
	if n := len(b.ordersLocked(o.userID, orderRunning)); n >= st.OrdersAtOnce {
		return fmt.Sprintf("Orders at once: %d running", n)
	}
	if len(o.clockZones) > 0 && !b.zoneAgentLocked(o.userID) {
		return noZoneAgentText
	}
	missing, short := b.blockedLocked(o)
	if short != nil {
		return short.waitText()
	}
	if len(missing) == 1 {
		return "Needs a free " + bookLabel(missing[0]) + " window"
	}
	return "Needs a free " + bookLabel(missing[0]) + " and " + bookLabel(missing[1]) + " window"
}

// blockedLocked is the bookmakers of o's legs the best placed protocol-2 agent (fewest missing, then lowest code id)
// has no free window of that can pay the leg's stake; both legs' books when no agent has them all (none at all, or
// one whose socket does not drain). short: for that agent, the first leg (order of o.legs) whose book has free
// windows none of which can pay (nil = none such). b.mu must be held.
func (b *botHub) blockedLocked(o *botOrder) ([]string, *balanceShort) {
	reserved := b.reservedLocked(o.userID)
	commanded := b.schedBlockedLocked(o.userID)
	codes := make([]int64, 0, len(b.agents[o.userID]))
	for codeID := range b.agents[o.userID] {
		codes = append(codes, codeID)
	}
	slices.Sort(codes)
	var missing []string
	var short *balanceShort
	found := false
	for _, codeID := range codes {
		p := b.agents[o.userID][codeID]
		if !agentTakes(p, o) {
			continue
		}
		var m []string
		var sh *balanceShort
		for i, l := range o.legs {
			if b.freeWindowLocked(codeID, p, o, i, reserved[codeID], commanded[codeID]) != "" {
				continue
			}
			m = append(m, l.Bookmaker)
			if ws := p.idleWindows(l.Bookmaker, reserved[codeID], commanded[codeID]); sh == nil && len(ws) > 0 {
				sh = b.shortOf(l.Bookmaker, l.Stake, ws)
				// Windows that can pay but lack the stake room: the room is what is short (roadmap 1b).
				for _, w := range ws {
					if !b.canPay(p, w, l.Stake) {
						continue
					}
					room, _ := b.roomLocked(o.userID, codeID, w.ID, selOf(o, i), o.id)
					if !sh.room || room > sh.amount {
						sh = &balanceShort{book: l.Bookmaker, stake: l.Stake, fresh: true, room: true, amount: room}
					}
				}
			}
		}
		if !found || len(m) < len(missing) {
			found, missing, short = true, m, sh
		}
	}
	if len(missing) == 0 { // no agent at all, or one whose socket does not drain
		missing, short = []string{o.legs[0].Bookmaker, o.legs[1].Bookmaker}, nil
	}
	return missing, short
}

// dispatchLocked sends every waiting order of userID that can go now, oldest first (one that
// cannot go does not block later ones). One that still waits gets its reason; a changed reason is
// relayed (botEvent "waiting"). b.mu must be held.
func (b *botHub) dispatchLocked(userID int64, fx *effects) {
	for _, o := range b.ordersLocked(userID, orderWaiting) {
		if b.startLocked(o, fx) || b.orders[o.id] != o { // sent, or ended (over the day limit)
			continue
		}
		if r := b.waitReasonLocked(o); r != o.reason {
			o.reason = r
			b.relayLocked(fx, o, botEventMsg{Event: orderWaiting, Reason: r})
		}
	}
}

// endLocked ends o in a final state: it leaves memory (its windows are free again: idle since now
// if the agent's last status shows them idle), its row is updated, the app is told (botEvent when
// relay, then {"type":"bot"}). outcome_unknown pauses the user when pauseOnUnknown is on. b.mu must be held.
func (b *botHub) endLocked(o *botOrder, state, reason string, relay bool, fx *effects) {
	if b.orders[o.id] != o {
		return // already ended
	}
	delete(b.orders, o.id)
	now := b.now()
	if o.state == orderRunning {
		if p := b.presenceLocked(o.userID, o.codeID); p != nil {
			p.reservedAt = now
			for _, l := range o.legs {
				if !l.Released && p.windowState(l.WindowID) == "idle" { // a released window may be another order's by now
					p.idleSince[l.WindowID] = now
				}
			}
		}
	}
	if b.acc != nil {
		id, legs, stake := o.id, o.legsJSON(), o.countedStake(state)
		fx.write(func() error { return b.acc.EndBotOrder(id, state, reason, legs, stake, now.UnixMilli()) })
	}
	b.ledgerOnEndLocked(o, state, now.UnixMilli(), fx)
	b.histOnEndLocked(o, state, now.UnixMilli())
	if relay {
		b.relayLocked(fx, o, botEventMsg{Event: state, Reason: reason})
	}
	fx.notify(o.userID)
	log.Info().Int64("user", o.userID).Str("order_id", o.id).Str("state", state).Str("reason", reason).Msg("bot order ended")
	st := b.settingsLocked(o.userID)
	pausing := state == "outcome_unknown" && st.PauseOnUnknown && !st.Paused
	b.alertOrderEndLocked(o, state, reason, pausing, fx)
	if pausing {
		b.pauseLocked(o.userID, "Outcome unknown · order "+shortID(o.id), fx)
	}
	b.autoTrackLocked(o, state)
	b.autoOrderEndedLocked(o, state, reason, fx)
	b.cashoutCheckedLocked(o, state, now.UnixMilli(), fx)
}

// cashoutCheckedLocked marks a stuck order that ended in a confirmed cashout with its amount (cashoutSettled) checked:
// its ledger is settled at the end, so nothing is left to check on the bookmaker (as the standalone cashout,
// cashed_out_late). After the writes the agent is told ({"type":"routine"}: it clears the windows' needs-check flag)
// and the order's open attention alerts ("Stuck order") are resolved. b.mu must be held.
func (b *botHub) cashoutCheckedLocked(o *botOrder, state string, now int64, fx *effects) {
	if b.acc == nil || !o.cashoutSettled(state) || !checkableOf(state, o.dryRun, o.flow) {
		return
	}
	userID, codeID, id := o.userID, o.codeID, o.id
	fx.write(func() error {
		_, err := b.acc.MarkBotOrderChecked(userID, id, now)
		return err
	})
	fx.later = append(fx.later, func() {
		b.mu.Lock()
		b.sendRoutineLocked(userID, codeID)
		b.mu.Unlock()
		b.resolveOrderAlerts(userID, id)
	})
	log.Info().Int64("user", userID).Str("order_id", id).Msg("bot order: cashout confirmed, checked")
}

// pauseMsgOf is the {"type":"pause","id"} message (the id: botHub.pauseIDs).
func pauseMsgOf(id string) []byte {
	b, _ := json.Marshal(struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}{"pause", id})
	return b
}

// pauseIDLocked is userID's current pause id, made when there is none (a pause from before a gateway restart, or
// memPause). b.mu must be held.
func (b *botHub) pauseIDLocked(userID int64) string {
	id := b.pauseIDs[userID]
	if id == "" {
		id = newOrderID()
		b.pauseIDs[userID] = id
	}
	return id
}

// quietPause reports whether a pause with this reason is quiet towards the agents: a plan-end pause
// (planPauseReason) sends them no {"type":"pause"}, neither at the pause nor on a socket's first
// status, so what already runs at an agent (orders past the gateway, a standalone late cashout)
// finishes (owner 2026-12-18). Derived from the stored reason, so it survives a gateway restart.
func quietPause(reason string) bool { return reason == planPauseReason }

// pauseLocked pauses userID with reason: the setting is saved, every waiting order ends stopped ·
// "Paused", and each protocol-2 agent socket gets {"type":"pause"} (the agent stops the pairs that
// have not committed), except for a quiet pause (quietPause: no message, no pause id). New orders
// are refused while paused. Settings that could not be read are not overwritten: the pause is kept
// in memory (memPause) until they can. b.mu must be held.
func (b *botHub) pauseLocked(userID int64, reason string, fx *effects) {
	quiet := quietPause(reason)
	if quiet {
		delete(b.pauseIDs, userID) // no pause reached the agents: a later one is new to them
	} else {
		b.pauseIDs[userID] = newOrderID() // a new pause: a new id (its re-sends keep it)
	}
	if st, ok := b.settings[userID]; ok {
		st.Paused, st.PausedReason = true, reason
		b.saveSettingsLocked(userID, st, fx)
	} else {
		b.memPause[userID] = reason
		log.Warn().Int64("user", userID).Str("reason", reason).Msg("bots paused in memory only: settings unreadable")
	}
	for _, o := range b.ordersLocked(userID, orderWaiting) {
		b.endLocked(o, "stopped", "Paused", true, fx)
	}
	for codeID, p := range b.agents[userID] {
		if p.proto >= botProto && !quiet {
			sendPauseLocked(userID, codeID, p, b.pauseIDs[userID])
		}
	}
	fx.notify(userID)
	log.Warn().Int64("user", userID).Str("reason", reason).Bool("quiet", quiet).Msg("bots paused")
}

// sendPauseLocked sends {"type":"pause","id"} to the agent's socket; a socket that does not take it
// (send buffer full) is logged. An agent that misses it still gets it with its next socket's first
// protocol-2 status (setStatus), with the same id. b.mu must be held.
func sendPauseLocked(userID, codeID int64, p *botPresence, id string) {
	if !p.client.trySend(pauseMsgOf(id)) {
		log.Warn().Int64("user", userID).Int64("code", codeID).Msg("bot pause not sent: socket does not take it")
	}
}

// expireLocked ends waiting orders older than waitExpiry (stopped · "Expired · <wait reason>") and
// running orders without a final event by their deadline (outcome_unknown · "No result from the
// agent"). b.mu must be held.
func (b *botHub) expireLocked(fx *effects) {
	now := b.now()
	var due []*botOrder
	for _, o := range b.orders {
		if (o.state == orderWaiting && !now.Before(o.created.Add(waitExpiry))) || (o.state == orderRunning && !now.Before(o.deadline)) {
			due = append(due, o)
		}
	}
	slices.SortFunc(due, func(x, y *botOrder) int { return x.created.Compare(y.created) })
	for _, o := range due {
		if o.state == orderWaiting {
			b.endLocked(o, "stopped", "Expired · "+o.reason, true, fx)
		} else {
			b.endLocked(o, "outcome_unknown", "No result from the agent", true, fx)
		}
	}
}

// tick expires orders and retries every user's waiting orders (the scheduler's 1 s beat).
func (b *botHub) tick() {
	b.checkAgentsAfterStart()
	b.verboseTick()    // the verbose auto summaries due (bot_verbose.go)
	defer b.autoKick() // the picker's pass over every arb (min age, limits that only need time)
	b.mu.Lock()
	fx := &effects{}
	b.expireLocked(fx)
	b.expirePromptsLocked(fx)
	b.fireAlertsLocked(fx)
	var users []int64
	for _, o := range b.orders {
		if o.state == orderWaiting && !slices.Contains(users, o.userID) {
			users = append(users, o.userID)
		}
	}
	slices.Sort(users)
	for _, id := range users {
		b.dispatchLocked(id, fx)
	}
	b.release(fx)
}

// refreshIdleLocked keeps the agent's idle-since times: a window idle and unreserved in its last
// status keeps its time (or gets now), any other window loses it. b.mu must be held.
func (b *botHub) refreshIdleLocked(userID, codeID int64, p *botPresence) {
	reserved := b.reservedLocked(userID)[codeID]
	now := b.now()
	keep := map[string]bool{}
	for _, w := range p.windows {
		if w.State == "idle" && reserved[w.ID] == "" {
			keep[w.ID] = true
			if _, ok := p.idleSince[w.ID]; !ok {
				p.idleSince[w.ID] = now
			}
		}
	}
	for id := range p.idleSince {
		if !keep[id] {
			delete(p.idleSince, id)
		}
	}
}

func (b *botHub) handleOrder(w http.ResponseWriter, r *http.Request) {
	var in botOrderIn
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil || !validOrder(in) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_order")
		return
	}
	userID := principalOf(r).UserID
	res, err := b.submit(userID, in)
	switch {
	case err == nil:
		log.Info().Int64("user", userID).Str("order_id", res.OrderID).Str("arb_key", in.ArbKey).Str("state", res.State).Msg("bot order taken")
		accounts.WriteJSON(w, http.StatusAccepted, res)
	case errors.Is(err, errBotsPaused), errors.Is(err, errOrderExists), errors.Is(err, errLimitLeg), errors.Is(err, errLimitOrder),
		errors.Is(err, errLimitDay), errors.Is(err, errBotOffline), errors.Is(err, errBookNotReady):
		accounts.WriteError(w, http.StatusConflict, err.Error())
	default:
		log.Error().Err(err).Msg("bot order failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
	}
}

// botEvents lists the events an agent may post; true = final (the order is over).
var botEvents = map[string]bool{
	"accepted":        false,
	"leg_ready":       false,
	"leg_step":        false,
	"flow":            false,
	"placed":          true,
	"stopped":         true,
	"outcome_unknown": true,
	"cashed_out":      true,
}

var errUnknownOrder = errors.New("unknown_order")

// botEventIn is the POST /api/me/bot/events body. flow: event flow only; legs: read on final events.
type botEventIn struct {
	OrderID   string          `json:"order_id"`
	Event     string          `json:"event"`
	Bookmaker string          `json:"bookmaker"`
	Reason    string          `json:"reason"`
	Step      string          `json:"step"`
	Flow      json.RawMessage `json:"flow"`
	Legs      []finalLeg      `json:"legs"`
	WindowID  string          `json:"window_id"` // proxy_safety_close only
}

// finalLeg is one leg as a final event reports it: what was really staked.
type finalLeg struct {
	Bookmaker string  `json:"bookmaker"`
	Stake     float64 `json:"stake"`
	Odds      float64 `json:"odds"` // 0 = not known (the ordered odds stay)
	Placed    bool    `json:"placed"`
	// TicketID is the leg's ticket number (protocol 8); kept only when ticketIDOf accepts it.
	TicketID string `json:"ticket_id"`
	// Place is how its live Place press was answered (roadmap 1b, optional); kept only when placeObsOfRaw accepts it. Raw,
	// so a malformed place is dropped alone and never makes the final event (and its legs) a bad_event.
	Place json.RawMessage `json:"place"`
	// Cashout is the confirmed cashout amount of a placed leg on a cashed_out final event (optional); kept only when
	// cashoutOf accepts it.
	Cashout *float64 `json:"cashout"`
}

// maxTicketID is the longest ticket id kept (characters).
const maxTicketID = 64

// ticketIDOf is a ticket id as an agent sent it when it may be kept: 1–64 characters, no control character; else "".
func ticketIDOf(s string) string {
	if s == "" || runeLen(s) > maxTicketID || strings.ContainsFunc(s, unicode.IsControl) || !utf8.ValidString(s) {
		return ""
	}
	return s
}

// maxFlow is the largest flow object (compact JSON) an agent may post.
const maxFlow = 1 << 10

// flowIDPattern is a rule or playbook id in a flow.
var flowIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,40}$`)

// compactFlow checks a flow object and returns it compact: a JSON object of at most 1 KiB with a
// rule and a playbook id ([A-Za-z0-9-]{1,40}), a whole phase 0–99 and stuck null (or absent) or an
// object. Other keys are kept unchecked. "": not a valid flow.
func compactFlow(raw json.RawMessage) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil || buf.Len() > maxFlow || !bytes.HasPrefix(buf.Bytes(), []byte("{")) {
		return ""
	}
	var f struct {
		Rule     string          `json:"rule"`
		Playbook string          `json:"playbook"`
		Phase    *int            `json:"phase"`
		Stuck    json.RawMessage `json:"stuck"`
	}
	if json.Unmarshal(buf.Bytes(), &f) != nil || !flowIDPattern.MatchString(f.Rule) || !flowIDPattern.MatchString(f.Playbook) ||
		f.Phase == nil || *f.Phase < 0 || *f.Phase > 99 || !(len(f.Stuck) == 0 || string(f.Stuck) == "null" || f.Stuck[0] == '{') {
		return ""
	}
	return buf.String()
}

// validFinalLegs checks a final event's legs: at most 2, at different non-empty bookmakers (at most
// 40 characters), stake 0–maxKc, odds ≥ 0.
func validFinalLegs(legs []finalLeg) bool {
	if len(legs) > 2 || (len(legs) == 2 && legs[0].Bookmaker == legs[1].Bookmaker) {
		return false
	}
	for _, l := range legs {
		if l.Bookmaker == "" || runeLen(l.Bookmaker) > 40 || !(l.Stake >= 0) || l.Stake > maxKc || !(l.Odds >= 0) {
			return false
		}
	}
	return true
}

// cashoutOf is a final leg's cashout amount when it may be kept: on a cashed_out event, a placed leg, a finite amount
// from 0 to the leg's win (stake · odds, the sites round: payoutSlack). nil otherwise.
func cashoutOf(event string, fl finalLeg, stake, odds float64) *float64 {
	if event != "cashed_out" || !fl.Placed || fl.Cashout == nil {
		return nil
	}
	v := *fl.Cashout
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxKc || v > stake*odds+payoutSlack {
		return nil
	}
	return roundPtr(v, 2)
}

// applyFinalLegs records what the agent really staked on o's legs (final event `event`): stake, odds (0 keeps the
// ordered odds), placed, and a cashed_out event's confirmed cashout amount (cashoutOf). A reported bookmaker that is not
// one of o's legs is ignored; a leg not reported keeps its ordered stake and placed nil. countedStake then reads them.
func (o *botOrder) applyFinalLegs(event string, legs []finalLeg) {
	for _, fl := range legs {
		for i := range o.legs {
			l := &o.legs[i]
			if l.Bookmaker != fl.Bookmaker {
				continue
			}
			placed := fl.Placed
			l.Stake, l.Placed = fl.Stake, &placed
			if id := ticketIDOf(fl.TicketID); id != "" {
				l.TicketID = id
			}
			if p := placeObsOfRaw(fl.Place); p != nil {
				l.Place = p
			}
			if fl.Odds > 0 {
				l.Odds = fl.Odds
			}
			l.Cashout = cashoutOf(event, fl, l.Stake, l.Odds)
		}
	}
}

// countedStake is what o counts once it ends in state (bot_orders.stake: the day limit and the
// history). Live: each leg's ordered stake, replaced by the stake a final event reported for it
// (applyFinalLegs), a reported leg not placed counting 0 except on outcome_unknown; outcome_unknown
// never counts less than the ordered total; stopped counts only the legs reported placed (normally
// none). A dry run (nothing is ever placed) counts every leg's stake as it stands.
func (o *botOrder) countedStake(state string) int64 {
	var total float64
	for _, l := range o.legs {
		switch {
		case o.dryRun:
			total += l.Stake
		case l.Placed == nil: // not reported
			if state != "stopped" {
				total += l.Stake
			}
		case *l.Placed || state == "outcome_unknown":
			total += l.Stake
		}
	}
	counted := int64(math.Round(total))
	if !o.dryRun && state == "outcome_unknown" && counted < o.stake {
		counted = o.stake
	}
	return counted
}

// stepReleased is the leg_step step of the leg a single-leg pair never plays (rule 5).
const stepReleased = "released"

// releaseLegLocked gives back the window of o's leg i (leg_step "released"): it is no longer
// reserved (idle since now if the agent's last status shows it idle), the leg is placed:false (row
// too) and the app is told ({"type":"bot"}). The caller retries the waiting orders. b.mu must be held.
func (b *botHub) releaseLegLocked(o *botOrder, i int, fx *effects) {
	l := &o.legs[i]
	placed := false
	l.Released, l.Placed = true, &placed
	if p := b.presenceLocked(o.userID, o.codeID); p != nil {
		now := b.now()
		p.reservedAt = now
		if p.windowState(l.WindowID) == "idle" {
			p.idleSince[l.WindowID] = now
		}
	}
	if b.acc != nil {
		id, legs := o.id, o.legsJSON()
		fx.write(func() error { return b.acc.SetBotOrderLegs(id, legs) })
	}
	fx.notify(o.userID)
	log.Info().Int64("user", o.userID).Str("order_id", o.id).Str("bookmaker", l.Bookmaker).Str("window", l.WindowID).Msg("bot order leg released")
}

// event relays one order event, posted by codeID's agent, to the user's non-bot /ws sockets.
// leg_step records the leg's step and its time; the step "released" also gives back that leg's
// window (releaseLegLocked, once) and retries the waiting orders; a "released" step for an unknown
// order or a bookmaker that is not one of its legs is ignored (nil, nothing relayed). flow keeps the order's last flow (memory and row)
// and relays it. A final event records the legs it reports (applyFinalLegs), ends the order (row,
// reservation) and retries the waiting orders. errUnknownOrder: the order is unknown, ended,
// waiting, another user's, or was sent to another agent. flow must be compactFlow's result.
func (b *botHub) event(userID, codeID int64, in botEventIn, flow string) error {
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	b.expireLocked(fx)
	o := b.orders[in.OrderID]
	released := in.Event == "leg_step" && in.Step == stepReleased
	if o == nil || o.userID != userID || o.state != orderRunning || o.codeID != codeID {
		b.release(fx)
		if released {
			return nil
		}
		return errUnknownOrder
	}
	if released && !slices.ContainsFunc(o.legs, func(l storedLeg) bool { return l.Bookmaker == in.Bookmaker }) {
		b.release(fx)
		return nil
	}
	ev := botEventMsg{Event: in.Event, Bookmaker: in.Bookmaker, Reason: in.Reason, Step: in.Step}
	freed := false
	switch in.Event {
	case "leg_step":
		for i := range o.legs {
			if o.legs[i].Bookmaker == in.Bookmaker {
				o.legs[i].Step, o.legs[i].StepAt = in.Step, b.now().UnixMilli()
				if released && !o.legs[i].Released {
					b.releaseLegLocked(o, i, fx)
					freed = true
				}
			}
		}
	case "accepted":
		o.accepted = true
		b.autoTrackLocked(o, o.state)
	case "flow":
		o.flow, ev.Flow = flow, json.RawMessage(flow)
		stuck := flowIsStuck(flow)
		if !o.dryRun && !o.stuckAlerted && stuck {
			o.stuckAlerted = true
			b.alertStuckLocked(o, fx)
		}
		if stuck && !o.stuckSeen {
			o.stuckSeen = true
			b.autoTrackLocked(o, o.state)
			b.autoStuckLocked(o, fx)
		}
		if d := b.now().Add(orderMemory); d.After(o.deadline) {
			o.deadline = d // the agent still works on it (a stuck mode may last minutes)
		}
		if b.acc != nil {
			id := o.id
			fx.write(func() error { return b.acc.SetBotOrderFlow(id, flow) })
		}
	}
	b.relayLocked(fx, o, ev)
	if freed {
		b.dispatchLocked(userID, fx)
	}
	if botEvents[in.Event] {
		o.applyFinalLegs(in.Event, in.Legs)
		b.endLocked(o, in.Event, in.Reason, false, fx)
		b.dispatchLocked(userID, fx)
	}
	b.release(fx)
	return nil
}

func (b *botHub) handleEvent(w http.ResponseWriter, r *http.Request) {
	var in botEventIn
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
		return
	}
	if in.Event == eventConfirmedLate {
		b.handleConfirmedLate(w, r, in)
		return
	}
	if in.Event == eventNotPlacedLate || in.Event == eventCashedOutLate || in.Event == eventCashoutOpen || in.Event == eventCashoutUnknown {
		b.handleLateProofEvent(w, r, in)
		return
	}
	if in.Event == eventProxySafetyClose {
		b.handleProxySafetyClose(w, r, in)
		return
	}
	flow := ""
	if in.Event == "flow" {
		flow = compactFlow(in.Flow)
	}
	if _, ok := botEvents[in.Event]; !ok || runeLen(in.Step) > 40 || (in.Event == "leg_step" && (in.Step == "" || in.Bookmaker == "")) ||
		(in.Event == "flow" && flow == "") || !validFinalLegs(in.Legs) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
		return
	}
	p := principalOf(r)
	switch err := b.event(p.UserID, p.CodeID, in, flow); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errUnknownOrder):
		accounts.WriteError(w, http.StatusNotFound, "unknown_order")
	default:
		log.Error().Err(err).Msg("bot event failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
	}
}

// recoverOrders ends the orders a previous gateway process left open (it lost them from memory):
// waiting → stopped, running → outcome_unknown, both "Gateway restarted"; a user with pauseOnUnknown
// on is paused for an outcome_unknown one. Call once at start, before serving.
func (b *botHub) recoverOrders() {
	if b.acc == nil {
		return
	}
	closed, err := b.acc.CloseOpenBotOrders("Gateway restarted", b.now().UnixMilli())
	if err != nil {
		log.Error().Err(err).Msg("bot orders recovery failed")
		return
	}
	for _, o := range closed {
		log.Warn().Int64("user", o.UserID).Str("order_id", o.ID).Str("state", o.State).Msg("bot order ended: gateway restarted")
		if o.State != "outcome_unknown" {
			continue
		}
		b.loadSettings(o.UserID)
		b.mu.Lock()
		fx := &effects{}
		st := b.settingsLocked(o.UserID)
		pausing := st.PauseOnUnknown && !st.Paused
		b.alertRecoveredLocked(o, pausing, fx)
		if pausing {
			b.pauseLocked(o.UserID, "Outcome unknown · order "+shortID(o.ID), fx)
		}
		b.autoPauseLocked(o.UserID, "Outcome unknown · order "+shortID(o.ID), o.ID, o.CodeID, o.DryRun, fx)
		b.release(fx)
	}
}

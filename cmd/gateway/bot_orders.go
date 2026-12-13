package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// orderLegView is one leg in the Orders screen.
type orderLegView struct {
	Bookmaker string   `json:"bookmaker"`
	WindowID  string   `json:"windowId"`
	Label     string   `json:"label"`
	Odds      float64  `json:"odds"`
	Stake     float64  `json:"stake"`
	Step      string   `json:"step"`
	StepAt    int64    `json:"stepAt"`
	OutcomeID string   `json:"outcomeId"`
	Placed    *bool    `json:"placed"`   // null until a final event reports the legs
	FairOdds  *float64 `json:"fairOdds"` // consensus fair odds the app sent; null = unknown
	// LimitLevel is the leg's level in the agent's limit index when the order was sent (0–2); null =
	// not sent yet (waiting) or an order older than Phase 3b.
	LimitLevel *int `json:"limitLevel"`
	// MatchState, MatchStateText, MatchStateSince: the match's state at the leg's bookmaker as the order was posted
	// with it (omitted when not sent = unknown).
	MatchState      string `json:"matchState,omitempty"`
	MatchStateText  string `json:"matchStateText,omitempty"`
	MatchStateSince int64  `json:"matchStateSince,omitempty"`
}

// orderView is one order in GET /api/me/bot/orders.
type orderView struct {
	ID         string         `json:"id"`
	ArbKey     string         `json:"arbKey"`
	State      string         `json:"state"`
	Reason     string         `json:"reason"`
	DryRun     bool           `json:"dryRun"`
	AgentID    int64          `json:"agentId"`
	Agent      string         `json:"agent"`
	Match      string         `json:"match"`
	Market     string         `json:"market"`
	Live       bool           `json:"live"`
	ProfitPct  float64        `json:"profitPct"`
	Stake      int64          `json:"stake"`
	CreatedAt  int64          `json:"createdAt"`
	SentAt     int64          `json:"sentAt"`
	EndedAt    int64          `json:"endedAt"`
	Legs       []orderLegView `json:"legs"`
	MarketType string         `json:"marketType"`
	Line       *float64       `json:"line"`
	IsLive     bool           `json:"isLive"`
	Sport      string         `json:"sport"`
	Rounding   int            `json:"rounding"`
	// OddsDrop is the odds-drop mode it went with ("strict" or "rearb"; while waiting, the one it
	// would have had when posted); MinProfitPct its minimum profit % (0 = none).
	OddsDrop     string          `json:"oddsDrop"`
	MinProfitPct float64         `json:"minProfitPct"`
	Rule         string          `json:"rule"`     // from the last flow; "" = none
	Playbook     string          `json:"playbook"` // from the last flow; "" = none
	Flow         json.RawMessage `json:"flow"`     // the agent's last flow object; null = none
	// Checkable: ended, real (not a dry run) and outcome_unknown or with a stuck flow: the user can
	// mark it checked (human mode). CheckedAt: when they did (Unix ms); 0 = not checked.
	Checkable bool  `json:"checkable"`
	CheckedAt int64 `json:"checkedAt"`
	// Source: "app" or "auto" (the automatic mode); EventID: the order's match ("" for orders older than migration 13).
	Source  string `json:"source"`
	EventID string `json:"eventId"`
	// MatchState: the arb's match state the order was posted with (omitted when not sent = unknown).
	MatchState string `json:"matchState,omitempty"`
	// ClockZone: sent by hand inside a no-bet zone or with its clock unknown, the zone text (omitted otherwise).
	ClockZone string `json:"clockZone,omitempty"`
}

// checkableOf: an ended (final state), real order that ended outcome_unknown or whose last flow has
// a non-null stuck.
func checkableOf(state string, dryRun bool, flow string) bool {
	if dryRun || !botEvents[state] {
		return false
	}
	if state == "outcome_unknown" {
		return true
	}
	var f struct {
		Stuck json.RawMessage `json:"stuck"`
	}
	return flow != "" && json.Unmarshal([]byte(flow), &f) == nil && len(f.Stuck) > 0 && string(f.Stuck) != "null"
}

func legViews(legs []storedLeg) []orderLegView {
	out := make([]orderLegView, 0, len(legs))
	for _, l := range legs {
		out = append(out, orderLegView{Bookmaker: l.Bookmaker, WindowID: l.WindowID, Label: l.Label, Odds: l.Odds, Stake: l.Stake,
			Step: l.Step, StepAt: l.StepAt, OutcomeID: l.OutcomeID, Placed: l.Placed, FairOdds: l.FairOdds,
			LimitLevel: l.LimitLevel, MatchState: l.MatchState, MatchStateText: l.MatchStateText, MatchStateSince: l.MatchStateSince})
	}
	return out
}

// withDetails fills v's arb fields from info (rounding 1 for orders stored before Phase 3) and its
// flow, rule and playbook from the stored flow ("" = none).
func (v orderView) withDetails(info orderInfo, flow string) orderView {
	v.MarketType, v.Line, v.IsLive, v.Sport, v.Rounding = info.MarketType, info.Line, info.IsLive, info.Sport, info.Rounding
	v.MatchState, v.ClockZone = info.MatchState, info.ClockZone
	if v.Rounding == 0 {
		v.Rounding = 1
	}
	if flow != "" {
		var f struct {
			Rule     string `json:"rule"`
			Playbook string `json:"playbook"`
		}
		json.Unmarshal([]byte(flow), &f) // checked by compactFlow when it was posted
		v.Flow, v.Rule, v.Playbook = json.RawMessage(flow), f.Rule, f.Playbook
	}
	return v
}

// viewOf is a waiting or running order as the Orders screen shows it; names maps code ids to agent names.
func (o *botOrder) viewOf(names map[int64]string) orderView {
	v := orderView{ID: o.id, ArbKey: o.arbKey, State: o.state, Reason: o.reason, DryRun: o.dryRun, AgentID: o.codeID, Agent: names[o.codeID],
		Match: o.info.Match, Market: o.info.Market, Live: o.info.Live, ProfitPct: o.info.ProfitPct, Stake: o.stake,
		CreatedAt: o.created.UnixMilli(), Legs: legViews(o.legs), OddsDrop: oddsDropMode(o.oddsDrop), MinProfitPct: o.info.MinProfitPct,
		Source: o.sourceOrApp(), EventID: o.eventID}
	if o.state == orderRunning {
		v.SentAt = o.sent.UnixMilli()
	}
	return v.withDetails(o.info, o.flow)
}

// rowView is a stored order as the Orders screen shows it.
func rowView(r accounts.BotOrderRow) orderView {
	var info orderInfo
	var legs []storedLeg
	json.Unmarshal([]byte(r.InfoJSON), &info) // written by the hub; unreadable → empty
	json.Unmarshal([]byte(r.LegsJSON), &legs)
	return orderView{ID: r.ID, ArbKey: r.ArbKey, State: r.State, Reason: r.Reason, DryRun: r.DryRun, AgentID: r.CodeID, Agent: r.Agent,
		Match: info.Match, Market: info.Market, Live: info.Live, ProfitPct: info.ProfitPct, Stake: r.Stake, CreatedAt: r.CreatedAt,
		SentAt: r.SentAt, EndedAt: r.EndedAt, Legs: legViews(legs), Checkable: checkableOf(r.State, r.DryRun, r.FlowJSON),
		CheckedAt: r.CheckedAt, OddsDrop: oddsDropMode(r.OddsDrop), MinProfitPct: r.MinProfitPct, Source: rowSource(r.Source),
		EventID: r.EventID}.withDetails(info, r.FlowJSON)
}

// rowSource is a stored source as the API shows it: "auto", anything else "app".
func rowSource(s string) string {
	if s == sourceAuto {
		return sourceAuto
	}
	return sourceApp
}

// ordersView is the GET /api/me/bot/orders body.
type ordersView struct {
	Running []orderView `json:"running"`
	Waiting []orderView `json:"waiting"`
	History []orderView `json:"history"`
	// NextBefore is the cursor of the history's next page (?before=); null: this page is the last.
	NextBefore *string  `json:"nextBefore"`
	Range      botRange `json:"range"`
	Today      botToday `json:"today"`
	// Target is the order ?order= names (the user's own, any state, any day, whatever the filters); null when not
	// asked, unknown, another user's, or a start that several ids share.
	Target *orderView `json:"target"`
}

// orderParam is ?order=: 8–32 lower-case hex (an order id or its start, as the app's alert links carry it).
var orderParam = regexp.MustCompile(`^[0-9a-f]{8,32}$`)

// botRange counts the ended orders of the history's range, mode and source (whatever the result filter and the page).
type botRange struct {
	Orders  int `json:"orders"`
	Placed  int `json:"placed"`
	Problem int `json:"problem"`
}

// historyPage is the most ended orders GET /api/me/bot/orders lists at once (a var so a test can shorten it).
var historyPage = 200

// historyQuery reads GET /api/me/bot/orders' history parameters (see handleGetOrders); false: a bad query.
func historyQuery(v url.Values, now time.Time) (accounts.BotOrderQuery, bool) {
	q := accounts.BotOrderQuery{From: math.MinInt64, To: math.MaxInt64}
	day, from, to, rng := v.Get("day"), v.Get("from"), v.Get("to"), v.Get("range")
	switch {
	case rng != "":
		if rng != "all" || day != "" || from != "" || to != "" {
			return q, false
		}
	case day != "":
		if from != "" || to != "" {
			return q, false
		}
		f, t, ok := parsePragueDay(day)
		if !ok {
			return q, false
		}
		q.From, q.To = f.UnixMilli(), t.UnixMilli()
	case from == "" && to == "":
		f, t := pragueDayOf(now)
		q.From, q.To = f.UnixMilli(), t.UnixMilli()
	default:
		if from != "" {
			f, _, ok := parsePragueDay(from)
			if !ok {
				return q, false
			}
			q.From = f.UnixMilli()
		}
		if to != "" {
			_, t, ok := parsePragueDay(to)
			if !ok {
				return q, false
			}
			q.To = t.UnixMilli()
		}
		if q.From >= q.To {
			return q, false
		}
	}
	switch q.Mode = v.Get("mode"); q.Mode {
	case "", "all":
		q.Mode = ""
	case "live", "dry":
	default:
		return q, false
	}
	switch q.Result = v.Get("result"); q.Result {
	case "", "all":
		q.Result = ""
	case "placed", "problem":
	default:
		return q, false
	}
	switch q.Source = v.Get("source"); q.Source {
	case "", "all":
		q.Source = ""
	case sourceApp, sourceAuto:
	default:
		return q, false
	}
	if b := v.Get("before"); b != "" {
		var ok bool
		if q.BeforeEnded, q.BeforeID, ok = parseCursor(b); !ok {
			return q, false
		}
	}
	return q, true
}

// cursorOf is the history cursor after row: "<ended_at>.<id>" (opaque to the app).
func cursorOf(r accounts.BotOrderRow) string {
	return strconv.FormatInt(r.EndedAt, 10) + "." + r.ID
}

// parseCursor reads cursorOf's form: a whole ended_at ≥ 0 and an id of 1–64 characters.
func parseCursor(s string) (int64, string, bool) {
	at, id, ok := strings.Cut(s, ".")
	n, err := strconv.ParseInt(at, 10, 64)
	if !ok || err != nil || n < 0 || id == "" || len(id) > 64 {
		return 0, "", false
	}
	return n, id, true
}

// handleGetOrders lists the running and waiting orders (now, oldest first, never filtered), a page of the history (the
// ended orders the query selects, newest end first: historyPage at most, nextBefore the next page's cursor), the
// history's range counts and today's counts. The history's range is by end time, Prague calendar days, inclusive:
// ?from=&to= (YYYY-MM-DD; one left out = no bound on that side), ?day= (from = to = day), ?range=all (no bound), none
// of these = today. ?mode=live|dry|all, ?result=placed|problem|all (accounts.BotOrderHistory's classes),
// ?source=app|auto|all, ?before= a nextBefore, ?order= an order id or its start (target: that order, for the app to
// open its day). 400 bad_query: a date that is not one, from after to, day or range=all with from/to, another mode,
// result, source or range, a malformed cursor, an order that is not 8–32 lower-case hex. Orders are never deleted (see prune), so the history goes back to the first.
func (b *botHub) handleGetOrders(w http.ResponseWriter, r *http.Request) {
	userID := principalOf(r).UserID
	now := b.now()
	todayFrom, todayTo := pragueDayOf(now)
	hq, ok := historyQuery(r.URL.Query(), now)
	target := r.URL.Query().Get("order")
	if !ok || (target != "" && !orderParam.MatchString(target)) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_query")
		return
	}
	codes, err := b.acc.ListExtensionCodes(userID)
	if err != nil {
		log.Error().Err(err).Msg("bot code names failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	names := map[int64]string{}
	for _, c := range codes {
		names[c.ID] = c.Name
	}
	out := ordersView{Running: []orderView{}, Waiting: []orderView{}, History: []orderView{}}
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	b.expireLocked(fx)
	for _, o := range b.ordersLocked(userID, orderRunning) {
		out.Running = append(out.Running, o.viewOf(names))
	}
	for _, o := range b.ordersLocked(userID, orderWaiting) {
		out.Waiting = append(out.Waiting, o.viewOf(names))
	}
	b.release(fx)
	rows, err := b.acc.BotOrderHistory(userID, hq, historyPage+1)
	if err == nil {
		var rg accounts.BotOrderRangeStats
		if rg, err = b.acc.BotOrderRange(userID, hq); err == nil {
			out.Range = botRange{Orders: rg.Orders, Placed: rg.Placed, Problem: rg.Problem}
		}
	}
	if err == nil && target != "" {
		var row accounts.BotOrderRow
		var found bool
		if row, found, err = b.acc.BotOrderByPrefix(userID, target); found {
			v := rowView(row)
			out.Target = &v
		}
	}
	if err == nil {
		var day accounts.BotOrderDayStats
		if day, err = b.acc.BotOrderDay(userID, todayFrom.UnixMilli(), todayTo.UnixMilli()); err == nil {
			out.Today = botToday{Orders: day.Orders, Placed: day.Placed}
		}
	}
	if err != nil {
		log.Error().Err(err).Msg("bot orders read failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	if len(rows) > historyPage {
		rows = rows[:historyPage]
		next := cursorOf(rows[historyPage-1])
		out.NextBefore = &next
	}
	for _, row := range rows {
		out.History = append(out.History, rowView(row))
	}
	accounts.WriteJSON(w, http.StatusOK, out)
}

// handleCancelOrder ends a waiting order stopped · "Cancelled". 409 order_running: it was sent;
// 404 unknown_order: ended, unknown or another user's.
func (b *botHub) handleCancelOrder(w http.ResponseWriter, r *http.Request) {
	userID := principalOf(r).UserID
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	b.expireLocked(fx)
	o := b.orders[r.PathValue("id")]
	code := ""
	switch {
	case o == nil || o.userID != userID:
		code = "unknown_order"
	case o.state == orderRunning:
		code = "order_running"
	default:
		b.endLocked(o, "stopped", "Cancelled", true, fx)
	}
	b.release(fx)
	switch code {
	case "unknown_order":
		accounts.WriteError(w, http.StatusNotFound, code)
	case "order_running":
		accounts.WriteError(w, http.StatusConflict, code)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleOrderChecked is POST /api/me/bot/orders/{id}/checked: the user checked an ended order that
// needed a check (checkableOf) on the bookmaker's site. It stores checked_at once (a second call
// keeps the first time) and answers {"checkedAt"}; the order's agent is told ({"type":"routine"},
// protocol 4: it re-reads its checked ids and clears the window's needs-check flag), then the app
// ({"type":"bot"}). 404 unknown_order: unknown or another user's; 409 not_checkable.
func (b *botHub) handleOrderChecked(w http.ResponseWriter, r *http.Request) {
	userID := principalOf(r).UserID
	row, found, err := b.acc.BotOrderByID(userID, r.PathValue("id"))
	if err == nil && found && checkableOf(row.State, row.DryRun, row.FlowJSON) {
		row.CheckedAt, err = b.acc.MarkBotOrderChecked(userID, row.ID, b.now().UnixMilli())
	}
	switch {
	case err != nil:
		log.Error().Err(err).Msg("bot order checked failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	case !found:
		accounts.WriteError(w, http.StatusNotFound, "unknown_order")
		return
	case row.CheckedAt == 0:
		accounts.WriteError(w, http.StatusConflict, "not_checkable")
		return
	}
	b.mu.Lock()
	b.sendRoutineLocked(userID, row.CodeID)
	b.mu.Unlock()
	b.changed(userID)
	b.resolveOrderAlerts(userID, row.ID)
	accounts.WriteJSON(w, http.StatusOK, map[string]int64{"checkedAt": row.CheckedAt})
}

package accounts

import (
	"database/sql"
	"errors"
)

// BotOrderRow is one bot order in the history (bot_orders). Times are Unix ms; Stake is whole Kč.
type BotOrderRow struct {
	ID        string
	UserID    int64
	ArbKey    string
	CodeID    int64  // the agent it was sent to; 0 = never sent
	Agent     string // the agent's (code's) name; filled by reads only
	State     string // waiting, running, placed, stopped, outcome_unknown or cashed_out
	Reason    string
	DryRun    bool
	Stake     int64  // the ordered stakes summed until it ends; then the counted stake (day limit, history)
	InfoJSON  string // match, market, live, profitPct and the order fields the agent gets (market type, line …)
	LegsJSON  string // legs with windowId, last step and, once ended, what was really staked
	FlowJSON  string // the agent's last flow object ("" = none)
	CreatedAt int64
	SentAt    int64
	EndedAt   int64
	CheckedAt int64 // when the user marked it checked (human mode); 0 = not checked
	// OddsDrop is the odds-drop mode it went with ("strict" or "rearb"; while waiting, the one it
	// would have had when posted); MinProfitPct its minimum profit % (0 = none).
	OddsDrop     string
	MinProfitPct float64
	// Source is who created it: "app" (POST /api/me/bot/orders) or "auto" (the automatic mode); EventID its match
	// (the arb's event_id; "" for orders older than migration 13).
	Source  string
	EventID string
	// ScoreJSON: the arb's snapshot with its scores when the order was created (live-match-stats design); "" = none. Write-only.
	ScoreJSON string
}

// BotOrderDayStats sums a user's orders created in one day: all orders, the placed ones, and the
// live stake (dry_run = 0, every state: a final order's stake is what it counts, e.g. a stopped
// order's placed legs, normally 0).
type BotOrderDayStats struct {
	Orders    int
	Placed    int
	LiveStake int64
}

// InsertBotOrder stores a new order (Agent is ignored).
func (s *Service) InsertBotOrder(r BotOrderRow) error {
	_, err := s.db.Exec(`INSERT INTO bot_orders (id, user_id, arb_key, code_id, state, reason, dry_run, stake, info_json, legs_json,
			flow_json, created_at, sent_at, ended_at, odds_drop, min_profit_pct, source, event_id, score_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.UserID, r.ArbKey, r.CodeID, r.State, r.Reason, r.DryRun, r.Stake, r.InfoJSON, r.LegsJSON, r.FlowJSON, r.CreatedAt, r.SentAt, r.EndedAt,
		r.OddsDrop, r.MinProfitPct, orderSource(r.Source), r.EventID, r.ScoreJSON)
	return err
}

// orderSource is the stored source: "auto", anything else "app".
func orderSource(s string) string {
	if s == "auto" {
		return "auto"
	}
	return "app"
}

// MarkBotOrderSent moves a waiting order to running: the agent, the mode (dry run) and odds-drop
// mode it was sent in, its legs (now with window ids) and the send time. Other states are left alone.
func (s *Service) MarkBotOrderSent(id string, codeID int64, dryRun bool, oddsDrop, legsJSON string, sentAt int64) error {
	_, err := s.db.Exec(`UPDATE bot_orders SET state = 'running', reason = '', code_id = ?, dry_run = ?, odds_drop = ?, legs_json = ?, sent_at = ?
		WHERE id = ? AND state = 'waiting'`, codeID, dryRun, oddsDrop, legsJSON, sentAt, id)
	return err
}

// SetBotOrderLegs replaces a running order's legs (a leg released by the agent); a waiting or ended
// order is left alone.
func (s *Service) SetBotOrderLegs(id, legsJSON string) error {
	_, err := s.db.Exec(`UPDATE bot_orders SET legs_json = ? WHERE id = ? AND state = 'running'`, legsJSON, id)
	return err
}

// EndBotOrder ends a waiting or running order with a final state (placed, stopped, outcome_unknown
// or cashed_out), its reason, its legs (with their last steps), its stake (the real total when the
// agent reported the legs) and the end time. An order that already ended is left alone.
func (s *Service) EndBotOrder(id, state, reason, legsJSON string, stake, endedAt int64) error {
	_, err := s.db.Exec(`UPDATE bot_orders SET state = ?, reason = ?, legs_json = ?, stake = ?, ended_at = ?
		WHERE id = ? AND state IN ('waiting', 'running')`, state, reason, legsJSON, stake, endedAt, id)
	return err
}

// SetBotOrderFlow stores a running order's last flow object. Other states are left alone.
func (s *Service) SetBotOrderFlow(id, flowJSON string) error {
	_, err := s.db.Exec(`UPDATE bot_orders SET flow_json = ? WHERE id = ? AND state = 'running'`, flowJSON, id)
	return err
}

const botOrderColumns = `o.id, o.user_id, o.arb_key, o.code_id, COALESCE(c.name, ''), o.state, o.reason, o.dry_run, o.stake,
	o.info_json, o.legs_json, o.flow_json, o.created_at, o.sent_at, o.ended_at, o.checked_at, o.odds_drop, o.min_profit_pct, o.source, o.event_id`

// scanBotOrder reads one row of botOrderColumns.
func scanBotOrder(row interface{ Scan(...any) error }) (BotOrderRow, error) {
	var r BotOrderRow
	err := row.Scan(&r.ID, &r.UserID, &r.ArbKey, &r.CodeID, &r.Agent, &r.State, &r.Reason, &r.DryRun, &r.Stake,
		&r.InfoJSON, &r.LegsJSON, &r.FlowJSON, &r.CreatedAt, &r.SentAt, &r.EndedAt, &r.CheckedAt, &r.OddsDrop, &r.MinProfitPct,
		&r.Source, &r.EventID)
	return r, err
}

// BotOrderByID returns userID's order id (any state); found false when it is unknown or another user's.
func (s *Service) BotOrderByID(userID int64, id string) (BotOrderRow, bool, error) {
	r, err := scanBotOrder(s.db.QueryRow(`SELECT `+botOrderColumns+` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.id = ? AND o.user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return BotOrderRow{}, false, nil
	}
	return r, err == nil, err
}

// BotOrderByPrefix returns userID's order whose id is q or, when no id is q, the one order whose id starts with q (q is
// lower-case hex: a range on the primary key); found false when none or several match, or q is another user's.
func (s *Service) BotOrderByPrefix(userID int64, q string) (BotOrderRow, bool, error) {
	if r, found, err := s.BotOrderByID(userID, q); found || err != nil {
		return r, found, err
	}
	if q == "" {
		return BotOrderRow{}, false, nil
	}
	// the ids starting with q: [q, q with its last byte one higher), on the primary key
	upper := q[:len(q)-1] + string(rune(q[len(q)-1]+1))
	rows, err := s.db.Query(`SELECT `+botOrderColumns+` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.id >= ? AND o.id < ? AND o.user_id = ? ORDER BY o.id LIMIT 2`, q, upper, userID)
	if err != nil {
		return BotOrderRow{}, false, err
	}
	defer rows.Close()
	var got []BotOrderRow
	for rows.Next() {
		r, err := scanBotOrder(rows)
		if err != nil {
			return BotOrderRow{}, false, err
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil || len(got) != 1 {
		return BotOrderRow{}, false, err
	}
	return got[0], true, nil
}

// MarkBotOrderChecked sets userID's order id checked at at, unless it already is, and returns its
// checked time (the first one; 0 when it is not userID's order).
func (s *Service) MarkBotOrderChecked(userID int64, id string, at int64) (int64, error) {
	if _, err := s.db.Exec(`UPDATE bot_orders SET checked_at = ? WHERE id = ? AND user_id = ? AND checked_at = 0`, at, id, userID); err != nil {
		return 0, err
	}
	var got int64
	err := s.db.QueryRow(`SELECT checked_at FROM bot_orders WHERE id = ? AND user_id = ?`, id, userID).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return got, err
}

// CheckedBotOrderIDs returns the ids of userID's orders sent to codeID that are checked and ended at
// or after since, by id (never nil).
func (s *Service) CheckedBotOrderIDs(userID, codeID, since int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM bot_orders WHERE user_id = ? AND code_id = ? AND checked_at > 0 AND ended_at >= ?
		ORDER BY id`, userID, codeID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// EndedBotOrders returns userID's orders created in [from, to) that ended (placed, stopped,
// outcome_unknown or cashed_out), newest first, at most limit.
func (s *Service) EndedBotOrders(userID, from, to int64, limit int) ([]BotOrderRow, error) {
	rows, err := s.db.Query(`SELECT `+botOrderColumns+` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.user_id = ? AND o.created_at >= ? AND o.created_at < ? AND o.state IN ('placed', 'stopped', 'outcome_unknown', 'cashed_out')
		ORDER BY o.created_at DESC, o.id DESC LIMIT ?`, userID, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotOrderRow{}
	for rows.Next() {
		r, err := scanBotOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// The history's result classes (GET /api/me/bot/orders ?result=), over an ended order's state, reason and legs:
//   - placed: state placed (also an order confirmed late: it is turned placed).
//   - problem: state outcome_unknown (every reason: the agent's, "No result from the agent", "agent restarted",
//     "Gateway restarted" for a running one); state stopped once sent (sent_at > 0: only the agent stops a sent order),
//     except a harmless stop (below); state cashed_out, except rule 5 (giant error: its last flow's rule "giant-error"
//     or playbook "singleLeg"), whose cash-out is its way out.
//   - neither: stopped never sent (the gateway's Expired, Cancelled, Paused, Over the leg / order / day limit, and
//     waiting orders closed as "Gateway restarted"); a harmless stop; rule 5 cashed out.
//
// A harmless stop (the owner's decision, 2026-12-04): a sent order the agent stopped with no leg placed, because the
// odds dropped or because the owner paused it; nothing went wrong and no money was at risk. By the agent's reasons
// (surebettor-bot): a pause is exactly "Paused" (Controller.pauseAll); an odds drop contains "odds dropped" (strict
// "Tipsport odds dropped 2.10 → 2.05", "Tipsport ready: odds dropped 2.07 → 1.90 while waiting", keep mode
// "odds dropped 2.10 → 2.02 · 3.9 % < 4 %", "Betano odds dropped 2.05 → 2.00 · …"). No leg placed: legs_json is
// readable and none of its legs says placed: true (a leg the agent never reported, null, counts as not placed). An
// agent error with nothing placed (any other reason) stays a problem: it errored out.
//
// The app's orderResult tones agree: problem = its danger (stopped) and warn (outcome unknown, cashed out) results,
// apart from a placed order with a loss (warn, but placed), rule 5 (ok when cashed out) and a harmless stop (danger).
const (
	botOrderEndedSQL    = `o.state IN ('placed', 'stopped', 'outcome_unknown', 'cashed_out')`
	botOrderPlacedSQL   = `o.state = 'placed'`
	botOrderHarmlessSQL = `((o.reason = 'Paused' OR instr(o.reason, 'odds dropped') > 0) AND
		CASE WHEN json_valid(o.legs_json) THEN NOT EXISTS (SELECT 1 FROM json_each(o.legs_json) l
			WHERE json_extract(l.value, '$.placed') = 1) ELSE 0 END)`
	botOrderProblemSQL = `(o.state = 'outcome_unknown' OR (o.state = 'stopped' AND o.sent_at > 0 AND NOT ` + botOrderHarmlessSQL + `)
		OR (o.state = 'cashed_out' AND NOT
		CASE WHEN json_valid(o.flow_json) THEN COALESCE(json_extract(o.flow_json, '$.rule') = 'giant-error'
			OR json_extract(o.flow_json, '$.playbook') = 'singleLeg', 0) ELSE 0 END))`
)

// BotOrderQuery selects ended orders for the history: ended in [From, To) (Unix ms; math.MinInt64 / math.MaxInt64 for
// no bound), Mode "live" (not a dry run), "dry" or "" (both), Result "placed", "problem" or "" (all; see the classes
// above), Source "app", "auto" or "" (both), and, for a next page, ended before the cursor (BeforeEnded, BeforeID) in (ended_at, id) order (BeforeID ""
// = the first page).
type BotOrderQuery struct {
	From, To    int64
	Mode        string
	Result      string
	Source      string
	BeforeEnded int64
	BeforeID    string
}

// BotOrderRangeStats counts the ended orders of a range (mode and source applied, result not): all, placed, problems.
type BotOrderRangeStats struct {
	Orders  int
	Placed  int
	Problem int
}

// where is q's condition on the user's ended orders, without the result and the cursor, and its arguments.
func (q BotOrderQuery) where(userID int64) (string, []any) {
	w := `o.user_id = ? AND ` + botOrderEndedSQL + ` AND o.ended_at >= ? AND o.ended_at < ?`
	args := []any{userID, q.From, q.To}
	switch q.Mode {
	case "live":
		w += ` AND o.dry_run = 0`
	case "dry":
		w += ` AND o.dry_run = 1`
	}
	if q.Source != "" {
		w += ` AND o.source = ?`
		args = append(args, q.Source)
	}
	return w, args
}

// BotOrderHistory returns userID's ended orders that q selects, newest end first (then the larger id), at most limit.
func (s *Service) BotOrderHistory(userID int64, q BotOrderQuery, limit int) ([]BotOrderRow, error) {
	w, args := q.where(userID)
	switch q.Result {
	case "placed":
		w += ` AND ` + botOrderPlacedSQL
	case "problem":
		w += ` AND ` + botOrderProblemSQL
	}
	if q.BeforeID != "" {
		w += ` AND (o.ended_at < ? OR (o.ended_at = ? AND o.id < ?))`
		args = append(args, q.BeforeEnded, q.BeforeEnded, q.BeforeID)
	}
	rows, err := s.db.Query(`SELECT `+botOrderColumns+` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE `+w+` ORDER BY o.ended_at DESC, o.id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotOrderRow{}
	for rows.Next() {
		r, err := scanBotOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// BotOrderRange counts userID's ended orders in q's range, mode and source (q's result and cursor are ignored).
func (s *Service) BotOrderRange(userID int64, q BotOrderQuery) (BotOrderRangeStats, error) {
	w, args := q.where(userID)
	var st BotOrderRangeStats
	err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(`+botOrderPlacedSQL+`), 0), COALESCE(SUM(`+botOrderProblemSQL+`), 0)
		FROM bot_orders o WHERE `+w, args...).Scan(&st.Orders, &st.Placed, &st.Problem)
	return st, err
}

// BotOrdersOfDay returns every order of userID created in [from, to) (any state), oldest first (auto mode rebuilds
// its day from them).
func (s *Service) BotOrdersOfDay(userID, from, to int64) ([]BotOrderRow, error) {
	rows, err := s.db.Query(`SELECT `+botOrderColumns+` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.user_id = ? AND o.created_at >= ? AND o.created_at < ? ORDER BY o.created_at, o.id`, userID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotOrderRow{}
	for rows.Next() {
		r, err := scanBotOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// BotOrderDay counts userID's orders created in [from, to) and sums their live stake.
func (s *Service) BotOrderDay(userID, from, to int64) (BotOrderDayStats, error) {
	var st BotOrderDayStats
	err := s.db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(state = 'placed'), 0),
			COALESCE(SUM(CASE WHEN dry_run = 0 THEN stake ELSE 0 END), 0)
		FROM bot_orders WHERE user_id = ? AND created_at >= ? AND created_at < ?`, userID, from, to).
		Scan(&st.Orders, &st.Placed, &st.LiveStake)
	return st, err
}

// CloseOpenBotOrders ends every order the last gateway process left open: waiting → stopped
// (a live one placed nothing: its stake becomes 0), running → outcome_unknown (its ordered stake
// stays), both with reason and ended_at. It returns the closed orders (with
// their new state), running ones first, each group by id. Each also carries DryRun, CodeID and
// Agent (the code's name, "" without one): the gateway's alerts read them.
func (s *Service) CloseOpenBotOrders(reason string, endedAt int64) ([]BotOrderRow, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT o.id, o.user_id, o.arb_key, o.state, o.dry_run, o.code_id, COALESCE(c.name, ''), o.source, o.event_id
		FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.state IN ('waiting', 'running') ORDER BY o.state = 'waiting', o.id`)
	if err != nil {
		return nil, err
	}
	var closed []BotOrderRow
	for rows.Next() {
		var r BotOrderRow
		if err := rows.Scan(&r.ID, &r.UserID, &r.ArbKey, &r.State, &r.DryRun, &r.CodeID, &r.Agent, &r.Source, &r.EventID); err != nil {
			rows.Close()
			return nil, err
		}
		if r.State == "running" {
			r.State = "outcome_unknown"
		} else {
			r.State = "stopped"
		}
		r.Reason, r.EndedAt = reason, endedAt
		closed = append(closed, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range closed {
		if _, err := tx.Exec(`UPDATE bot_orders SET state = ?, reason = ?, ended_at = ?,
				stake = CASE WHEN ? = 'stopped' AND dry_run = 0 THEN 0 ELSE stake END WHERE id = ?`, r.State, r.Reason, r.EndedAt, r.State, r.ID); err != nil {
			return nil, err
		}
	}
	return closed, tx.Commit()
}

// LiveBotOrdersEndedSince returns userID's live orders (dry_run = 0) that ended at or after since (Unix ms), oldest end
// first: the history the measured limits and the stake room read (roadmap 1b). Every final state.
func (s *Service) LiveBotOrdersEndedSince(userID, since int64) ([]BotOrderRow, error) {
	rows, err := s.db.Query(`SELECT `+botOrderColumns+` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.user_id = ? AND o.ended_at >= ? AND o.dry_run = 0 AND `+botOrderEndedSQL+`
		ORDER BY o.ended_at, o.id`, userID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotOrderRow{}
	for rows.Next() {
		r, err := scanBotOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

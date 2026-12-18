package accounts

import "database/sql"

// The bot bankroll's storage (migration 15): balance reads, each account's point 0 and the ledger of really placed
// legs. The money logic lives in the gateway (cmd/gateway/bot_bankroll.go); these are plain reads and writes.

// BotBalanceRow is one stored balance read of a window (an account = code id + window id). At is the read's time.
type BotBalanceRow struct {
	UserID    int64
	CodeID    int64
	WindowID  string
	Bookmaker string
	Amount    float64
	At        int64
}

// BotAccountRow is an account's point 0: its first stored balance read.
type BotAccountRow struct {
	UserID      int64
	CodeID      int64
	WindowID    string
	Bookmaker   string
	StartAmount float64
	StartAt     int64
}

// BotLedgerLeg is one really placed leg of a live order (bot_ledger_legs). Leg is its index in the order's legs_json.
// TicketID "" = none (NULL); Payout and SettledAt nil while open.
type BotLedgerLeg struct {
	OrderID      string
	Leg          int
	UserID       int64
	CodeID       int64
	WindowID     string
	Bookmaker    string
	Source       string // the order's: app or auto
	Match        string
	Market       string
	MarketType   string
	Line         *float64
	Label        string
	Odds         float64
	Stake        float64
	PlacedAt     int64
	Voidable     bool
	TicketID     string
	Result       string // open, won, lost, void, half_won, half_lost, cashed_out or not_placed (migration 16)
	Payout       *float64
	SettledAt    *int64
	ResultSource string // "", manual or bot
	UpdatedAt    int64
}

// InsertBotBalance stores one balance read and, in the same transaction, the account's point 0 when it has none yet.
func (s *Service) InsertBotBalance(r BotBalanceRow) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO bot_balances (user_id, code_id, window_id, bookmaker, amount, at) VALUES (?, ?, ?, ?, ?, ?)`,
		r.UserID, r.CodeID, r.WindowID, r.Bookmaker, r.Amount, r.At); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO bot_accounts (user_id, code_id, window_id, bookmaker, start_amount, start_at)
		VALUES (?, ?, ?, ?, ?, ?)`, r.UserID, r.CodeID, r.WindowID, r.Bookmaker, r.Amount, r.At); err != nil {
		return err
	}
	return tx.Commit()
}

func scanBalances(rows *sql.Rows, err error) ([]BotBalanceRow, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotBalanceRow{}
	for rows.Next() {
		var r BotBalanceRow
		if err := rows.Scan(&r.UserID, &r.CodeID, &r.WindowID, &r.Bookmaker, &r.Amount, &r.At); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestBotBalances returns the newest stored read of each of userID's accounts (of code codeID; 0 = every code), by
// code id and window id.
func (s *Service) LatestBotBalances(userID, codeID int64) ([]BotBalanceRow, error) {
	return scanBalances(s.db.Query(`SELECT b.user_id, b.code_id, b.window_id, b.bookmaker, b.amount, b.at FROM bot_balances b
		WHERE b.user_id = ? AND (? = 0 OR b.code_id = ?) AND b.rowid = (SELECT b2.rowid FROM bot_balances b2
			WHERE b2.code_id = b.code_id AND b2.window_id = b.window_id ORDER BY b2.at DESC, b2.rowid DESC LIMIT 1)
		ORDER BY b.code_id, b.window_id`, userID, codeID, codeID))
}

// BotBalances returns every stored read of userID, oldest first.
func (s *Service) BotBalances(userID int64) ([]BotBalanceRow, error) {
	return scanBalances(s.db.Query(`SELECT user_id, code_id, window_id, bookmaker, amount, at FROM bot_balances
		WHERE user_id = ? ORDER BY at, rowid`, userID))
}

// BotAccounts returns userID's accounts with their point 0, by code id and window id.
func (s *Service) BotAccounts(userID int64) ([]BotAccountRow, error) {
	rows, err := s.db.Query(`SELECT user_id, code_id, window_id, bookmaker, start_amount, start_at FROM bot_accounts
		WHERE user_id = ? ORDER BY code_id, window_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotAccountRow{}
	for rows.Next() {
		var r BotAccountRow
		if err := rows.Scan(&r.UserID, &r.CodeID, &r.WindowID, &r.Bookmaker, &r.StartAmount, &r.StartAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// InsertBotLedgerLegs stores legs in one transaction; a leg already stored (order id + leg) is left as it is.
func (s *Service) InsertBotLedgerLegs(legs []BotLedgerLeg) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertLedgerLegs(tx, legs); err != nil {
		return err
	}
	return tx.Commit()
}

// insertLedgerLegs inserts legs in tx; a leg already stored (order id + leg) is left as it is.
func insertLedgerLegs(tx *sql.Tx, legs []BotLedgerLeg) error {
	for _, l := range legs {
		var ticket any
		if l.TicketID != "" {
			ticket = l.TicketID
		}
		result := l.Result
		if result == "" {
			result = "open"
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO bot_ledger_legs (order_id, leg, user_id, code_id, window_id, bookmaker, source, match,
				market, market_type, line, label, odds, stake, placed_at, voidable, ticket_id, result, payout, settled_at, result_source, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			l.OrderID, l.Leg, l.UserID, l.CodeID, l.WindowID, l.Bookmaker, l.Source, l.Match, l.Market, l.MarketType, l.Line, l.Label,
			l.Odds, l.Stake, l.PlacedAt, l.Voidable, ticket, result, l.Payout, l.SettledAt, l.ResultSource, l.UpdatedAt); err != nil {
			return err
		}
	}
	return nil
}

const ledgerColumns = `order_id, leg, user_id, code_id, window_id, bookmaker, source, match, market, market_type, line, label,
	odds, stake, placed_at, voidable, COALESCE(ticket_id, ''), result, payout, settled_at, result_source, updated_at`

// BotLedgerLegs returns every ledger leg of userID, by order id and leg.
func (s *Service) BotLedgerLegs(userID int64) ([]BotLedgerLeg, error) {
	return scanLedger(s.db.Query(`SELECT `+ledgerColumns+` FROM bot_ledger_legs WHERE user_id = ? ORDER BY order_id, leg`, userID))
}

// BotLedgerResultsOfDay returns the ledger results of userID's orders created in [from, to): order id → leg → result
// (auto mode's day: a leg whose result is not_placed never reached the bookmaker).
func (s *Service) BotLedgerResultsOfDay(userID, from, to int64) (map[string]map[int]string, error) {
	rows, err := s.db.Query(`SELECT l.order_id, l.leg, l.result FROM bot_ledger_legs l JOIN bot_orders o ON o.id = l.order_id
		WHERE l.user_id = ? AND o.user_id = ? AND o.created_at >= ? AND o.created_at < ?`, userID, userID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[int]string{}
	for rows.Next() {
		var id, result string
		var leg int
		if err := rows.Scan(&id, &leg, &result); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[int]string{}
		}
		out[id][leg] = result
	}
	return out, rows.Err()
}

// BotLedgerLegOf returns userID's ledger leg (orderID, leg); found false when there is none.
func (s *Service) BotLedgerLegOf(userID int64, orderID string, leg int) (BotLedgerLeg, bool, error) {
	legs, err := scanLedger(s.db.Query(`SELECT `+ledgerColumns+` FROM bot_ledger_legs WHERE user_id = ? AND order_id = ? AND leg = ?`,
		userID, orderID, leg))
	if err != nil || len(legs) == 0 {
		return BotLedgerLeg{}, false, err
	}
	return legs[0], true, nil
}

func scanLedger(rows *sql.Rows, err error) ([]BotLedgerLeg, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotLedgerLeg{}
	for rows.Next() {
		var l BotLedgerLeg
		var line, payout sql.NullFloat64
		var settled sql.NullInt64
		if err := rows.Scan(&l.OrderID, &l.Leg, &l.UserID, &l.CodeID, &l.WindowID, &l.Bookmaker, &l.Source, &l.Match, &l.Market,
			&l.MarketType, &line, &l.Label, &l.Odds, &l.Stake, &l.PlacedAt, &l.Voidable, &l.TicketID, &l.Result, &payout, &settled,
			&l.ResultSource, &l.UpdatedAt); err != nil {
			return nil, err
		}
		if line.Valid {
			l.Line = &line.Float64
		}
		if payout.Valid {
			l.Payout = &payout.Float64
		}
		if settled.Valid {
			l.SettledAt = &settled.Int64
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SetBotLedgerResult sets userID's ledger leg (orderID, leg) to result with payout and settledAt (nil = NULL, for
// open), its result source and updated_at. false: no such leg of userID.
func (s *Service) SetBotLedgerResult(userID int64, orderID string, leg int, result string, payout *float64, settledAt *int64,
	source string, updatedAt int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE bot_ledger_legs SET result = ?, payout = ?, settled_at = ?, result_source = ?, updated_at = ?
		WHERE order_id = ? AND leg = ? AND user_id = ?`, result, payout, settledAt, source, updatedAt, orderID, leg, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// stuckFlow matches a stored (compact) flow whose stuck is an object.
const stuckFlow = `%"stuck":{%`

// BotLedgerOrders returns userID's non-dry orders the ledger reads: those with a ledger leg, and the ended ones that
// need a check (outcome_unknown, or a last flow with stuck set), by id.
func (s *Service) BotLedgerOrders(userID int64) ([]BotOrderRow, error) {
	rows, err := s.db.Query(`SELECT `+botOrderColumns+` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.user_id = ? AND o.dry_run = 0 AND (o.id IN (SELECT order_id FROM bot_ledger_legs WHERE user_id = ?)
			OR (o.state IN ('placed', 'stopped', 'outcome_unknown', 'cashed_out') AND (o.state = 'outcome_unknown' OR o.flow_json LIKE ?)))
		ORDER BY o.id`, userID, userID, stuckFlow)
	return scanOrderRows(rows, err)
}

// BotOrdersWithPlacedLegs returns every non-dry order whose legs report a placed leg (the ledger's backfill), by id.
func (s *Service) BotOrdersWithPlacedLegs() ([]BotOrderRow, error) {
	rows, err := s.db.Query(`SELECT ` + botOrderColumns + ` FROM bot_orders o LEFT JOIN extension_codes c ON c.id = o.code_id
		WHERE o.dry_run = 0 AND o.legs_json LIKE '%"placed":true%' ORDER BY o.id`)
	return scanOrderRows(rows, err)
}

func scanOrderRows(rows *sql.Rows, err error) ([]BotOrderRow, error) {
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

// SetBotLedgerResultByBot stores the agent's result on userID's ledger leg (orderID, leg): result, payout, settledAt,
// odds (the ticket's, when the site took other odds than the leg's; the caller checked them), result source bot,
// updated_at, and ticketID when the row has none ("" = leave it). A manual leg (result source manual, result not open)
// is left as it is. false: no row was changed.
func (s *Service) SetBotLedgerResultByBot(userID int64, orderID string, leg int, result string, payout, odds float64, settledAt int64,
	ticketID string, updatedAt int64) (bool, error) {
	var ticket any
	if ticketID != "" {
		ticket = ticketID
	}
	res, err := s.db.Exec(`UPDATE bot_ledger_legs SET result = ?, payout = ?, odds = ?, settled_at = ?, result_source = 'bot', updated_at = ?,
		ticket_id = COALESCE(ticket_id, ?)
		WHERE order_id = ? AND leg = ? AND user_id = ? AND NOT (result_source = 'manual' AND result <> 'open')`,
		result, payout, odds, settledAt, updatedAt, ticket, orderID, leg, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ConfirmBotOrderLate, in one transaction: userID's order id moves from outcome_unknown to placed (the agent found the
// unconfirmed leg's ticket in its bet history, protocol 9) with its reason, legs and counted stake, checked at `at`
// unless it already is (the history read was the check: the agent's needs-check windows clear; ended_at is kept); each
// of `ledger` is inserted (a stored leg kept) and a stored open leg that is not manual takes its stake and odds (the
// site may have taken higher odds) and its ticket id when it has none. false (nothing written): the order is not
// outcome_unknown (any more) or not userID's.
func (s *Service) ConfirmBotOrderLate(userID int64, id, reason, legsJSON string, stake, at int64, ledger []BotLedgerLeg) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE bot_orders SET state = 'placed', reason = ?, legs_json = ?, stake = ?,
			checked_at = CASE WHEN checked_at = 0 THEN ? ELSE checked_at END
		WHERE id = ? AND user_id = ? AND state = 'outcome_unknown'`, reason, legsJSON, stake, at, id, userID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := placedLateLegs(tx, userID, at, ledger); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// placedLateLegs inserts each of ledger (a stored leg kept), and a stored open leg that is not manual takes its stake
// and odds (the site may have taken higher odds) and its ticket id when it has none.
func placedLateLegs(tx *sql.Tx, userID, at int64, ledger []BotLedgerLeg) error {
	if err := insertLedgerLegs(tx, ledger); err != nil {
		return err
	}
	for _, l := range ledger {
		var ticket any
		if l.TicketID != "" {
			ticket = l.TicketID
		}
		if _, err := tx.Exec(`UPDATE bot_ledger_legs SET stake = ?, odds = ?, ticket_id = COALESCE(ticket_id, ?), updated_at = ?
			WHERE order_id = ? AND leg = ? AND user_id = ? AND result = 'open' AND result_source <> 'manual'`,
			l.Stake, l.Odds, ticket, at, l.OrderID, l.Leg, userID); err != nil {
			return err
		}
	}
	return nil
}

// notPlacedLateLegs makes each of legs (inserted when missing) not_placed: no payout, settled at `at`, result source
// bot. A manual leg (result source manual, result not open) is left as it is.
func notPlacedLateLegs(tx *sql.Tx, userID, at int64, legs []BotLedgerLeg) error {
	if err := insertLedgerLegs(tx, legs); err != nil {
		return err
	}
	for _, l := range legs {
		if _, err := tx.Exec(`UPDATE bot_ledger_legs SET result = 'not_placed', payout = NULL, settled_at = ?, result_source = 'bot', updated_at = ?
			WHERE order_id = ? AND leg = ? AND user_id = ? AND NOT (result_source = 'manual' AND result <> 'open')`,
			at, at, l.OrderID, l.Leg, userID); err != nil {
			return err
		}
	}
	return nil
}

// ConfirmBotOrderLateAlone, in one transaction: userID's order id, still outcome_unknown and not checked, takes reason
// and legsJSON (protocol 17: a lone pressed leg found in its bet history while every other leg was never pressed; the
// state stays outcome_unknown: the found bet stands alone); each of `placed` is written as ConfirmBotOrderLate writes its
// ledger, each of `notPlaced` becomes not_placed (result source bot; a manual leg kept). false (nothing written): the
// order is not outcome_unknown, is checked, or is not userID's.
func (s *Service) ConfirmBotOrderLateAlone(userID int64, id, reason, legsJSON string, at int64, placed, notPlaced []BotLedgerLeg) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE bot_orders SET reason = ?, legs_json = ?
		WHERE id = ? AND user_id = ? AND state = 'outcome_unknown' AND checked_at = 0`, reason, legsJSON, id, userID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := placedLateLegs(tx, userID, at, placed); err != nil {
		return false, err
	}
	if err := notPlacedLateLegs(tx, userID, at, notPlaced); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// EndBotOrderNothingPlacedLate, in one transaction: userID's order id, still outcome_unknown and not checked, becomes
// stopped with reason, legsJSON and a counted stake of 0, checked at `at` (protocol 17: a lone pressed leg proven not
// placed while every other leg was never pressed: nothing was placed); each of `legs` becomes not_placed (result source
// bot; a manual leg kept). false (nothing written): the order is not outcome_unknown, is checked, or is not userID's.
func (s *Service) EndBotOrderNothingPlacedLate(userID int64, id, reason, legsJSON string, at int64, legs []BotLedgerLeg) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE bot_orders SET state = 'stopped', reason = ?, legs_json = ?, stake = 0, checked_at = ?
		WHERE id = ? AND user_id = ? AND state = 'outcome_unknown' AND checked_at = 0`, reason, legsJSON, at, id, userID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := notPlacedLateLegs(tx, userID, at, legs); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// MarkBotOrderNotPlacedLate, in one transaction: userID's order id, still outcome_unknown and not checked, takes reason
// and legsJSON (the agent proved one leg not placed, protocol 12; the state stays outcome_unknown: the other bet stands
// alone), and that leg's ledger row (`leg`, inserted when it is missing) becomes not_placed: no payout, settled at `at`,
// result source bot. A manual leg (result source manual, result not open) is left as it is. false (nothing written): the
// order is not outcome_unknown, is checked, or is not userID's.
func (s *Service) MarkBotOrderNotPlacedLate(userID int64, id, reason, legsJSON string, at int64, leg BotLedgerLeg) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE bot_orders SET reason = ?, legs_json = ?
		WHERE id = ? AND user_id = ? AND state = 'outcome_unknown' AND checked_at = 0`, reason, legsJSON, id, userID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := notPlacedLateLegs(tx, userID, at, []BotLedgerLeg{leg}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// EndBotOrderLate moves userID's order id, still outcome_unknown and not checked, to state with reason and counted
// stake (protocol 12: the standalone cashout of the placed leg after not_placed_late); checked: it is also marked
// checked at `at` (the agent's needs-check windows clear). false (nothing written): the order is not outcome_unknown,
// is checked, or is not userID's.
func (s *Service) EndBotOrderLate(userID int64, id, state, reason string, stake int64, checked bool, at int64) (bool, error) {
	checkedAt := int64(0)
	if checked {
		checkedAt = at
	}
	res, err := s.db.Exec(`UPDATE bot_orders SET state = ?, reason = ?, stake = ?, checked_at = ?
		WHERE id = ? AND user_id = ? AND state = 'outcome_unknown' AND checked_at = 0`, state, reason, stake, checkedAt, id, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// BotLedgerTicketElsewhere: ticketID is stored on another ledger leg of userID than (orderID, leg).
func (s *Service) BotLedgerTicketElsewhere(userID int64, ticketID, orderID string, leg int) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM bot_ledger_legs WHERE user_id = ? AND ticket_id = ? AND NOT (order_id = ? AND leg = ?)`,
		userID, ticketID, orderID, leg).Scan(&n)
	return n > 0, err
}

// BotBankrollPeriod is userID's bankroll period start (migration 21): the latest stored change's start_at; nil = all
// time (never set, or cleared).
func (s *Service) BotBankrollPeriod(userID int64) (*int64, error) {
	var start sql.NullInt64
	err := s.db.QueryRow(`SELECT start_at FROM bot_bankroll_periods WHERE user_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		userID).Scan(&start)
	if err == sql.ErrNoRows || (err == nil && !start.Valid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &start.Int64, nil
}

// SetBotBankrollPeriod stores a change of userID's bankroll period at createdAt: startAt (nil = all time). The earlier
// changes are kept (the history of resets).
func (s *Service) SetBotBankrollPeriod(userID int64, startAt *int64, createdAt int64) error {
	_, err := s.db.Exec(`INSERT INTO bot_bankroll_periods (user_id, start_at, created_at) VALUES (?, ?, ?)`, userID, startAt, createdAt)
	return err
}

// FirstBotBalanceAt is the time of userID's oldest stored balance read; found false when there is none.
func (s *Service) FirstBotBalanceAt(userID int64) (int64, bool, error) {
	var at sql.NullInt64
	if err := s.db.QueryRow(`SELECT MIN(at) FROM bot_balances WHERE user_id = ?`, userID).Scan(&at); err != nil {
		return 0, false, err
	}
	return at.Int64, at.Valid, nil
}

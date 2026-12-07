package accounts

import "database/sql"

// LiveArbRow is one live arb with score data (live_arb_log, migration 24). Times are Unix ms; EndedAt 0 = open.
type LiveArbRow struct {
	ID          int64
	ArbKey      string
	EventID     string
	Sport       string
	MarketType  string
	Line        float64
	FirstSeen   int64
	LastSeen    int64
	EndedAt     int64
	EndReason   string
	FirstProfit float64
	MaxProfit   float64
	FirstJSON   string
	LastJSON    string
	DisagreeMs  int64
	Updates     int64
}

// InsertLiveArb stores a new row and returns its id.
func (s *Service) InsertLiveArb(r LiveArbRow) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO live_arb_log (arb_key, event_id, sport, market_type, line, first_seen, last_seen, ended_at, end_reason,
			first_profit, max_profit, first_json, last_json, disagree_ms, updates)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ArbKey, r.EventID, r.Sport, r.MarketType, r.Line, r.FirstSeen, r.LastSeen, nullIfZero(r.EndedAt), nullString(r.EndReason),
		r.FirstProfit, r.MaxProfit, r.FirstJSON, r.LastJSON, r.DisagreeMs, r.Updates)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateLiveArb writes a row's changing fields (last snapshot, times, max profit, counters, end).
func (s *Service) UpdateLiveArb(r LiveArbRow) error {
	_, err := s.db.Exec(`UPDATE live_arb_log SET last_seen = ?, ended_at = ?, end_reason = ?, max_profit = ?, last_json = ?, disagree_ms = ?, updates = ?
		WHERE id = ?`, r.LastSeen, nullIfZero(r.EndedAt), nullString(r.EndReason), r.MaxProfit, r.LastJSON, r.DisagreeMs, r.Updates, r.ID)
	return err
}

// CloseOpenLiveArbs ends the rows the previous process left open (ended_at = last_seen, reason restart).
func (s *Service) CloseOpenLiveArbs() (int64, error) {
	res, err := s.db.Exec(`UPDATE live_arb_log SET ended_at = last_seen, end_reason = 'restart' WHERE ended_at IS NULL`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneLiveArbLog deletes the rows first seen before cutoffMs.
func (s *Service) PruneLiveArbLog(cutoffMs int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM live_arb_log WHERE first_seen < ?`, cutoffMs)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func nullString(v string) sql.NullString { return sql.NullString{String: v, Valid: v != ""} }

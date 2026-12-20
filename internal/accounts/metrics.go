package accounts

import (
	"database/sql"
	"errors"
	"time"
)

// MoneyMetrics is the money part of the overview (Decision 26). Every effective state here uses graceFor (the grace
// the entitlement uses, at least 7 days while payments are on), never the raw grace_days setting.
type MoneyMetrics struct {
	Payments       string     `json:"payments"` // off, paused, on
	MRR            int64      `json:"mrr"`
	MRRStart       *int64     `json:"mrr_start"` // at the range start (snapshot), null without one
	Paying         int        `json:"paying"`
	PayingStart    *int       `json:"paying_start"` // at the range start (snapshot), null without one
	Trialing       int        `json:"trialing"`
	TrialsEnding   int        `json:"trials_ending"`   // trials converting within 48 h
	FailedRange    int        `json:"failed_range"`    // failed charges in the range
	Churn          *float64   `json:"churn"`           // ended paid ÷ paying at the range start; null without a snapshot
	FailedPayments int        `json:"failed_payments"` // open failed charges
	Chart          []MRRPoint `json:"chart"`           // 12 Prague months, oldest first, the last one live
}

// MRRPoint is one month of the chart.
type MRRPoint struct {
	Month string `json:"month"` // 2026-12
	MRR   int64  `json:"mrr"`
}

// liveMRR computes MRR, paying and trialing now: MRR and paying = effective active, past due and cancels with a
// price (monthlyAmount, the rule planCounts and the customers list share), trialing apart.
func (s *Service) liveMRR() (mrr int64, paying, trialing int, err error) {
	g, err := s.grace(s.db) // graceFor
	if err != nil {
		return 0, 0, 0, err
	}
	now := s.nowMs()
	rows, err := s.db.Query(`SELECT s.state, s.current_period_end, s.cancel_at, s.price, s.period FROM subscriptions s
		JOIN users u ON u.id = s.user_id WHERE s.ended_at IS NULL AND u.deleted_at IS NULL`)
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var end, cancelAt, price sql.NullInt64
		var period sql.NullString
		if err := rows.Scan(&state, &end, &cancelAt, &price, &period); err != nil {
			return 0, 0, 0, err
		}
		switch eff := effectiveState(state, end, cancelAt, now, g); eff {
		case StateTrialing:
			trialing++
		case StateActive, StatePastDue, StateCancels:
			if !price.Valid {
				continue
			}
			paying++
			mrr += monthlyAmount(eff, period.String, price.Int64)
		}
	}
	return mrr, paying, trialing, rows.Err()
}

// SnapshotMRR writes today's (Prague) snapshot; a later call the same day overwrites it, so the day's last one stays.
func (s *Service) SnapshotMRR() error {
	mrr, paying, trialing, err := s.liveMRR()
	if err != nil {
		return err
	}
	now := s.nowMs()
	day := time.UnixMilli(now).In(prague).Format("2006-01-02")
	_, err = s.db.Exec(`INSERT INTO mrr_snapshots (day, mrr, paying, trialing, at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (day) DO UPDATE SET mrr = excluded.mrr, paying = excluded.paying, trialing = excluded.trialing, at = excluded.at`,
		day, mrr, paying, trialing, now)
	return err
}

// snapshotIfDue writes a snapshot when today's is missing or older than an hour (the sweep calls it every pass).
func (s *Service) snapshotIfDue() error {
	now := s.nowMs()
	day := time.UnixMilli(now).In(prague).Format("2006-01-02")
	var at int64
	err := s.db.QueryRow(`SELECT at FROM mrr_snapshots WHERE day = ?`, day).Scan(&at)
	if err == nil && now-at < 3_600_000 {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.SnapshotMRR()
}

// Metrics is the money part of GET /api/admin/overview?range=.
func (s *Service) Metrics(rng string) (MoneyMetrics, error) {
	var m MoneyMetrics
	var err error
	if m.Payments, err = s.paymentsMode(s.db); err != nil {
		return m, err
	}
	if m.MRR, m.Paying, m.Trialing, err = s.liveMRR(); err != nil {
		return m, err
	}
	now := s.nowMs()
	from, err := overviewFrom(rng, now)
	if err != nil {
		return m, err
	}
	startDay := time.UnixMilli(from).In(prague).Format("2006-01-02")
	var startMRR int64
	var startPaying int
	// Decision 26: the start figures (and churn) need a snapshot at or before the range start; without one they are null.
	err = s.db.QueryRow(`SELECT mrr, paying FROM mrr_snapshots WHERE day <= ? ORDER BY day DESC LIMIT 1`, startDay).Scan(&startMRR, &startPaying)
	if err == nil {
		m.MRRStart, m.PayingStart = &startMRR, &startPaying
	} else if !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	// Churn: subscriptions that really paid a plan (a first or renewal payment, a withdrawn one included; a trial
	// that never converted never was paying) and ended inside the range; a plan replaced by a paid plan did not leave
	// (review 2, minor 6).
	var ended int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions s WHERE s.ended_at >= ? AND s.state IN ('expired', 'cancelled')
		AND EXISTS (SELECT 1 FROM payments p WHERE p.subscription_id = s.id AND p.kind IN ('first', 'renewal', 'upgrade')
			AND p.status IN `+paidStatuses+`)
		AND NOT EXISTS (SELECT 1 FROM subscription_events e WHERE e.subscription_id = s.id AND e.kind = 'ended'
			AND json_extract(e.detail_json, '$.reason') = 'Replaced by a paid plan')`, from).Scan(&ended); err != nil {
		return m, err
	}
	if m.PayingStart != nil && *m.PayingStart > 0 {
		c := float64(ended) / float64(*m.PayingStart)
		m.Churn = &c
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM payments p JOIN subscriptions s ON s.id = p.subscription_id
		WHERE p.status = 'failed' AND s.ended_at IS NULL`).Scan(&m.FailedPayments); err != nil {
		return m, err
	}
	if err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM payments WHERE last_failed_at >= ?),
		(SELECT COUNT(*) FROM subscriptions WHERE ended_at IS NULL AND state = 'trialing' AND cancel_at IS NULL AND trial_end <= ?)`,
		from, now+2*86_400_000).Scan(&m.FailedRange, &m.TrialsEnding); err != nil {
		return m, err
	}
	month := time.UnixMilli(now).In(prague)
	month = time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, prague)
	m.Chart = make([]MRRPoint, 12)
	for i := 0; i < 12; i++ {
		mo := month.AddDate(0, i-11, 0)
		pt := MRRPoint{Month: mo.Format("2006-01")}
		if i == 11 {
			pt.MRR = m.MRR
		} else {
			// the last snapshot up to that month's end; 0 when there is none yet (months before the first snapshot)
			err := s.db.QueryRow(`SELECT mrr FROM mrr_snapshots WHERE day < ? ORDER BY day DESC LIMIT 1`,
				mo.AddDate(0, 1, 0).Format("2006-01-02")).Scan(&pt.MRR)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return m, err
			}
		}
		m.Chart[i] = pt
	}
	return m, nil
}

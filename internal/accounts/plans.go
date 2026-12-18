package accounts

import (
	"database/sql"
	"errors"
)

// PlanView is a plan as the admin Plans screen shows it.
type PlanView struct {
	ID             int64        `json:"id"`
	Slug           string       `json:"slug"`
	Name           string       `json:"name"`
	Visibility     string       `json:"visibility"` // public, hidden, invite_only
	SortOrder      int          `json:"sort_order"`
	MostPopular    bool         `json:"most_popular"`
	TrialDays      int          `json:"trial_days"`  // 0 = no trial
	TrialPrice     int64        `json:"trial_price"` // whole Kč
	PriceMonthly   int64        `json:"price_monthly"`
	PriceQuarterly *int64       `json:"price_quarterly"` // null = not sold quarterly
	Entitlements   Entitlements `json:"entitlements"`
	ArchivedAt     *int64       `json:"archived_at"`
	Subscribers    int          `json:"subscribers"` // current subscriptions (trialing, active, past due, free)
	Trialing       int          `json:"trialing"`
	MRR            int64        `json:"mrr"` // whole Kč a month: active and past due, quarterly / 3
}

const planSelect = `SELECT p.id, p.slug, p.name, p.visibility, p.sort_order, p.most_popular, p.trial_days, p.trial_price,
	(SELECT amount FROM plan_prices WHERE plan_id = p.id AND period = 'monthly'),
	(SELECT amount FROM plan_prices WHERE plan_id = p.id AND period = 'quarterly'),
	(SELECT group_concat(key) FROM plan_entitlements WHERE plan_id = p.id),
	p.archived_at,
	(SELECT COUNT(*) FROM subscriptions s WHERE s.plan_id = p.id AND s.ended_at IS NULL AND s.state IN ('trialing', 'active', 'past_due', 'free')),
	(SELECT COUNT(*) FROM subscriptions s WHERE s.plan_id = p.id AND s.ended_at IS NULL AND s.state = 'trialing'),
	(SELECT COALESCE(SUM(CASE s.period WHEN 'monthly' THEN s.price WHEN 'quarterly' THEN CAST(ROUND(s.price / 3.0) AS INTEGER) ELSE 0 END), 0)
		FROM subscriptions s WHERE s.plan_id = p.id AND s.ended_at IS NULL AND s.state IN ('active', 'past_due'))
	FROM plans p`

type scanner interface{ Scan(dest ...any) error }

func scanPlan(sc scanner) (PlanView, error) {
	var p PlanView
	var monthly, quarterly, archived sql.NullInt64
	var keys sql.NullString
	if err := sc.Scan(&p.ID, &p.Slug, &p.Name, &p.Visibility, &p.SortOrder, &p.MostPopular, &p.TrialDays, &p.TrialPrice,
		&monthly, &quarterly, &keys, &archived, &p.Subscribers, &p.Trialing, &p.MRR); err != nil {
		return p, err
	}
	p.PriceMonthly = monthly.Int64
	p.PriceQuarterly = nullable(quarterly)
	p.Entitlements = parseEntitlements(keys.String)
	p.ArchivedAt = nullable(archived)
	return p, nil
}

// ListPlans returns every plan: the offered ones in their order, then the archived ones.
func (s *Service) ListPlans() ([]PlanView, error) {
	rows, err := s.db.Query(planSelect + ` ORDER BY p.archived_at IS NOT NULL, p.sort_order, p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlanView{}
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// planByID is one plan (ErrNotFound when there is none).
func (s *Service) planByID(q querier, id int64) (PlanView, error) {
	p, err := scanPlan(q.QueryRow(planSelect+` WHERE p.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

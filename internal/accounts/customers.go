package accounts

import (
	"database/sql"
	"strings"
)

// CustomerRow is one account in the admin customers list.
type CustomerRow struct {
	ID               int64   `json:"id"`
	Email            string  `json:"email"`
	StaffRole        string  `json:"staff_role,omitempty"`
	CreatedAt        int64   `json:"created_at"`
	LastSeenAt       *int64  `json:"last_seen_at"`
	DisabledAt       *int64  `json:"disabled_at"`
	PlanID           *int64  `json:"plan_id"`   // the current subscription's plan
	PlanName         string  `json:"plan_name"` // "" without a current subscription
	Status           string  `json:"status"`    // effective state; without a current subscription the last one's (expired, cancelled) or none
	Source           string  `json:"source"`
	Period           *string `json:"period"`
	Price            *int64  `json:"price"`
	CurrentPeriodEnd *int64  `json:"current_period_end"`
	CancelAt         *int64  `json:"cancel_at"`
}

const customerSelect = `SELECT u.id, u.email, u.staff_role, u.created_at, u.last_seen_at, u.disabled_at,
	s.plan_id, p.name, s.state, s.source, s.period, s.price, s.current_period_end, s.cancel_at,
	(SELECT l.state FROM subscriptions l WHERE l.user_id = u.id ORDER BY l.id DESC LIMIT 1)
	FROM users u
	LEFT JOIN subscriptions s ON s.user_id = u.id AND s.ended_at IS NULL
	LEFT JOIN plans p ON p.id = s.plan_id
	WHERE u.deleted_at IS NULL`

// customers runs customerSelect + where (more conditions, the order and limit).
func (s *Service) customers(where string, args ...any) ([]CustomerRow, error) {
	grace, err := s.grace(s.db)
	if err != nil {
		return nil, err
	}
	now := s.nowMs()
	rows, err := s.db.Query(customerSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CustomerRow{}
	for rows.Next() {
		var c CustomerRow
		var staff, plan, state, source, period, last sql.NullString
		var seen, disabled, planID, price, end, cancelAt sql.NullInt64
		if err := rows.Scan(&c.ID, &c.Email, &staff, &c.CreatedAt, &seen, &disabled, &planID, &plan, &state, &source,
			&period, &price, &end, &cancelAt, &last); err != nil {
			return nil, err
		}
		c.StaffRole, c.PlanName, c.Source = staff.String, plan.String, source.String
		c.LastSeenAt, c.DisabledAt, c.PlanID = nullable(seen), nullable(disabled), nullable(planID)
		c.Period, c.Price, c.CurrentPeriodEnd, c.CancelAt = nullableString(period), nullable(price), nullable(end), nullable(cancelAt)
		switch {
		case state.Valid:
			c.Status = effectiveState(state.String, end, cancelAt, now, grace)
		case last.Valid:
			c.Status = last.String
		default:
			c.Status = StateNone
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

var customerStatuses = map[string]bool{StateTrialing: true, StateActive: true, StateCancels: true, StatePastDue: true,
	StateFree: true, StateExpired: true, StateCancelled: true, StateNone: true}

const maxCustomers = 1000

// ListCustomers lists accounts, newest first (at most 1000): q filters by email (part, any case), status by the
// effective status ("" = all).
func (s *Service) ListCustomers(q, status string) ([]CustomerRow, error) {
	if status != "" && !customerStatuses[status] {
		return nil, &FieldError{Field: "status"}
	}
	q = strings.TrimSpace(q)
	const filter = ` AND (? = '' OR instr(lower(u.email), lower(?)) > 0) ORDER BY u.created_at DESC, u.id DESC`
	if status == "" {
		return s.customers(filter+` LIMIT 1000`, q, q)
	}
	// The effective status is computed in Go, so the status filter runs before the cap.
	list, err := s.customers(filter, q, q)
	if err != nil {
		return nil, err
	}
	out := []CustomerRow{}
	for _, c := range list {
		if c.Status == status && len(out) < maxCustomers {
			out = append(out, c)
		}
	}
	return out, nil
}

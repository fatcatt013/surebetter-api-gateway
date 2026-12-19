package accounts

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Overview is GET /api/admin/overview: sign-ups in the range and in the range before it (same length, ending where
// this one starts), the funnel of the accounts created in the range, and what needs attention now. Deleted accounts
// are never counted.
type Overview struct {
	Range       string         `json:"range"`
	From        int64          `json:"from"`
	To          int64          `json:"to"`
	Signups     int            `json:"signups"`
	SignupsPrev int            `json:"signups_prev"`
	Funnel      Funnel         `json:"funnel"`
	Attention   []AttentionRow `json:"attention"`
}

// Funnel counts the accounts created in the range: signed up, email verified, onboarded.
type Funnel struct {
	SignedUp  int `json:"signed_up"`
	Verified  int `json:"verified"`
	Onboarded int `json:"onboarded"`

	verifiedOff bool // email is off: no step proves a mailbox, "verified" is null in the JSON
}

// MarshalJSON writes "verified" as null while email is off, so the app hides that step.
func (f Funnel) MarshalJSON() ([]byte, error) {
	out := struct {
		SignedUp  int  `json:"signed_up"`
		Verified  *int `json:"verified"`
		Onboarded int  `json:"onboarded"`
	}{SignedUp: f.SignedUp, Onboarded: f.Onboarded}
	if !f.verifiedOff {
		out.Verified = &f.Verified
	}
	return json.Marshal(out)
}

// AttentionRow is one row of Needs attention. Phase 2 has one kind, free_ending: Free time that ends within 48 h
// (at = its end) on an enabled account.
type AttentionRow struct {
	Kind   string `json:"kind"`
	UserID int64  `json:"user_id"`
	Email  string `json:"email"`
	Detail string `json:"detail"`
	At     int64  `json:"at"`
}

const attentionWindow = 48 * time.Hour

// overviewFrom is the start of range r ending at now: 30d, 90d (days) or 12m (calendar months, UTC); FieldError range
// for anything else.
func overviewFrom(r string, now int64) (int64, error) {
	t := time.UnixMilli(now).UTC()
	switch r {
	case "30d":
		return t.AddDate(0, 0, -30).UnixMilli(), nil
	case "90d":
		return t.AddDate(0, 0, -90).UnixMilli(), nil
	case "12m":
		return addMonths(t, -12).UnixMilli(), nil
	}
	return 0, &FieldError{Field: "range"}
}

// Overview is the overview for range r ("" = 30d).
func (s *Service) Overview(r string) (Overview, error) {
	if r == "" {
		r = "30d"
	}
	now := s.nowMs()
	from, err := overviewFrom(r, now)
	if err != nil {
		return Overview{}, err
	}
	o := Overview{Range: r, From: from, To: now}
	prev := from - (now - from)
	if err := s.db.QueryRow(`SELECT
		COALESCE(SUM(created_at >= ?), 0),
		COALESCE(SUM(created_at < ?), 0),
		COALESCE(SUM(created_at >= ? AND email_verified_at IS NOT NULL), 0),
		COALESCE(SUM(created_at >= ? AND onboarded_at IS NOT NULL), 0)
		FROM users WHERE deleted_at IS NULL AND created_at >= ? AND created_at <= ?`,
		from, from, from, from, prev, now).Scan(&o.Signups, &o.SignupsPrev, &o.Funnel.Verified, &o.Funnel.Onboarded); err != nil {
		return Overview{}, err
	}
	o.Funnel.SignedUp = o.Signups
	o.Funnel.verifiedOff = !s.EmailEnabled()
	if o.Attention, err = s.attention(now); err != nil {
		return Overview{}, err
	}
	return o, nil
}

// Attention is how many rows Needs attention has now (the admin menu's count).
func (s *Service) Attention() (int, error) {
	rows, err := s.attention(s.nowMs())
	return len(rows), err
}

// attention is Needs attention at now: system problems first (the email bounce rate over its limit), then Free time
// ending within 48 h on enabled accounts, soonest first.
func (s *Service) attention(now int64) ([]AttentionRow, error) {
	out := []AttentionRow{}
	st, err := s.EmailStatus()
	if err != nil {
		return nil, err
	}
	if st.Status == "bounces_high" {
		out = append(out, AttentionRow{Kind: "email_bounces", At: now,
			Detail: fmt.Sprintf("Email bounces %.1f%% · 7 days · limit %.0f%%", st.BounceRatePct, st.BounceLimitPct)})
	}
	rows, err := s.db.Query(`SELECT u.id, u.email, p.name, s.state, s.current_period_end, s.cancel_at FROM users u
		JOIN subscriptions s ON s.user_id = u.id AND s.ended_at IS NULL JOIN plans p ON p.id = s.plan_id
		WHERE u.deleted_at IS NULL AND u.disabled_at IS NULL AND s.state = 'free' AND s.current_period_end IS NOT NULL
		AND s.current_period_end <= ? ORDER BY s.current_period_end, u.id`, now+attentionWindow.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r AttentionRow
		var plan, state string
		var end, cancelAt sql.NullInt64
		if err := rows.Scan(&r.UserID, &r.Email, &plan, &state, &end, &cancelAt); err != nil {
			return nil, err
		}
		if effectiveState(state, end, cancelAt, now, 0) != StateFree { // attention reads only free rows: grace does not apply
			continue // already over: the sweep ends it
		}
		r.Kind, r.Detail, r.At = "free_ending", plan+" · free time ends", end.Int64
		out = append(out, r)
	}
	return out, rows.Err()
}

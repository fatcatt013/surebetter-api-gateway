package accounts

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"
)

// MePlan is the account's current subscription, or its latest ended one (state expired or cancelled, ended_at set),
// for banners, the paywall's status and Plan & billing.
type MePlan struct {
	Slug             string  `json:"slug"`
	Name             string  `json:"name"`
	State            string  `json:"state"` // effective: trialing, active, cancels, past_due, free, expired, cancelled
	Source           string  `json:"source"`
	Period           *string `json:"period"` // null for free time
	Price            *int64  `json:"price"`  // whole Kč, null for free time
	CurrentPeriodEnd *int64  `json:"current_period_end"`
	CancelAt         *int64  `json:"cancel_at"`
	TrialEnd         *int64  `json:"trial_end"`
	EndedAt          *int64  `json:"ended_at"`       // null while current
	PendingChange    bool    `json:"pending_change"` // a change waits for the renewal (Plan & billing shows it)
	PastDue          bool    `json:"past_due"`       // an unpaid failed charge: the app shows #c-banner-pastdue
	AccessUntil      *int64  `json:"access_until"`   // while past due: the period end + the effective grace (graceFor)
}

// MeView is /api/auth/me (and the answer of log in, register, verify and reset): the principal plus account data.
type MeView struct {
	Principal
	EmailVerified bool        `json:"email_verified"`
	EmailUnproven bool        `json:"email_unproven"` // made while email was off: the address was never proven
	EmailEnabled  bool        `json:"email_enabled"`  // false only with EMAIL_PROVIDER=off
	CreatedAt     int64       `json:"created_at"`
	Plan          *MePlan     `json:"plan"`           // null = never had a subscription
	TrialEligible bool        `json:"trial_eligible"` // trialEligible (trial.go): email on, mailbox proven, no trial or paid plan before
	SignupPlan    *SignupPlan `json:"signup_plan"`    // the plan chosen before sign-up, until the first subscription
}

// Me reads p's account data.
func (s *Service) Me(p Principal) (MeView, error) {
	v := MeView{Principal: p, EmailEnabled: s.EmailEnabled()}
	var verified, unproven sql.NullInt64
	var chosen sql.NullString
	if err := s.db.QueryRow(`SELECT email_verified_at, email_unproven_at, created_at, signup_plan FROM users WHERE id = ?`, p.UserID).
		Scan(&verified, &unproven, &v.CreatedAt, &chosen); err != nil {
		return v, err
	}
	v.EmailVerified, v.EmailUnproven = verified.Valid, unproven.Valid
	var mp MePlan
	var period sql.NullString
	var price, end, cancelAt, trialEnd, ended sql.NullInt64
	err := s.db.QueryRow(`SELECT p.slug, p.name, s.state, s.source, s.period, s.price, s.current_period_end, s.cancel_at,
			s.trial_end, s.ended_at
		FROM subscriptions s JOIN plans p ON p.id = s.plan_id WHERE s.user_id = ?
		ORDER BY s.ended_at IS NOT NULL, s.ended_at DESC, s.id DESC LIMIT 1`, p.UserID).
		Scan(&mp.Slug, &mp.Name, &mp.State, &mp.Source, &period, &price, &end, &cancelAt, &trialEnd, &ended)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if slug, per, ok := strings.Cut(chosen.String, ":"); chosen.Valid && ok {
			v.SignupPlan = &SignupPlan{Slug: slug, Period: per}
		}
	case err != nil:
		return v, err
	default:
		if !ended.Valid {
			grace, err := s.grace(s.db)
			if err != nil {
				return v, err
			}
			mp.State = effectiveState(mp.State, end, cancelAt, s.nowMs(), grace)
		}
		mp.Period, mp.Price, mp.CurrentPeriodEnd = nullableString(period), nullable(price), nullable(end)
		mp.CancelAt, mp.TrialEnd, mp.EndedAt = nullable(cancelAt), nullable(trialEnd), nullable(ended)
		if !ended.Valid {
			if err := s.db.QueryRow(`SELECT pending_plan_id IS NOT NULL OR pending_period IS NOT NULL FROM subscriptions
				WHERE user_id = ? AND ended_at IS NULL`, p.UserID).Scan(&mp.PendingChange); err != nil {
				return v, err
			}
			if mp.PastDue = mp.State == StatePastDue; mp.PastDue && end.Valid {
				g, err := s.grace(s.db)
				if err != nil {
					return v, err
				}
				until := end.Int64 + g.Milliseconds()
				mp.AccessUntil = &until
			}
		}
		v.Plan = &mp
	}
	if v.TrialEligible, err = s.trialEligible(s.db, p.UserID, p.Email); err != nil {
		return v, err
	}
	return v, nil
}

// writeMe answers with p's MeView; if the account data cannot be read it logs and answers the plain principal, so a
// signed-in user is never refused for it.
func (s *Service) writeMe(w http.ResponseWriter, status int, p Principal) {
	v, err := s.Me(p)
	if err != nil {
		log.Error().Err(err).Int64("user", p.UserID).Msg("me: account data unreadable; plain principal sent")
		writeJSON(w, status, p)
		return
	}
	writeJSON(w, status, v)
}

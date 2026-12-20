package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
	_ "time/tzdata" // Europe/Prague without the OS zone files (scratch image)

	"github.com/rs/zerolog/log"
)

// SubscriptionView is a customer's current subscription as the admin customer page shows it.
type SubscriptionView struct {
	ID               int64        `json:"id"`
	PlanID           int64        `json:"plan_id"`
	PlanName         string       `json:"plan_name"`
	State            string       `json:"state"` // effective: trialing, active, cancels, past_due, free, expired
	Source           string       `json:"source"`
	Period           *string      `json:"period"` // null for free time
	Price            *int64       `json:"price"`  // the locked price, null for free time
	StartedAt        int64        `json:"started_at"`
	CurrentPeriodEnd *int64       `json:"current_period_end"` // period end, trial end or end of free time; null = without end
	CancelAt         *int64       `json:"cancel_at"`
	TrialEnd         *int64       `json:"trial_end"`
	Entitlements     Entitlements `json:"entitlements"` // active now
}

func nullableString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	x := v.String
	return &x
}

// grace reads the grace_days setting.
func (s *Service) grace(q querier) (time.Duration, error) {
	var v sql.NullString
	err := q.QueryRow(`SELECT value FROM settings WHERE key = 'grace_days'`).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return s.graceFor(v.String), nil
}

// graceFor is graceOf(raw), at least minPaidGrace while payments are on: FAPI retries a failed charge daily up to 5
// times, and the customer stays entitled while it still tries (review I3).
func (s *Service) graceFor(raw string) time.Duration {
	g := graceOf(raw)
	if s.pay != nil && g < minPaidGrace {
		g = minPaidGrace
	}
	return g
}

// minPaidGrace is the shortest past-due grace while payments are on.
const minPaidGrace = 7 * 24 * time.Hour

// Subscription is userID's current subscription, nil when there is none.
func (s *Service) Subscription(userID int64) (*SubscriptionView, error) {
	var v SubscriptionView
	var stored string
	var period, keys, grace sql.NullString
	var price, end, cancelAt, trialEnd sql.NullInt64
	err := s.db.QueryRow(`SELECT s.id, s.plan_id, p.name, s.state, s.source, s.period, s.price, s.started_at,
			s.current_period_end, s.cancel_at, s.trial_end,
			(SELECT group_concat(key) FROM plan_entitlements WHERE plan_id = s.plan_id),
			(SELECT value FROM settings WHERE key = 'grace_days')
		FROM subscriptions s JOIN plans p ON p.id = s.plan_id WHERE s.user_id = ? AND s.ended_at IS NULL`, userID).
		Scan(&v.ID, &v.PlanID, &v.PlanName, &stored, &v.Source, &period, &price, &v.StartedAt, &end, &cancelAt, &trialEnd, &keys, &grace)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.State = effectiveState(stored, end, cancelAt, s.nowMs(), s.graceFor(grace.String))
	if entitledState(v.State) {
		v.Entitlements = parseEntitlements(keys.String)
	}
	v.Period, v.Price, v.CurrentPeriodEnd = nullableString(period), nullable(price), nullable(end)
	v.CancelAt, v.TrialEnd = nullable(cancelAt), nullable(trialEnd)
	return &v, nil
}

// curSub is a current subscription row as stored.
type curSub struct {
	id, planID    int64
	state         string
	end, cancelAt sql.NullInt64
}

// currentSub reads userID's current subscription (ok false: none).
func (s *Service) currentSub(q querier, userID int64) (curSub, bool, error) {
	var c curSub
	err := q.QueryRow(`SELECT id, plan_id, state, current_period_end, cancel_at FROM subscriptions WHERE user_id = ? AND ended_at IS NULL`,
		userID).Scan(&c.id, &c.planID, &c.state, &c.end, &c.cancelAt)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// entitled reports whether c gives its plan's entitlements at now.
func (c curSub) entitled(now int64, grace time.Duration) bool {
	return entitledState(effectiveState(c.state, c.end, c.cancelAt, now, grace))
}

// planName is plan id's name.
func planName(q querier, id int64) (string, error) {
	var n string
	err := q.QueryRow(`SELECT name FROM plans WHERE id = ?`, id).Scan(&n)
	return n, err
}

// grantablePlan is plan id's name, for granting or changing to it: FieldError plan_id when there is no such plan,
// ErrPlanArchived when it is archived.
func grantablePlan(q querier, id int64) (string, error) {
	var name string
	var archived sql.NullInt64
	err := q.QueryRow(`SELECT name, archived_at FROM plans WHERE id = ?`, id).Scan(&name, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &FieldError{Field: "plan_id"}
	}
	if err != nil {
		return "", err
	}
	if archived.Valid {
		return "", ErrPlanArchived
	}
	return name, nil
}

// GrantInput is the grant dialog: a duration (7d, 1m, 3m, forever), the plan when the customer has none entitled,
// and an optional note (≤ 500 characters).
type GrantInput struct {
	Duration string `json:"duration"`
	PlanID   int64  `json:"plan_id"`
	Note     string `json:"note"`
}

// grantUntil is from + d (nil for forever); FieldError duration for anything else.
func grantUntil(from int64, d string) (*int64, error) {
	t := time.UnixMilli(from).UTC()
	switch d {
	case "7d":
		t = t.AddDate(0, 0, 7)
	case "1m":
		t = addMonths(t, 1)
	case "3m":
		t = addMonths(t, 3)
	case "forever":
		return nil, nil
	default:
		return nil, &FieldError{Field: "duration"}
	}
	v := t.UnixMilli()
	return &v, nil
}

// addMonths is t plus n months, clamped to the last day of the target month (31 Jan + 1 month = 28 or 29 Feb).
func addMonths(t time.Time, n int) time.Time {
	y, m, d := t.Date()
	first := time.Date(y, m+time.Month(n), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
	last := first.AddDate(0, 1, -1).Day()
	if d > last {
		d = last
	}
	return first.AddDate(0, 0, d-1)
}

var prague = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		panic("Europe/Prague: " + err.Error()) // embedded by time/tzdata: cannot happen
	}
	return loc
}()

var durationLabels = map[string]string{"7d": "7 days free", "1m": "1 month free", "3m": "3 months free", "forever": "free without end"}

// untilLabel is "until 2026-12-11" (a Prague date).
func untilLabel(until int64) string {
	return "until " + time.UnixMilli(until).In(prague).Format("2006-01-02")
}

// GrantFreeTime gives userID free time, audited (subscription.granted): an entitled Free subscription is extended from
// its end on its plan (ErrPlanDiffers when in.PlanID names another, ErrNothingToGrant when it has no end, whatever the
// grant, "forever" included); without an entitled subscription a Free one starts on in.PlanID (required), ending the old row. A paid
// subscription is refused (ErrPaidSubscription) until Phase 4.
func (s *Service) GrantFreeTime(a Actor, userID int64, in GrantInput) (*SubscriptionView, error) {
	if err := checkText(&in.Note, 500, "note"); err != nil {
		return nil, err
	}
	if _, err := grantUntil(0, in.Duration); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	email, err := s.checkTarget(tx, a, userID, false)
	if err != nil {
		return nil, err
	}
	grace, err := s.grace(tx)
	if err != nil {
		return nil, err
	}
	now := s.nowMs()
	cur, ok, err := s.currentSub(tx, userID)
	if err != nil {
		return nil, err
	}
	var name string
	var until *int64
	switch {
	case ok && cur.entitled(now, grace) && cur.state != StateFree:
		return nil, ErrPaidSubscription
	case ok && cur.entitled(now, grace):
		if in.PlanID != 0 && in.PlanID != cur.planID {
			return nil, ErrPlanDiffers
		}
		if !cur.end.Valid {
			return nil, ErrNothingToGrant
		}
		if until, err = grantUntil(cur.end.Int64, in.Duration); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE subscriptions SET current_period_end = ?, updated_at = ? WHERE id = ?`, nullTime(until), now, cur.id); err != nil {
			return nil, err
		}
		detail := map[string]any{"from": cur.end.Int64, "until": until}
		if in.Note != "" {
			detail["note"] = in.Note
		}
		if err := s.subscriptionEvent(tx, cur.id, userID, "extended", a.ID, detail); err != nil {
			return nil, err
		}
		if name, err = planName(tx, cur.planID); err != nil {
			return nil, err
		}
	default:
		if in.PlanID == 0 {
			return nil, &FieldError{Field: "plan_id"}
		}
		if name, err = grantablePlan(tx, in.PlanID); err != nil {
			return nil, err
		}
		if ok {
			if err := s.endSubscription(tx, cur.id, userID, StateExpired, a.ID, "replaced by free time"); err != nil {
				return nil, err
			}
		}
		if until, err = grantUntil(now, in.Duration); err != nil {
			return nil, err
		}
		if _, err := s.startFreeSubscription(tx, userID, in.PlanID, until, SourceAdminGrant, a.ID, in.Note); err != nil {
			return nil, err
		}
	}
	detail := fmt.Sprintf("%s · %s", name, durationLabels[in.Duration])
	if until != nil {
		detail += " · " + untilLabel(*until)
	}
	if in.Note != "" {
		detail += " · " + in.Note
	}
	if err := s.writeAudit(tx, a.entry("subscription.granted", "user", userID, email, detail)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.conns.AccessChanged(userID)
	return s.committedSubscription(userID)
}

// committedSubscription reads userID's subscription after a committed change: a failed read is logged and the change
// still reported done (nil view), since an error would invite a retry that repeats it.
func (s *Service) committedSubscription(userID int64) (*SubscriptionView, error) {
	v, err := s.Subscription(userID)
	if err != nil {
		log.Error().Err(err).Int64("user", userID).Msg("subscription read after a committed change failed")
		return nil, nil
	}
	return v, nil
}

// endSubscription ends subscription id now in state (expired or cancelled), with an "ended" event.
func (s *Service) endSubscription(q querier, id, userID int64, state string, actorID int64, reason string) error {
	now := s.nowMs()
	if _, err := q.Exec(`UPDATE subscriptions SET state = ?, ended_at = ?, updated_at = ? WHERE id = ?`, state, now, now, id); err != nil {
		return err
	}
	return s.subscriptionEvent(q, id, userID, "ended", actorID, map[string]any{"reason": reason})
}

// endCurrentSubscription ends userID's current subscription, if any, as cancelled with reason (an "ended" event, no
// actor): for a stale row that is about to be taken over or released, so its Free time cannot block the UNIQUE
// current-subscription index or stay current on a soft-deleted row.
func (s *Service) endCurrentSubscription(q querier, userID int64, reason string) error {
	cur, ok, err := s.currentSub(q, userID)
	if err != nil || !ok {
		return err
	}
	return s.endSubscription(q, cur.id, userID, StateCancelled, 0, reason)
}

// RemoveFreeTime ends userID's Free subscription now (state cancelled), audited (subscription.free_removed). The
// customer is left without a plan. ErrNoSubscription without a current one, ErrNotFree for a paid one.
func (s *Service) RemoveFreeTime(a Actor, userID int64, note string) error {
	if err := checkText(&note, 500, "note"); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	email, err := s.checkTarget(tx, a, userID, false)
	if err != nil {
		return err
	}
	cur, ok, err := s.currentSub(tx, userID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoSubscription
	}
	if cur.state != StateFree {
		return ErrNotFree
	}
	if err := s.endSubscription(tx, cur.id, userID, StateCancelled, a.ID, "free time removed"); err != nil {
		return err
	}
	name, err := planName(tx, cur.planID)
	if err != nil {
		return err
	}
	if note != "" {
		name += " · " + note
	}
	if err := s.writeAudit(tx, a.entry("subscription.free_removed", "user", userID, email, name)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.conns.AccessChanged(userID)
	return nil
}

// ChangePlan moves userID's entitled Free subscription to plan planID without payment (its end stays), audited
// (subscription.plan_changed). ErrNoSubscription without an entitled one, ErrPaidSubscription for a paid one (Phase 4
// prorates), ErrSamePlan, ErrPlanArchived, FieldError plan_id.
func (s *Service) ChangePlan(a Actor, userID, planID int64, note string) (*SubscriptionView, error) {
	if err := checkText(&note, 500, "note"); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	email, err := s.checkTarget(tx, a, userID, false)
	if err != nil {
		return nil, err
	}
	grace, err := s.grace(tx)
	if err != nil {
		return nil, err
	}
	cur, ok, err := s.currentSub(tx, userID)
	if err != nil {
		return nil, err
	}
	if !ok || !cur.entitled(s.nowMs(), grace) {
		return nil, ErrNoSubscription
	}
	if cur.state != StateFree {
		return nil, ErrPaidSubscription
	}
	if planID == cur.planID {
		return nil, ErrSamePlan
	}
	to, err := grantablePlan(tx, planID)
	if err != nil {
		return nil, err
	}
	from, err := planName(tx, cur.planID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET plan_id = ?, updated_at = ? WHERE id = ?`, planID, s.nowMs(), cur.id); err != nil {
		return nil, err
	}
	detail := map[string]any{"from": cur.planID, "to": planID}
	if note != "" {
		detail["note"] = note
	}
	if err := s.subscriptionEvent(tx, cur.id, userID, "plan_changed", a.ID, detail); err != nil {
		return nil, err
	}
	text := from + " → " + to
	if note != "" {
		text += " · " + note
	}
	if err := s.writeAudit(tx, a.entry("subscription.plan_changed", "user", userID, email, text)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.conns.AccessChanged(userID)
	return s.committedSubscription(userID)
}

package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/rs/zerolog/log"
)

// Subscription sources (subscriptions.source).
const (
	SourceSelf       = "self"
	SourceInvite     = "invite"
	SourceAdminGrant = "admin_grant"
)

// planIDBySlug is the id of the plan with slug (archived or not). ErrNotFound when there is none.
func planIDBySlug(q querier, slug string) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT id FROM plans WHERE slug = ?`, slug).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// nullTime stores nil as NULL.
func nullTime(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

// startFreeSubscription gives userID a Free subscription on planID until until (nil = without end), with its "created"
// event. The user must have no current subscription (the partial unique index refuses a second). q may be a
// transaction: it never touches s.db.
func (s *Service) startFreeSubscription(q querier, userID, planID int64, until *int64, source string, actorID int64, note string) (int64, error) {
	now := s.nowMs()
	res, err := q.Exec(`INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, current_period_end, updated_at)
		VALUES (?, ?, 'free', ?, ?, ?, ?)`, userID, planID, source, now, nullTime(until), now)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	detail := map[string]any{"plan_id": planID, "until": until}
	if note != "" {
		detail["note"] = note
	}
	return id, s.subscriptionEvent(q, id, userID, "created", actorID, detail)
}

// subscriptionEvent appends one row of a subscription's timeline (kind: created, extended, plan_changed, ended,
// expired). actorID 0 = no staff member (the system, the customer).
func (s *Service) subscriptionEvent(q querier, subID, userID int64, kind string, actorID int64, detail map[string]any) error {
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = q.Exec(`INSERT INTO subscription_events (subscription_id, user_id, at, kind, actor_id, detail_json) VALUES (?, ?, ?, ?, ?, ?)`,
		subID, userID, s.nowMs(), kind, nullID(actorID), string(b))
	return err
}

// staffRoleForInvite is the staff role an invite gives: owner for the bootstrap invite, admin for an admin invite.
func staffRoleForInvite(inv inviteRow) string {
	switch {
	case inv.bootstrap:
		return StaffOwner
	case inv.role == RoleAdmin:
		return StaffAdmin
	}
	return ""
}

// setupNewAccount is what Register adds to a new account: email counted as verified (the invite reached it), the
// invite's staff role, and the invite's Free time on its plan counted from sign-up (a Phase 1 invite: Pro without
// end). tx is Register's transaction.
func (s *Service) setupNewAccount(tx querier, userID int64, inv inviteRow, now int64) error {
	if _, err := tx.Exec(`UPDATE users SET email_verified_at = ?, staff_role = ? WHERE id = ?`,
		now, nullString(staffRoleForInvite(inv)), userID); err != nil {
		return err
	}
	planID, until, err := invitePlan(tx, inv.planID, inv.free, now)
	if err != nil {
		return err
	}
	_, err = s.startFreeSubscription(tx, userID, planID, until, SourceInvite, 0, "")
	return err
}

// invitePlan is what an invite gives from sign-up time from: its plan (archived or not, the invite promised it; Pro
// for a Phase 1 invite) and the end of its free time (nil = without end).
func invitePlan(q querier, planID sql.NullInt64, free sql.NullString, from int64) (int64, *int64, error) {
	id := planID.Int64
	if !planID.Valid {
		var err error
		if id, err = planIDBySlug(q, "pro"); err != nil {
			return 0, nil, err
		}
	}
	d := "forever"
	if free.Valid {
		d = free.String
	}
	until, err := grantUntil(from, d)
	return id, until, err
}

// endReason is the audit detail of a subscription the sweep ends; it mirrors effectiveState's expired branches.
func endReason(stored string, periodEnd, cancelAt sql.NullInt64, now int64) string {
	switch {
	case stored == StateFree:
		return "Free time ended"
	case cancelAt.Valid && now >= cancelAt.Int64:
		return "Cancelled at period end"
	case !periodEnd.Valid:
		return "No period end"
	}
	return "Grace period ended"
}

// ExpireDue ends every current subscription whose effective state is no longer entitled (free time over, a cancel
// reached, the grace period passed, a paid row without a period end): state expired, ended_at now, an "expired" event
// and a system audit row, one transaction each. A row that fails is logged and skipped (the errors are joined and
// returned); AccessChanged runs after the commits for every user whose expiry committed, and those users are returned.
func (s *Service) ExpireDue() ([]int64, error) {
	now := s.nowMs()
	var graceRaw sql.NullString
	if err := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'grace_days'`).Scan(&graceRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	grace := s.graceFor(graceRaw.String)
	type due struct {
		id, userID, updatedAt int64
		email                 string
		reason                string
	}
	var list []due
	// Free rows without end or cancel are never due; a paid row is checked even without a period end (expired).
	rows, err := s.db.Query(`SELECT s.id, s.user_id, s.state, s.current_period_end, s.cancel_at, s.updated_at, u.email
		FROM subscriptions s JOIN users u ON u.id = s.user_id
		WHERE s.ended_at IS NULL AND (s.current_period_end IS NOT NULL OR s.cancel_at IS NOT NULL
			OR s.state NOT IN ('free', 'expired', 'cancelled'))`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var d due
		var state string
		var end, cancelAt sql.NullInt64
		if err := rows.Scan(&d.id, &d.userID, &state, &end, &cancelAt, &d.updatedAt, &d.email); err != nil {
			rows.Close()
			return nil, err
		}
		if !entitledState(effectiveState(state, end, cancelAt, now, grace)) {
			d.reason = endReason(state, end, cancelAt, now)
			list = append(list, d)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var users []int64
	var errs []error
	for _, d := range list {
		ended, err := s.expireOne(d.id, d.userID, d.email, d.reason, d.updatedAt)
		if err != nil {
			log.Error().Err(err).Int64("subscription", d.id).Int64("user", d.userID).Msg("subscription expiry failed")
			errs = append(errs, err)
			continue
		}
		if ended {
			users = append(users, d.userID)
		}
	}
	for _, u := range users {
		s.conns.AccessChanged(u)
	}
	return users, errors.Join(errs...)
}

// expireOne ends subscription id (false when it ended or changed since the scan: updated_at no longer seen).
func (s *Service) expireOne(id, userID int64, email, reason string, seenUpdatedAt int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := s.nowMs()
	res, err := tx.Exec(`UPDATE subscriptions SET state = 'expired', ended_at = ?, updated_at = ?
		WHERE id = ? AND ended_at IS NULL AND updated_at = ?`, now, now, id, seenUpdatedAt)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if err := s.subscriptionEvent(tx, id, userID, "expired", 0, map[string]any{"reason": reason}); err != nil {
		return false, err
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorSystem, Action: "subscription.expired", TargetKind: "user",
		TargetID: userID, TargetLabel: email, Detail: reason}); err != nil {
		return false, err
	}
	// Nothing is charged after access ended (Decision 24).
	if sub, err := scanSub(tx.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE id = ?`, id)); err == nil && sub.periodicID() != 0 {
		if err := s.queueStopTasks(tx, sub, "Subscription expired"); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// BotPauseCandidates lists the users who have a bot code (not revoked), are not paused in the stored bot settings and
// whose current subscription gives no bots (none, not entitled by effectiveState, or a plan without the bots key):
// the ones whose pause may have been lost (a read that gave up after its retries, an in-memory pause lost on
// restart). One query; the grace setting is read once and the decision made in Go like access(). An unreadable row is
// logged and skipped.
func (s *Service) BotPauseCandidates() ([]int64, error) {
	var graceRaw sql.NullString
	if err := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'grace_days'`).Scan(&graceRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	grace := s.graceFor(graceRaw.String)
	now := s.nowMs()
	rows, err := s.db.Query(`SELECT u.id, s.state, s.current_period_end, s.cancel_at,
			EXISTS (SELECT 1 FROM plan_entitlements e WHERE e.plan_id = s.plan_id AND e.key = 'bots')
		FROM users u
		LEFT JOIN bot_settings b ON b.user_id = u.id
		LEFT JOIN subscriptions s ON s.user_id = u.id AND s.ended_at IS NULL
		WHERE COALESCE(b.paused, 0) = 0
			AND EXISTS (SELECT 1 FROM extension_codes c WHERE c.user_id = u.id AND c.kind = ? AND c.revoked_at IS NULL)`, KindBot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		var state sql.NullString
		var end, cancelAt sql.NullInt64
		var hasBots sql.NullBool
		if err := rows.Scan(&id, &state, &end, &cancelAt, &hasBots); err != nil {
			log.Error().Err(err).Msg("bot pause candidates: unreadable row skipped")
			continue
		}
		entitled := state.Valid && entitledState(effectiveState(state.String, end, cancelAt, now, grace))
		if !entitled || !hasBots.Bool {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// ReassertBotPauses calls AccessChanged (the idempotent plan pause) for every BotPauseCandidates user.
func (s *Service) ReassertBotPauses() ([]int64, error) {
	users, err := s.BotPauseCandidates()
	for _, u := range users {
		s.conns.AccessChanged(u)
	}
	return users, err
}

// RunSubscriptionSweep runs one sweep every interval until ctx ends. Start it only once the connection layer's access
// and botsLost hooks are wired, or AccessChanged does nothing.
func (s *Service) RunSubscriptionSweep(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	if _, err := s.RepairMissingSubscriptions(); err != nil {
		log.Error().Err(err).Msg("subscription repair failed")
	}
	s.SweepOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.SweepOnce()
		}
	}
}

// SweepOnce is one pass: expire what is due, then re-assert the bot pause of users whose plan has no bots.
func (s *Service) SweepOnce() {
	users, err := s.ExpireDue()
	if err != nil {
		log.Error().Err(err).Msg("subscription sweep failed")
	}
	if len(users) > 0 {
		log.Info().Int("ended", len(users)).Msg("subscriptions expired")
	}
	if users, err := s.ReassertBotPauses(); err != nil {
		log.Error().Err(err).Msg("bot pause re-assert failed")
	} else if len(users) > 0 {
		log.Debug().Int("users", len(users)).Msg("bot pause re-assert checked (plan without bots)")
	}
	if err := s.snapshotIfDue(); err != nil {
		log.Error().Err(err).Msg("mrr snapshot failed")
	}
	if s.pay != nil {
		s.SendReminders()
	}
}

// RepairMissingSubscriptions gives every non-deleted, invite-registered user (an invite names them in used_by; self
// sign-ups never get Pro here) with no subscriptions row at all the latest used invite's plan and free time, counted
// from sign-up (the row setupNewAccount gives: same source, its "created" event with the note "repaired", a system audit row
// subscription.repaired), all in one transaction; the count is logged when > 0. The trap it closes: the gateway rolled back
// to an image before migrations 27/28, accounts registered meanwhile, then rolled forward. A user with any row, ended
// ones included (free time removed, expired), is never touched. After the commit AccessChanged runs for each repaired
// user. Idempotent; RunSubscriptionSweep runs it once at start.
func (s *Service) RepairMissingSubscriptions() (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT u.id, u.email, u.created_at, i.plan_id, i.free FROM users u
		JOIN invites i ON i.id = (SELECT MAX(x.id) FROM invites x WHERE x.used_by = u.id)
		WHERE u.deleted_at IS NULL AND NOT EXISTS (SELECT 1 FROM subscriptions s WHERE s.user_id = u.id) ORDER BY u.id`)
	if err != nil {
		return 0, err
	}
	type miss struct {
		id, createdAt int64
		email         string
		planID        sql.NullInt64
		free          sql.NullString
	}
	var list []miss
	for rows.Next() {
		var m miss
		if err := rows.Scan(&m.id, &m.email, &m.createdAt, &m.planID, &m.free); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, m)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(list) == 0 {
		return 0, nil
	}
	for _, m := range list {
		// The invite's offer from sign-up; if it is already over, the sweep right after the repair expires it.
		planID, until, err := invitePlan(tx, m.planID, m.free, m.createdAt)
		if err != nil {
			return 0, err
		}
		name, err := planName(tx, planID)
		if err != nil {
			return 0, err
		}
		if _, err := s.startFreeSubscription(tx, m.id, planID, until, SourceInvite, 0, "repaired"); err != nil {
			return 0, err
		}
		if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorSystem, Action: "subscription.repaired", TargetKind: "user",
			TargetID: m.id, TargetLabel: m.email, Detail: "No subscription at start; gave Free · " + name}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	log.Warn().Int("accounts", len(list)).Msg("accounts without a subscription were given their invite's Free time")
	for _, m := range list {
		s.conns.AccessChanged(m.id)
	}
	return len(list), nil
}

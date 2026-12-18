package accounts

import (
	"database/sql"
	"errors"
	"encoding/json"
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

// setupNewAccount is what Register adds to a new account. Phase 1 invites carry no plan (Phase 2 adds plan and free
// time), so every invited account starts like the accounts the cut-over moved: email counted as verified (the invite
// reached it), the invite's staff role, a Free subscription without end on Pro. tx is Register's transaction.
func (s *Service) setupNewAccount(tx querier, userID int64, inv inviteRow, now int64) error {
	if _, err := tx.Exec(`UPDATE users SET email_verified_at = ?, staff_role = ? WHERE id = ?`,
		now, nullString(staffRoleForInvite(inv)), userID); err != nil {
		return err
	}
	planID, err := planIDBySlug(tx, "pro")
	if err != nil {
		return err
	}
	_, err = s.startFreeSubscription(tx, userID, planID, nil, SourceInvite, 0, "")
	return err
}

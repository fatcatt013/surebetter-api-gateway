package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// userEmail is userID's email (ErrNotFound for an unknown or deleted user).
func (s *Service) userEmail(q querier, userID int64) (string, error) {
	var email string
	err := q.QueryRow(`SELECT email FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return email, err
}

// checkText trims v and refuses it (FieldError field) past max characters.
func checkText(v *string, max int, field string) error {
	*v = strings.TrimSpace(*v)
	if utf8.RuneCountInString(*v) > max {
		return &FieldError{Field: field}
	}
	return nil
}

// InviteInput is the admin invite form: role (user; admin = an Admin invite, which needs the team permission), an
// optional email the account must use, the plan (0 = Pro) with its free time from sign-up (forever, 7d, 1m, 3m; "" =
// forever) and how long the link works (24h, 7d, 30d; "" = 7d).
type InviteInput struct {
	Role      string `json:"role"`
	Email     string `json:"email"`
	PlanID    int64  `json:"plan_id"`
	Free      string `json:"free"`
	ExpiresIn string `json:"expires_in"`
}

// CreateInviteAs creates an invite for staff member a, audited (invite.created: the email or "User invite" / "Admin
// invite", detail "<Plan> · <free time>") in the same transaction. An archived plan is refused (ErrPlanArchived), an
// unknown one is FieldError plan_id, an email that already has an account ErrEmailTaken.
func (s *Service) CreateInviteAs(a Actor, in InviteInput) (NewInvite, error) {
	if in.Role == "" {
		in.Role = RoleUser
	}
	if !validRole(in.Role) {
		return NewInvite{}, ErrBadRole
	}
	if in.Role == RoleAdmin && !Can(a.Role, PermTeam) {
		return NewInvite{}, ErrForbidden
	}
	if in.Free == "" {
		in.Free = "forever"
	}
	if _, ok := inviteFreeLabels[in.Free]; !ok {
		return NewInvite{}, &FieldError{Field: "free"}
	}
	if in.ExpiresIn == "" {
		in.ExpiresIn = "7d"
	}
	ttl, ok := inviteTTLs[in.ExpiresIn]
	if !ok {
		return NewInvite{}, &FieldError{Field: "expires_in"}
	}
	email := ""
	if strings.TrimSpace(in.Email) != "" {
		e, err := normalizeEmail(in.Email)
		if err != nil {
			return NewInvite{}, &FieldError{Field: "email"}
		}
		email = e
	}
	tx, err := s.db.Begin()
	if err != nil {
		return NewInvite{}, err
	}
	defer tx.Rollback()
	planID := in.PlanID
	if planID == 0 {
		if planID, err = planIDBySlug(tx, "pro"); err != nil {
			return NewInvite{}, err
		}
	}
	name, err := grantablePlan(tx, planID)
	if err != nil {
		return NewInvite{}, err
	}
	if email != "" {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE email = ?`, email).Scan(&n); err != nil {
			return NewInvite{}, err
		}
		if n > 0 {
			return NewInvite{}, ErrEmailTaken
		}
	}
	inv, err := s.insertInvite(tx, inviteSpec{createdBy: a.ID, role: in.Role, ttl: ttl, email: email, planID: planID, free: in.Free})
	if err != nil {
		return NewInvite{}, err
	}
	label := email
	if label == "" {
		label = "User invite"
		if in.Role == RoleAdmin {
			label = "Admin invite"
		}
	}
	if err := s.writeAudit(tx, a.entry("invite.created", "invite", inv.ID, label, name+" · "+inviteFreeLabels[in.Free])); err != nil {
		return NewInvite{}, err
	}
	return inv, tx.Commit()
}

// RevokeInviteAs is RevokeInvite by a, audited (invite.revoked).
func (s *Service) RevokeInviteAs(a Actor, id int64) error {
	if err := s.RevokeInvite(id); err != nil {
		return err
	}
	s.logAudit(a.entry("invite.revoked", "invite", id, fmt.Sprintf("Invite %d", id), ""))
	return nil
}

// DisableUser disables or enables userID (SetDisabled) for staff member a, with an optional reason (≤ 500 characters),
// audited (user.disabled / user.enabled). Only an Owner may disable or enable a staff member; nobody themselves.
func (s *Service) DisableUser(a Actor, userID int64, disabled bool, reason string) error {
	if err := checkText(&reason, 500, "reason"); err != nil {
		return err
	}
	email, err := s.checkTarget(s.db, a, userID, false)
	if err != nil {
		return err
	}
	if err := s.SetDisabled(a.ID, userID, disabled); err != nil {
		return err
	}
	action := "user.enabled"
	if disabled {
		action = "user.disabled"
	}
	s.logAudit(a.entry(action, "user", userID, email, reason))
	return nil
}

// checkTarget is the one rule for a staff action on user userID: the target must exist (ErrNotFound), is not the actor
// unless allowSelf (ErrSelf), and a staff member is acted on only by an Owner (ErrForbidden). It returns the target's
// email. Run it inside the action's transaction when there is one.
func (s *Service) checkTarget(q querier, a Actor, userID int64, allowSelf bool) (string, error) {
	var email string
	var staff sql.NullString
	err := q.QueryRow(`SELECT email, staff_role FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&email, &staff)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if a.ID == userID && !allowSelf {
		return "", ErrSelf
	}
	if staff.Valid && a.Role != StaffOwner {
		return "", ErrForbidden
	}
	return email, nil
}

// CreateResetAs is CreateReset by a, audited (user.password_reset_sent: until Phase 2 sends email, staff hand the code
// over).
func (s *Service) CreateResetAs(a Actor, userID int64) (NewReset, error) {
	email, err := s.checkTarget(s.db, a, userID, false)
	if err != nil {
		return NewReset{}, err
	}
	reset, err := s.CreateReset(a.ID, userID)
	if err != nil {
		return reset, err
	}
	s.logAudit(a.entry("user.password_reset_sent", "user", userID, email, "Code issued"))
	return reset, nil
}

// SignOutEverywhere deletes every session of userID and closes their sockets, audited (user.signed_out). Allowed on
// yourself; a staff member only by an Owner. It returns the number of sessions ended.
func (s *Service) SignOutEverywhere(a Actor, userID int64) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	email, err := s.checkTarget(tx, a, userID, true)
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(`DELETE FROM sessions WHERE user_id = ? RETURNING id`, userID)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		s.conns.CloseSession(id)
	}
	s.logAudit(a.entry("user.signed_out", "user", userID, email, fmt.Sprintf("%d sessions", len(ids))))
	return len(ids), nil
}

// RevokeCustomerCode revokes userID's extension or bot code codeID (RevokeExtensionCode), audited (code.revoked).
func (s *Service) RevokeCustomerCode(a Actor, userID, codeID int64) error {
	email, err := s.checkTarget(s.db, a, userID, true)
	if err != nil {
		return err
	}
	var name, kind string
	err = s.db.QueryRow(`SELECT name, kind FROM extension_codes WHERE id = ? AND user_id = ?`, codeID, userID).Scan(&name, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := s.RevokeExtensionCode(userID, codeID); err != nil {
		return err
	}
	s.logAudit(a.entry("code.revoked", "user", userID, email, fmt.Sprintf("%s code %s", kind, name)))
	return nil
}

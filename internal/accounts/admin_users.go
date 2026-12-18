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

// CreateInviteAs is CreateInvite by staff member a, audited (invite.created).
func (s *Service) CreateInviteAs(a Actor, role string) (NewInvite, error) {
	if role == RoleAdmin && !Can(a.Role, PermTeam) {
		return NewInvite{}, ErrForbidden
	}
	inv, err := s.CreateInvite(a.ID, role)
	if err != nil {
		return inv, err
	}
	label := "User invite"
	if role == RoleAdmin {
		label = "Admin invite"
	}
	s.logAudit(a.entry("invite.created", "invite", inv.ID, label, ""))
	return inv, nil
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

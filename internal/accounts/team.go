package accounts

import (
	"database/sql"
	"errors"
)

// TeamMember is one staff member.
type TeamMember struct {
	ID         int64  `json:"id"`
	Email      string `json:"email"`
	StaffRole  string `json:"staff_role"`
	LastSeenAt *int64 `json:"last_seen_at"`
	DisabledAt *int64 `json:"disabled_at"`
}

// ListTeam returns the staff, owners first.
func (s *Service) ListTeam() ([]TeamMember, error) {
	rows, err := s.db.Query(`SELECT id, email, staff_role, last_seen_at, disabled_at FROM users
		WHERE staff_role IS NOT NULL AND deleted_at IS NULL
		ORDER BY CASE staff_role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END, email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TeamMember{}
	for rows.Next() {
		var m TeamMember
		var seen, disabled sql.NullInt64
		if err := rows.Scan(&m.ID, &m.Email, &m.StaffRole, &seen, &disabled); err != nil {
			return nil, err
		}
		m.LastSeenAt, m.DisabledAt = nullable(seen), nullable(disabled)
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddTeamMember makes the existing account email staff with role, audited (team.member_added). New people join as
// staff through Phase 2's invites.
func (s *Service) AddTeamMember(a Actor, email, role string) (TeamMember, error) {
	if !validStaffRole(role) {
		return TeamMember{}, ErrBadRole
	}
	email, err := normalizeEmail(email)
	if err != nil {
		return TeamMember{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return TeamMember{}, err
	}
	defer tx.Rollback()
	var m TeamMember
	var staff sql.NullString
	var seen, disabled, verified sql.NullInt64
	err = tx.QueryRow(`SELECT id, email, staff_role, last_seen_at, disabled_at, email_verified_at FROM users WHERE email = ? AND deleted_at IS NULL`, email).
		Scan(&m.ID, &m.Email, &staff, &seen, &disabled, &verified)
	if errors.Is(err, sql.ErrNoRows) {
		return TeamMember{}, ErrNotFound
	}
	if err != nil {
		return TeamMember{}, err
	}
	if staff.Valid {
		return TeamMember{}, ErrAlreadyStaff
	}
	if disabled.Valid {
		return TeamMember{}, ErrUserDisabled
	}
	// An address never proven may belong to whoever signed up with it (email off): its live session must not turn staff.
	if !verified.Valid {
		return TeamMember{}, ErrUserUnverified
	}
	if _, err := tx.Exec(`UPDATE users SET staff_role = ?, role = ? WHERE id = ?`, role, legacyRole(role), m.ID); err != nil {
		return TeamMember{}, err
	}
	if err := s.writeAudit(tx, a.entry("team.member_added", "user", m.ID, m.Email, staffLabel(role))); err != nil {
		return TeamMember{}, err
	}
	if err := tx.Commit(); err != nil {
		return TeamMember{}, err
	}
	m.StaffRole, m.LastSeenAt, m.DisabledAt = role, nullable(seen), nullable(disabled)
	return m, nil
}

// SetStaffRole changes staff member userID's role ("" removes them from the team), audited (team.role_changed /
// team.member_removed), users.role in step. The last enabled Owner keeps the role (ErrLastOwner). A user who is not
// staff is ErrNotFound (AddTeamMember adds).
func (s *Service) SetStaffRole(a Actor, userID int64, role string) error {
	if role != "" && !validStaffRole(role) {
		return ErrBadRole
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var email string
	var cur sql.NullString
	err = tx.QueryRow(`SELECT email, staff_role FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&email, &cur)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !cur.Valid) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if cur.String == role {
		return nil
	}
	if cur.String == StaffOwner {
		others, err := enabledOwnersExcept(tx, userID)
		if err != nil {
			return err
		}
		if others == 0 {
			return ErrLastOwner
		}
	}
	if _, err := tx.Exec(`UPDATE users SET staff_role = ?, role = ? WHERE id = ?`, nullString(role), legacyRole(role), userID); err != nil {
		return err
	}
	action := "team.role_changed"
	if role == "" {
		action = "team.member_removed"
	}
	if err := s.writeAudit(tx, a.entry(action, "user", userID, email, staffLabel(cur.String)+" → "+staffLabel(role))); err != nil {
		return err
	}
	return tx.Commit()
}

// enabledOwnersExcept counts the enabled, not deleted Owners other than id. Every change that can take an Owner away
// (role change, disabling) must check it in its own transaction; a future account delete must use it inside its
// transaction too.
func enabledOwnersExcept(q querier, id int64) (int, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM users WHERE staff_role = 'owner' AND disabled_at IS NULL AND deleted_at IS NULL AND id != ?`, id).Scan(&n)
	return n, err
}

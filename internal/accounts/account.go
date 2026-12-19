package accounts

import (
	"errors"
	"strings"
)

// The customer's own account (Phase 3a): password, email, deletion. Self-actions write no audit row (the spec audits
// staff actions); an account deletion is on the subscription timeline.

// confirmPassword checks userID's current password; a wrong one counts as a failure for ip.
func (s *Service) confirmPassword(userID int64, ip, password string) error {
	var hash string
	if err := s.db.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&hash); err != nil {
		return err
	}
	if !verifyPassword(password, hash) {
		s.ipLimit.fail(ip)
		return ErrWrongPassword
	}
	return nil
}

// returningIDs runs a statement with RETURNING id and collects the ids.
func returningIDs(q rowsQuerier, query string, args ...any) ([]int64, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Close()
}

// ChangePassword sets p's password after checking the current one. The account's other sessions end (this one stays),
// open reset links and staff-issued codes are void; extension and bot codes keep working.
func (s *Service) ChangePassword(p Principal, ip, current, password string) error {
	if err := s.checkIP(ip); err != nil {
		return err
	}
	if err := checkPassword(password); err != nil {
		return err
	}
	if err := s.confirmPassword(p.UserID, ip, current); err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.nowMs()
	if _, err := tx.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, hash, p.UserID); err != nil {
		return err
	}
	ended, err := returningIDs(tx, `DELETE FROM sessions WHERE user_id = ? AND id <> ? RETURNING id`, p.UserID, p.SessionID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE reset_links SET expires_at = ? WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, now, p.UserID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE reset_codes SET used_at = ? WHERE user_id = ? AND used_at IS NULL`, now, p.UserID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, id := range ended {
		s.conns.CloseSession(id)
	}
	return nil
}

// ChangeEmailStart checks p's password and the new address (free, different) and emails a 6-digit code to it (the
// sign-up code rules; within the minute nothing new is sent and the timers of the code already out are returned).
func (s *Service) ChangeEmailStart(p Principal, ip, email, password string) (codeSent, error) {
	if err := s.checkIP(ip); err != nil {
		return codeSent{}, err
	}
	email, err := normalizeEmail(email)
	if err != nil {
		return codeSent{}, err
	}
	if email == strings.ToLower(p.Email) {
		return codeSent{}, &FieldError{Field: "email"}
	}
	if err := s.confirmPassword(p.UserID, ip, password); err != nil {
		return codeSent{}, err
	}
	var taken bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE email = ?)`, email).Scan(&taken); err != nil {
		return codeSent{}, err
	}
	if taken {
		return codeSent{}, ErrEmailTaken
	}
	return s.sendCode(p.UserID, PurposeEmailChange, email)
}

// ChangeEmailVerify checks the email-change code and moves p's account to the new address (verified). Wrong codes count
// as in VerifyEmail; an address taken meanwhile answers ErrEmailTaken.
func (s *Service) ChangeEmailVerify(p Principal, ip, code string) (Principal, error) {
	if ok, wait := s.codeIPLimit.check(ip); !ok {
		return Principal{}, &LockedError{RetryAfter: wait}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Principal{}, err
	}
	defer tx.Rollback()
	id, email, err := s.checkCode(tx, p.UserID, PurposeEmailChange, code)
	var wrong *CodeWrongError
	if errors.As(err, &wrong) {
		tx.Rollback()
		s.codeIPLimit.fail(ip)
		return Principal{}, s.codeFailed(id)
	}
	if err != nil {
		return Principal{}, err
	}
	now := s.nowMs()
	_, err = tx.Exec(`UPDATE users SET email = ?, email_verified_at = ? WHERE id = ?`, email, now, p.UserID)
	if isUnique(err) {
		return Principal{}, ErrEmailTaken
	}
	if err != nil {
		return Principal{}, err
	}
	if _, err := tx.Exec(`UPDATE email_codes SET used_at = ? WHERE id = ?`, now, id); err != nil {
		return Principal{}, err
	}
	if err := tx.Commit(); err != nil {
		return Principal{}, err
	}
	p.Email = email
	return p, nil
}

package accounts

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

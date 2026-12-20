package accounts

import (
	"database/sql"
	"errors"
	"time"
)

const ResetTTL = 24 * time.Hour

// ErrUserUnverified: a staff reset code for an account whose email is not verified (the code goes to the staff member,
// not the mailbox, so it would prove no ownership).
var ErrUserUnverified = errors.New("user_unverified")

// NewReset is returned once, when an admin issues a password reset.
type NewReset struct {
	Code      string `json:"code"`
	Path      string `json:"path"`
	ExpiresAt int64  `json:"expires_at"`
}

// CreateReset issues a one-time password reset code for userID; ErrUserUnverified for an account whose email is not
// verified.
func (s *Service) CreateReset(adminID, userID int64) (NewReset, error) {
	var verified, unproven sql.NullInt64
	err := s.db.QueryRow(`SELECT email_verified_at, email_unproven_at FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&verified, &unproven)
	if errors.Is(err, sql.ErrNoRows) {
		return NewReset{}, ErrNotFound
	}
	if err != nil {
		return NewReset{}, err
	}
	if !verified.Valid && !unproven.Valid && s.EmailEnabled() { // off, or unproven (made while off): the account is its holder's, a classic pending sign-up is not
		return NewReset{}, ErrUserUnverified
	}
	code := newShortCode()
	now := s.nowMs()
	exp := now + ResetTTL.Milliseconds()
	tx, err := s.db.Begin()
	if err != nil {
		return NewReset{}, err
	}
	defer tx.Rollback()
	// A new code supersedes the user's earlier unused ones.
	if _, err := tx.Exec(`UPDATE reset_codes SET used_at = ? WHERE user_id = ? AND used_at IS NULL`, now, userID); err != nil {
		return NewReset{}, err
	}
	if _, err := tx.Exec(`INSERT INTO reset_codes (user_id, code_hash, hint, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		userID, hashSecret(code), hint(code), adminID, now, exp); err != nil {
		return NewReset{}, err
	}
	if err := tx.Commit(); err != nil {
		return NewReset{}, err
	}
	return NewReset{Code: code, Path: "/app/reset?code=" + code, ExpiresAt: exp}, nil
}

// resetByCode finds a reset code; usable = not used, not expired, and the user enabled with a verified email (a staff
// code proves no ownership of the mailbox, so it never verifies or takes over a pending account).
func (s *Service) resetByCode(q querier, code string) (id, userID int64, email string, usable bool, err error) {
	var exp int64
	var used, disabled, verified, unproven sql.NullInt64
	err = q.QueryRow(`SELECT r.id, r.user_id, u.email, r.expires_at, r.used_at, u.disabled_at, u.email_verified_at, u.email_unproven_at FROM reset_codes r
		JOIN users u ON u.id = r.user_id WHERE r.code_hash = ? AND u.deleted_at IS NULL`, hashSecret(normalizeCode(code))).
		Scan(&id, &userID, &email, &exp, &used, &disabled, &verified, &unproven)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, "", false, nil
	}
	if err != nil {
		return 0, 0, "", false, err
	}
	return id, userID, email, !used.Valid && !disabled.Valid && (verified.Valid || unproven.Valid || !s.EmailEnabled()) && s.nowMs() < exp, nil
}

// CheckReset returns the email a usable reset code belongs to (for the "New password" page).
// Unusable codes count as failures for ip.
func (s *Service) CheckReset(ip, code string) (string, bool, error) {
	if err := s.checkIP(ip); err != nil {
		return "", false, err
	}
	_, _, email, ok, err := s.resetByCode(s.db, code)
	if err != nil {
		return "", false, err
	}
	if !ok {
		s.ipLimit.fail(ipKey(ip))
		return "", false, nil
	}
	return email, true, nil
}

// ResetPassword is ResetPasswordFrom without a user agent (tests).
func (s *Service) ResetPassword(ip, code, password string) (Principal, string, error) {
	return s.ResetPasswordFrom(ClientInfo{IP: ip}, code, password)
}

// ResetPasswordFrom sets a new password from a reset code, voids the account's open emailed links, ends the user's
// sessions, closes their sockets and starts a new session.
func (s *Service) ResetPasswordFrom(c ClientInfo, code, password string) (Principal, string, error) {
	ip := c.IP
	if err := s.checkIP(ip); err != nil {
		return Principal{}, "", err
	}
	if err := checkPassword(password); err != nil {
		return Principal{}, "", err
	}
	// Check the code before the expensive hash, so junk codes cost nothing; re-checked in the tx.
	if _, _, _, ok, err := s.resetByCode(s.db, code); err != nil {
		return Principal{}, "", err
	} else if !ok {
		s.ipLimit.fail(ipKey(ip))
		return Principal{}, "", ErrResetInvalid
	}
	hash, err := hashPassword(password)
	if err != nil {
		return Principal{}, "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Principal{}, "", err
	}
	defer tx.Rollback()
	rid, uid, _, ok, err := s.resetByCode(tx, code)
	if err != nil {
		return Principal{}, "", err
	}
	if !ok {
		s.ipLimit.fail(ipKey(ip))
		return Principal{}, "", ErrResetInvalid
	}
	var p Principal
	var onboarded, disabled, verified sql.NullInt64
	if err := tx.QueryRow(`SELECT id, email, role, onboarded_at, disabled_at, email_verified_at FROM users WHERE id = ?`, uid).
		Scan(&p.UserID, &p.Email, &p.Role, &onboarded, &disabled, &verified); err != nil {
		return Principal{}, "", err
	}
	if disabled.Valid {
		return Principal{}, "", ErrDisabled
	}
	now := s.nowMs()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE users SET password_hash = ? WHERE id = ?`, []any{hash, uid}},
		{`UPDATE reset_codes SET used_at = ? WHERE id = ?`, []any{now, rid}},
		{`UPDATE reset_links SET expires_at = ? WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, []any{now, uid, now}},
		{`DELETE FROM sessions WHERE user_id = ?`, []any{uid}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return Principal{}, "", err
		}
	}
	// An unverified account (a squatted address rescued by staff while email is off) may hold the old holder's codes,
	// Telegram link, bot logins and proxies: they all go. A verified account keeps them.
	var pu purged
	if !verified.Valid {
		var err error
		if pu, err = s.purgeAccess(tx, uid, now, purgeOpts{secrets: true}); err != nil {
			return Principal{}, "", err
		}
	}
	token, sid, err := s.createSession(tx, uid, c)
	if err != nil {
		return Principal{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return Principal{}, "", err
	}
	if !verified.Valid {
		s.closePurged(pu, true)
	}
	s.conns.CloseUser(uid) // the new session has no sockets yet; extension sockets reconnect with a ticket
	p.SessionID = sid
	p.Onboarded = onboarded.Valid
	if err := s.fillAccess(&p); err != nil {
		return Principal{}, "", err
	}
	return p, token, nil
}

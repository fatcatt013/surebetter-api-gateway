package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// Emailed password-reset links (Forgot password). Staff-issued reset codes (resets.go, XXXX-XXXX-XXXX, 24 h, shown to
// the staff member) are separate and unchanged; the same page and endpoints take both, told apart by shape.
const (
	ResetLinkTTL      = 60 * time.Minute
	resetLinksPerHour = 5
)

// linkToken lower-cases and trims code and reports whether it is an emailed reset token (64 hex), not a staff code.
func linkToken(code string) (string, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	if len(code) != 64 {
		return code, false
	}
	for i := 0; i < len(code); i++ {
		if c := code[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return code, false
		}
	}
	return code, true
}

// Forgot emails a reset link to an enabled account with a verified or an unproven email (made while email was off) and answers the same for every email: the seconds until
// the page may offer Resend. It answers before the email is even looked up (the lookup, the link and the mail run in
// the background), so a known and an unknown email take the same time. At most one link a minute and 5 an hour per
// account; 10 requests per IP an hour.
func (s *Service) Forgot(ip, email string) (time.Duration, error) {
	if !s.EmailEnabled() {
		return 0, ErrEmailOff
	}
	if ok, wait := s.forgotIPLimit.take(ipKey(ip)); !ok {
		return 0, &LockedError{RetryAfter: wait}
	}
	email, err := normalizeEmail(email)
	if err != nil {
		return codeCooldown, nil
	}
	s.background(func() {
		if err := s.sendResetLink(ip, email); err != nil {
			log.Error().Err(err).Msg("accounts: forgot-password link failed")
		}
	})
	return codeCooldown, nil
}

// sendResetLink makes and mails a link for email when its account may get one; the account and its limits are read in
// the transaction that writes the link, so parallel requests make one link.
func (s *Service) sendResetLink(ip, email string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var uid int64
	err = tx.QueryRow(`SELECT id FROM users WHERE email = ? AND deleted_at IS NULL AND disabled_at IS NULL
		AND (email_verified_at IS NOT NULL OR email_unproven_at IS NOT NULL)`, email).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.nowMs()
	var last sql.NullInt64
	var inHour int
	if err := tx.QueryRow(`SELECT (SELECT MAX(created_at) FROM reset_links WHERE user_id = ?),
			(SELECT COUNT(*) FROM reset_links WHERE user_id = ? AND created_at > ?)`, uid, uid, now-time.Hour.Milliseconds()).
		Scan(&last, &inHour); err != nil {
		return err
	}
	if last.Valid && now-last.Int64 < codeCooldown.Milliseconds() || inHour >= resetLinksPerHour {
		return nil
	}
	token := newSessionToken()
	if _, err := tx.Exec(`UPDATE reset_links SET expires_at = ? WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, now, uid, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO reset_links (user_id, token_hash, ip, created_at, expires_at, email) VALUES (?, ?, ?, ?, ?, ?)`,
		uid, hashSecret(token), maskIP(ip), now, now+ResetLinkTTL.Milliseconds(), email); err != nil {
		return err
	}
	if _, err := s.queueMail(tx, Mail{Kind: MailResetLink, To: email, UserID: uid, Data: map[string]string{
		"link": s.appURL + "/app/reset?code=" + token, "minutes": fmt.Sprint(int(ResetLinkTTL.Minutes()))}}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.wakeMailer()
	return nil
}

// resetLink finds an emailed link: its id and account, or ErrResetInvalid (unknown; account disabled or deleted; mailed
// to an address that is no longer the account's), ErrResetUsed or ErrResetExpired. email is the account's address, set
// only for a usable link.
func (s *Service) resetLink(q querier, token string) (id, userID int64, email string, err error) {
	var exp int64
	var used, disabled, deleted sql.NullInt64
	var sentTo sql.NullString
	var current string
	err = q.QueryRow(`SELECT r.id, r.user_id, u.email, r.email, r.expires_at, r.used_at, u.disabled_at, u.deleted_at FROM reset_links r
		JOIN users u ON u.id = r.user_id WHERE r.token_hash = ?`, hashSecret(token)).
		Scan(&id, &userID, &current, &sentTo, &exp, &used, &disabled, &deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, 0, "", ErrResetInvalid
	case err != nil:
		return 0, 0, "", err
	case disabled.Valid || deleted.Valid || !sentTo.Valid || sentTo.String != current:
		return 0, 0, "", ErrResetInvalid
	case used.Valid:
		return id, userID, "", ErrResetUsed
	case s.nowMs() >= exp:
		return id, userID, "", ErrResetExpired
	}
	return id, userID, current, nil
}

// ResetCheck is POST /api/auth/reset/check for an emailed link.
type ResetCheck struct {
	Valid  bool   `json:"valid"`
	Reason string `json:"reason,omitempty"` // expired, used, unknown
	Email  string `json:"email,omitempty"`  // only for a valid link
}

// CheckResetLink reports whether an emailed link can set a password. Unknown tokens count as failures for ip.
func (s *Service) CheckResetLink(ip, token string) (ResetCheck, error) {
	if err := s.checkIP(ip); err != nil {
		return ResetCheck{}, err
	}
	_, _, email, err := s.resetLink(s.db, token)
	switch {
	case err == nil:
		return ResetCheck{Valid: true, Email: email}, nil
	case errors.Is(err, ErrResetUsed):
		return ResetCheck{Reason: "used"}, nil
	case errors.Is(err, ErrResetExpired):
		return ResetCheck{Reason: "expired"}, nil
	case errors.Is(err, ErrResetInvalid):
		s.ipLimit.fail(ipKey(ip))
		return ResetCheck{Reason: "unknown"}, nil
	}
	return ResetCheck{}, err
}

// ResetWithLink sets a new password from an emailed link: the link is used, the account's other links and staff codes
// are void, every session ends and its sockets close (spec), and the requester is signed in.
func (s *Service) ResetWithLink(c ClientInfo, token, password string) (Principal, string, error) {
	if err := s.checkIP(c.IP); err != nil {
		return Principal{}, "", err
	}
	if err := checkPassword(password); err != nil {
		return Principal{}, "", err
	}
	if _, _, _, err := s.resetLink(s.db, token); err != nil { // before the expensive hash; re-checked in the tx
		if errors.Is(err, ErrResetInvalid) {
			s.ipLimit.fail(ipKey(c.IP))
		}
		return Principal{}, "", err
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
	rid, uid, _, err := s.resetLink(tx, token)
	if err != nil {
		return Principal{}, "", err
	}
	var p Principal
	var onboarded, unproven sql.NullInt64
	if err := tx.QueryRow(`SELECT id, email, role, onboarded_at, email_unproven_at FROM users WHERE id = ?`, uid).
		Scan(&p.UserID, &p.Email, &p.Role, &onboarded, &unproven); err != nil {
		return Principal{}, "", err
	}
	now := s.nowMs()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE users SET password_hash = ?, email_verified_at = COALESCE(email_verified_at, ?), email_unproven_at = NULL WHERE id = ?`,
			[]any{hash, now, uid}}, // the link reached the mailbox: a proof
		{`UPDATE reset_links SET used_at = ? WHERE id = ?`, []any{now, rid}},
		{`UPDATE reset_links SET expires_at = ? WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, []any{now, uid, now}},
		{`UPDATE reset_codes SET used_at = ? WHERE user_id = ? AND used_at IS NULL`, []any{now, uid}},
		{`DELETE FROM sessions WHERE user_id = ?`, []any{uid}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return Principal{}, "", err
		}
	}
	// An unproven account may be held by whoever signed up with the address: everything the old holder set up goes
	// (codes, Telegram link, ws tickets, bot logins, proxies, recordings); the sessions went above.
	var pu purged
	if unproven.Valid {
		var err error
		if pu, err = s.purgeAccess(tx, uid, now, purgeOpts{secrets: true}); err != nil {
			return Principal{}, "", err
		}
	}
	tok, sid, err := s.createSession(tx, uid, c)
	if err != nil {
		return Principal{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return Principal{}, "", err
	}
	if unproven.Valid {
		s.closePurged(pu, true)
	}
	s.conns.CloseUser(uid)
	p.SessionID, p.Onboarded = sid, onboarded.Valid
	if err := s.fillAccess(&p); err != nil {
		return Principal{}, "", err
	}
	return p, tok, nil
}

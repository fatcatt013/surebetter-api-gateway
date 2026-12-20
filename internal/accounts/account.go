package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The customer's own account (Phase 3a): password, email, deletion. Self-actions write no audit row (the spec audits
// staff actions); an account deletion is on the subscription timeline.

// confirmPassword checks userID's current password. A wrong one counts as a failure for ip's lock key (the login IP
// limit) and for the account (pwLimit: 10 wrong in an hour lock its password checks for 15 min, from any IP, so a stolen
// session cannot guess the password by rotating addresses); the account's attempt is counted before the hash, so
// parallel guesses cannot pass the limit, and taken back when the password was right.
func (s *Service) confirmPassword(userID int64, ip, password string) error {
	key := strconv.FormatInt(userID, 10)
	ok, wait, refund := s.pwLimit.takeRefundable(key)
	if !ok {
		return &LockedError{RetryAfter: wait}
	}
	var hash string
	if err := s.db.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&hash); err != nil {
		refund()
		return err
	}
	if !verifyPassword(password, hash) {
		s.ipLimit.fail(ipKey(ip))
		return ErrWrongPassword
	}
	refund()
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
// sign-up code rules; within the minute nothing new is sent and the timers of the code already out are returned, or
// TooSoonError when that code went to another address). An address held only by a pending sign-up counts as free.
// email_taken answers count per account and per IP (10 an hour, then 429 locked for an hour).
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
	keys := []string{"u:" + strconv.FormatInt(p.UserID, 10), "ip:" + ipKey(ip)}
	for _, k := range keys {
		if ok, wait := s.takenLimit.check(k); !ok {
			return codeSent{}, &LockedError{RetryAfter: wait}
		}
	}
	// A classic pending sign-up (unverified, enabled, not unproven) does not hold its address: whoever proves the
	// mailbox gets it (verify). An unproven account (made while email was off) and an email-bound invite do hold it.
	var taken bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE email = ?
		AND (email_verified_at IS NOT NULL OR email_unproven_at IS NOT NULL OR disabled_at IS NOT NULL OR deleted_at IS NOT NULL))`, email).Scan(&taken); err != nil {
		return codeSent{}, err
	}
	if !taken {
		if taken, err = s.emailReserved(s.db, email, 0); err != nil {
			return codeSent{}, err
		}
	}
	if taken {
		for _, k := range keys {
			s.takenLimit.fail(k)
		}
		return codeSent{}, ErrEmailTaken
	}
	return s.sendCode(p.UserID, PurposeEmailChange, email)
}

// releasePendingEmail frees email for userID's email change: an unverified, enabled sign-up holding it is released in
// q (soft-deleted under a placeholder, like a deleted account: many tables reference users, so the row stays), its open
// codes and staff reset codes void. A verified or disabled holder is left alone (the UPDATE then fails UNIQUE).
func (s *Service) releasePendingEmail(q txExec, userID int64, email string, now int64) (purged, error) {
	var id int64
	err := q.QueryRow(`SELECT id FROM users WHERE email = ? AND id <> ? AND deleted_at IS NULL AND email_verified_at IS NULL
		AND email_unproven_at IS NULL AND disabled_at IS NULL`, email, userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return purged{}, nil
	}
	if err != nil {
		return purged{}, err
	}
	if err := s.endCurrentSubscription(q, id, "Sign-up released"); err != nil { // staff may have given it Free time
		return purged{}, err
	}
	pu, err := s.purgeAccess(q, id, now, purgeOpts{secrets: true})
	if err != nil {
		return purged{}, err
	}
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE users SET deleted_at = ?, deleted_email = email, email = ?, password_hash = '!', signup_plan = NULL WHERE id = ?`,
			[]any{now, deletedPlaceholder(id), id}},
		{`UPDATE email_codes SET superseded_at = ? WHERE user_id = ? AND used_at IS NULL AND superseded_at IS NULL`, []any{now, id}},
		{`UPDATE reset_codes SET used_at = ? WHERE user_id = ? AND used_at IS NULL`, []any{now, id}},
	} {
		if _, err := q.Exec(st.sql, st.args...); err != nil {
			return purged{}, err
		}
	}
	return pu, nil
}

// ChangeEmailNow is the change of email while the provider is off: the same checks and limits as ChangeEmailStart (the
// password and its lock, invalid or unchanged address, email_taken counted per account and IP; here any other account
// holds its address, a pending sign-up too, since no mailbox proof can free it), a minute between changes and 5 an hour
// in place of the code cooldowns. The account then has the new address at once, unverified; open reset links for the
// old address are void. Like the verify step, it writes no audit row.
func (s *Service) ChangeEmailNow(p Principal, ip, email, password string) (Principal, error) {
	if err := s.checkIP(ip); err != nil {
		return Principal{}, err
	}
	email, err := normalizeEmail(email)
	if err != nil {
		return Principal{}, err
	}
	if email == strings.ToLower(p.Email) {
		return Principal{}, &FieldError{Field: "email"}
	}
	if err := s.confirmPassword(p.UserID, ip, password); err != nil {
		return Principal{}, err
	}
	keys := []string{"u:" + strconv.FormatInt(p.UserID, 10), "ip:" + ipKey(ip)}
	for _, k := range keys {
		if ok, wait := s.takenLimit.check(k); !ok {
			return Principal{}, &LockedError{RetryAfter: wait}
		}
	}
	var taken bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE email = ? AND id <> ?)`, email, p.UserID).Scan(&taken); err != nil {
		return Principal{}, err
	}
	if !taken {
		if taken, err = s.emailReserved(s.db, email, 0); err != nil {
			return Principal{}, err
		}
	}
	if taken {
		for _, k := range keys {
			s.takenLimit.fail(k)
		}
		return Principal{}, ErrEmailTaken
	}
	uk := strconv.FormatInt(p.UserID, 10)
	if ok, wait := s.emailChangeCooldown.take(uk); !ok {
		return Principal{}, &TooSoonError{RetryAfter: wait}
	}
	if ok, wait := s.emailChangeHourly.take(uk); !ok {
		return Principal{}, &TooSoonError{RetryAfter: wait}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Principal{}, err
	}
	defer tx.Rollback()
	now := s.nowMs()
	_, err = tx.Exec(`UPDATE users SET email = ?, email_verified_at = NULL, email_unproven_at = ? WHERE id = ?`, email, now, p.UserID)
	if isUnique(err) {
		return Principal{}, ErrEmailTaken
	}
	if err != nil {
		return Principal{}, err
	}
	if _, err := tx.Exec(`UPDATE email_codes SET superseded_at = ? WHERE user_id = ? AND used_at IS NULL AND superseded_at IS NULL`, now, p.UserID); err != nil {
		return Principal{}, err
	}
	if _, err := tx.Exec(`UPDATE reset_links SET expires_at = ? WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, now, p.UserID, now); err != nil {
		return Principal{}, err
	}
	if err := tx.Commit(); err != nil {
		return Principal{}, err
	}
	p.Email = email
	return p, nil
}

// ChangeEmailVerify checks the email-change code and moves p's account to the new address (verified), releasing a
// pending sign-up that holds it and voiding open reset links. Attempts count
// as in VerifyEmail (each request on ip, each comparison on the code); an address taken meanwhile answers ErrEmailTaken.
func (s *Service) ChangeEmailVerify(p Principal, ip, code string) (Principal, error) {
	if !s.EmailEnabled() {
		return Principal{}, ErrEmailOff
	}
	if ok, wait := s.codeIPLimit.take(ipKey(ip)); !ok {
		return Principal{}, &LockedError{RetryAfter: wait}
	}
	try, err := s.tryCode(p.UserID, PurposeEmailChange, code)
	if err != nil {
		return Principal{}, err
	}
	if !try.right {
		return Principal{}, try.wrong()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Principal{}, err
	}
	defer tx.Rollback()
	now := s.nowMs()
	released, err := s.releasePendingEmail(tx, p.UserID, try.email, now)
	if err != nil {
		return Principal{}, err
	}
	_, err = tx.Exec(`UPDATE users SET email = ?, email_verified_at = ?, email_unproven_at = NULL WHERE id = ?`, try.email, now, p.UserID)
	if isUnique(err) {
		return Principal{}, ErrEmailTaken
	}
	if err != nil {
		return Principal{}, err
	}
	if err := useCode(tx, try.id, now); err != nil {
		return Principal{}, err
	}
	// Links mailed to the old address are void (as after a password change): the old mailbox no longer resets it.
	if _, err := tx.Exec(`UPDATE reset_links SET expires_at = ? WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, now, p.UserID, now); err != nil {
		return Principal{}, err
	}
	if err := tx.Commit(); err != nil {
		return Principal{}, err
	}
	if released.userID != 0 {
		s.closePurged(released, true)
	}
	p.Email = try.email
	return p, nil
}

// deletedPlaceholder is the email a deleted (or released) account's row gets: the .invalid TLD, which normalizeEmail
// refuses, and a random part, so it never collides with another row.
func deletedPlaceholder(uid int64) string {
	return fmt.Sprintf("deleted-%d-%s@deleted.invalid", uid, newSessionToken()[:12])
}

// DeleteAccount soft-deletes p's account after checking its password: the email is freed (kept in deleted_email), the
// password and staff role are cleared, a Free subscription ends (cancelled, "Account deleted"), sessions end, extension
// and bot codes are revoked, bot logins, proxies, recordings and the Telegram link are deleted, open codes and links are
// void, and its sockets close. A staff member's deletion writes a user.deleted audit row (actor = self). Kept: the bot
// ledger and orders, the audit log, Terms acceptances, customer notes, deleted_email. Refused: the last enabled Owner
// (ErrLastOwner), a waiting or running bot order or an unchecked outcome_unknown one (ErrBotOrdersOpen), a subscription
// whose effective state is paid (trialing, active, cancels, past due: ErrPaidSubscription; Phase 4 cancels it at the
// payment provider first).
func (s *Service) DeleteAccount(p Principal, ip, password string) error {
	if err := s.checkIP(ip); err != nil {
		return err
	}
	if err := s.confirmPassword(p.UserID, ip, password); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	uid := p.UserID
	var staffRole sql.NullString
	var email string
	err = tx.QueryRow(`SELECT staff_role, email FROM users WHERE id = ? AND deleted_at IS NULL`, uid).Scan(&staffRole, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if staffRole.String == StaffOwner {
		others, err := enabledOwnersExcept(tx, uid)
		if err != nil {
			return err
		}
		if others == 0 {
			return ErrLastOwner
		}
	}
	var open bool
	// An unchecked outcome_unknown order still has work at the agent (late proof, late cashout).
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM bot_orders WHERE user_id = ?
		AND (state IN ('waiting', 'running') OR state = 'outcome_unknown' AND checked_at = 0))`, uid).Scan(&open); err != nil {
		return err
	}
	if open {
		return ErrBotOrdersOpen
	}
	cur, ok, err := s.currentSub(tx, uid)
	if err != nil {
		return err
	}
	now := s.nowMs()
	if ok {
		// A paid plan no longer blocks (Decision 25): access ends now, no refund (withdraw first), the FAPI template
		// is suspended and its open invoice cancelled by tasks.
		if sub, perr := currentPaid(tx, uid); perr == nil {
			if err := s.queueStopTasks(tx, sub, "Account deleted"); err != nil {
				return err
			}
		}
		if err := s.endSubscription(tx, cur.id, uid, StateCancelled, 0, "Account deleted"); err != nil {
			return err
		}
	}
	if err := s.closeCheckouts(tx, uid, "Account deleted"); err != nil { // review 2, I6
		return err
	}
	if staffRole.Valid { // staff deletions are audited (actor = self), with the deletion
		if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorStaff, ActorID: uid, ActorEmail: email, Action: "user.deleted",
			TargetKind: "user", TargetID: uid, TargetLabel: email, Detail: "Own account deleted", IP: maskIP(ip)}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE users SET deleted_at = ?, deleted_email = email, email = ?, password_hash = '!', staff_role = NULL,
		role = ? WHERE id = ?`, now, deletedPlaceholder(uid), RoleUser, uid); err != nil {
		return err
	}
	pu, err := s.purgeAccess(tx, uid, now, purgeOpts{secrets: true})
	if err != nil {
		return err
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE email_codes SET superseded_at = ? WHERE user_id = ? AND used_at IS NULL AND superseded_at IS NULL`, []any{now, uid}},
		{`UPDATE reset_links SET expires_at = ? WHERE user_id = ? AND used_at IS NULL AND expires_at > ?`, []any{now, uid, now}},
		{`UPDATE reset_codes SET used_at = ? WHERE user_id = ? AND used_at IS NULL`, []any{now, uid}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.closePurged(pu, true)
	return nil
}

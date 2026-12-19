package accounts

import (
	"database/sql"
	"errors"
	"net/http"
)

// Signed-in email verification (only with the provider on): an account made while email was off, or any signed-in
// unverified one, proves its mailbox with a 6-digit sign-up code sent to its current address.

// VerifySent is POST /api/me/verify/send's answer.
type VerifySent struct {
	Email       string `json:"email"`
	ResendAfter int    `json:"resend_after"`
	ExpiresIn   int    `json:"expires_in"`
}

// verifyTarget reads p's address and checks it may be verified: ErrAlreadyVerified for a verified account.
func (s *Service) verifyTarget(userID int64) (string, error) {
	var email string
	var verified, disabled sql.NullInt64
	err := s.db.QueryRow(`SELECT email, email_verified_at, disabled_at FROM users WHERE id = ? AND deleted_at IS NULL`, userID).
		Scan(&email, &verified, &disabled)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", ErrNotFound
	case err != nil:
		return "", err
	case verified.Valid:
		return "", ErrAlreadyVerified
	case disabled.Valid:
		return "", ErrDisabled
	}
	return email, nil
}

// SendVerifyCode mails p's account (unverified, signed in) a sign-up code at its current address: 15 minutes, 5
// attempts, a new one at most every 60 s (TooSoonError with the time left) and 5 an hour. ErrEmailOff while the
// provider is off, ErrAlreadyVerified for a verified account.
func (s *Service) SendVerifyCode(p Principal) (VerifySent, error) {
	if !s.EmailEnabled() {
		return VerifySent{}, ErrEmailOff
	}
	email, err := s.verifyTarget(p.UserID)
	if err != nil {
		return VerifySent{}, err
	}
	sent, err := s.sendCode(p.UserID, PurposeSignup, email)
	if err != nil {
		return VerifySent{}, err
	}
	if !sent.Sent { // a code went out less than a minute ago
		return VerifySent{}, &TooSoonError{RetryAfter: sent.ResendAfter}
	}
	return VerifySent{Email: email, ResendAfter: secs(sent.ResendAfter), ExpiresIn: secs(sent.ExpiresIn)}, nil
}

// VerifyMe checks the code sent by SendVerifyCode (the same attempt rules as the sign-up verify: the request counts on
// ip, 20 in 15 min; each comparison spends one of the code's 5 attempts, counted atomically before the comparison).
// A right code marks the email verified and no longer unproven, ends every OTHER session of the account (the caller's
// stays), revokes all its extension and bot codes, voids its ws tickets and Telegram link and closes those sockets.
func (s *Service) VerifyMe(p Principal, ip, code string) (Principal, error) {
	if !s.EmailEnabled() {
		return p, ErrEmailOff
	}
	if ok, wait := s.codeIPLimit.take(ipKey(ip)); !ok {
		return p, &LockedError{RetryAfter: wait}
	}
	email, err := s.verifyTarget(p.UserID)
	if err != nil {
		return p, err
	}
	try, err := s.tryCode(p.UserID, PurposeSignup, code)
	if err != nil {
		return p, err
	}
	if !try.right {
		return p, try.wrong()
	}
	if try.email != email { // the code went to an address the account no longer has
		return p, ErrCodeInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	now := s.nowMs()
	if err := useCode(tx, try.id, now); err != nil {
		return p, err
	}
	res, err := tx.Exec(`UPDATE users SET email_verified_at = ?, email_unproven_at = NULL WHERE id = ? AND email = ?
		AND email_verified_at IS NULL AND disabled_at IS NULL AND deleted_at IS NULL`, now, p.UserID, email)
	if err != nil {
		return p, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return p, err
	} else if n != 1 {
		return p, ErrCodeInvalid
	}
	pu, err := s.purgeAccess(tx, p.UserID, now, purgeOpts{exceptSession: p.SessionID})
	if err != nil {
		return p, err
	}
	if err := tx.Commit(); err != nil {
		return p, err
	}
	s.closePurged(pu, false)
	return p, nil
}

func (s *Service) handleVerifySend(w http.ResponseWriter, r *http.Request) {
	out, err := s.SendVerifyCode(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) handleVerifyMe(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if !decodeJSON(w, r, &in, smallBody) {
		return
	}
	p, err := s.VerifyMe(principal(r), clientIP(r), in.Code)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	s.writeMe(w, http.StatusOK, p)
}

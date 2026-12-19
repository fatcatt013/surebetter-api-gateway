package accounts

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"
)

// 6-digit email codes (sign-up, email change): 15 minutes, 5 attempts, a new one at most every 60 s and 5 an hour per
// account and purpose; a new code supersedes the open one. Stored as sha256(salt:code).
const (
	PurposeSignup      = "signup"
	PurposeEmailChange = "email_change"

	codeTTL      = 15 * time.Minute
	codeAttempts = 5
	codeCooldown = 60 * time.Second
	codesPerHour = 5
)

var (
	ErrCodeExpired     = errors.New("code_expired")
	ErrCodeLocked      = errors.New("code_locked")  // 5 wrong attempts: a new code is needed
	ErrCodeInvalid     = errors.New("code_invalid") // no open code (none sent, or already used)
	ErrAlreadyVerified = errors.New("already_verified")
)

// CodeWrongError is a wrong code with attempts left.
type CodeWrongError struct{ AttemptsLeft int }

func (e *CodeWrongError) Error() string { return "code_wrong" }

// TooSoonError: no new code or link may be sent yet.
type TooSoonError struct{ RetryAfter time.Duration }

func (e *TooSoonError) Error() string { return "too_soon" }

// UnverifiedError: the right password for an account whose email is not verified yet; a code was sent unless one was
// sent less than a minute ago.
type UnverifiedError struct {
	Email       string
	ResendAfter time.Duration
}

func (e *UnverifiedError) Error() string { return "email_unverified" }

// codeSent is what issueCode did: Sent false = the cooldown was running and nothing was sent; the durations are then
// those of the code already out.
type codeSent struct {
	Sent        bool
	ResendAfter time.Duration
	ExpiresIn   time.Duration
}

func newEmailCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return fmt.Sprintf("%06d", n.Int64())
}

func msDur(d int64) time.Duration { return time.Duration(d) * time.Millisecond }

// secs rounds d up to whole seconds (the API's retry_after, resend_after, expires_in).
func secs(d time.Duration) int { return int(math.Ceil(d.Seconds())) }

// issueCode sends userID a new code for purpose to email, inside q (a transaction: call s.wakeMailer after the commit
// when Sent). Within 60 s of the last code it sends nothing; past 5 codes in an hour it answers TooSoonError.
func (s *Service) issueCode(q querier, userID int64, purpose, email string) (codeSent, error) {
	now := s.nowMs()
	hourAgo := now - time.Hour.Milliseconds()
	var lastCreated, lastExpires, oldest sql.NullInt64
	var inHour int
	if err := q.QueryRow(`SELECT
			(SELECT created_at FROM email_codes WHERE user_id = ? AND purpose = ? ORDER BY id DESC LIMIT 1),
			(SELECT expires_at FROM email_codes WHERE user_id = ? AND purpose = ? ORDER BY id DESC LIMIT 1),
			(SELECT COUNT(*) FROM email_codes WHERE user_id = ? AND purpose = ? AND created_at > ?),
			(SELECT MIN(created_at) FROM email_codes WHERE user_id = ? AND purpose = ? AND created_at > ?)`,
		userID, purpose, userID, purpose, userID, purpose, hourAgo, userID, purpose, hourAgo).
		Scan(&lastCreated, &lastExpires, &inHour, &oldest); err != nil {
		return codeSent{}, err
	}
	if lastCreated.Valid && now-lastCreated.Int64 < codeCooldown.Milliseconds() {
		return codeSent{ResendAfter: msDur(lastCreated.Int64 + codeCooldown.Milliseconds() - now), ExpiresIn: msDur(max(lastExpires.Int64-now, 0))}, nil
	}
	if inHour >= codesPerHour {
		return codeSent{}, &TooSoonError{RetryAfter: msDur(oldest.Int64 + time.Hour.Milliseconds() - now)}
	}
	code, salt := newEmailCode(), newSessionToken()[:16]
	if _, err := q.Exec(`UPDATE email_codes SET superseded_at = ? WHERE user_id = ? AND purpose = ? AND used_at IS NULL
		AND superseded_at IS NULL`, now, userID, purpose); err != nil {
		return codeSent{}, err
	}
	if _, err := q.Exec(`INSERT INTO email_codes (user_id, purpose, email, code_hash, salt, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		userID, purpose, email, hashSecret(salt+":"+code), salt, now, now+codeTTL.Milliseconds()); err != nil {
		return codeSent{}, err
	}
	kind := MailSignupCode
	if purpose == PurposeEmailChange {
		kind = MailEmailChangeCode
	}
	if _, err := s.queueMail(q, Mail{Kind: kind, To: email, UserID: userID,
		Data: map[string]string{"code": code, "minutes": fmt.Sprint(int(codeTTL.Minutes()))}}); err != nil {
		return codeSent{}, err
	}
	return codeSent{Sent: true, ResendAfter: codeCooldown, ExpiresIn: codeTTL}, nil
}

// sendCode is issueCode in its own transaction.
func (s *Service) sendCode(userID int64, purpose, email string) (codeSent, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return codeSent{}, err
	}
	defer tx.Rollback()
	sent, err := s.issueCode(tx, userID, purpose, email)
	if err != nil {
		return codeSent{}, err
	}
	if err := tx.Commit(); err != nil {
		return codeSent{}, err
	}
	if sent.Sent {
		s.wakeMailer()
	}
	return sent, nil
}

// checkCode compares code with userID's open code for purpose (the newest, not used, not superseded) and returns its
// id and email. It writes nothing: on a CodeWrongError the caller ends its transaction and calls codeFailed(id).
func (s *Service) checkCode(q querier, userID int64, purpose, code string) (int64, string, error) {
	var id, expires int64
	var email, hash, salt string
	var attempts int
	err := q.QueryRow(`SELECT id, email, code_hash, salt, attempts, expires_at FROM email_codes
		WHERE user_id = ? AND purpose = ? AND used_at IS NULL AND superseded_at IS NULL ORDER BY id DESC LIMIT 1`, userID, purpose).
		Scan(&id, &email, &hash, &salt, &attempts, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", ErrCodeInvalid
	}
	if err != nil {
		return 0, "", err
	}
	switch {
	case attempts >= codeAttempts:
		return id, email, ErrCodeLocked
	case s.nowMs() >= expires:
		return id, email, ErrCodeExpired
	}
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if subtle.ConstantTimeCompare([]byte(hashSecret(salt+":"+code)), []byte(hash)) != 1 {
		return id, email, &CodeWrongError{AttemptsLeft: codeAttempts - attempts - 1}
	}
	return id, email, nil
}

// codeFailed counts a wrong attempt on code id (outside every transaction): CodeWrongError with the attempts left, or
// ErrCodeLocked after the fifth.
func (s *Service) codeFailed(id int64) error {
	var attempts int
	if err := s.db.QueryRow(`UPDATE email_codes SET attempts = attempts + 1 WHERE id = ? RETURNING attempts`, id).Scan(&attempts); err != nil {
		return err
	}
	if attempts >= codeAttempts {
		return ErrCodeLocked
	}
	return &CodeWrongError{AttemptsLeft: codeAttempts - attempts}
}

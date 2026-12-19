package accounts

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

var (
	ErrSignupsClosed    = errors.New("signups_closed")    // Settings → Sign-ups is Invite only
	ErrTermsUnpublished = errors.New("terms_unpublished") // no Terms version is published yet
)

// SignupInput is POST /api/auth/signup.
type SignupInput struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	Adult       bool   `json:"adult"`        // "I am 18+"
	AcceptTerms bool   `json:"accept_terms"` // the current Terms and Privacy policy
	Plan        string `json:"plan"`         // optional: the plan chosen on /plans
	Period      string `json:"period"`       // monthly (default), quarterly
}

// SignupPlan is the plan chosen before sign-up, kept until the account's first subscription (Phase 4 checkout).
type SignupPlan struct {
	Slug   string `json:"slug"`
	Period string `json:"period"`
}

// SignupResult is the sign-up answer: where the code went and its timers (seconds).
type SignupResult struct {
	Email       string      `json:"email"`
	ResendAfter int         `json:"resend_after"`
	ExpiresIn   int         `json:"expires_in"`
	Plan        *SignupPlan `json:"plan"`
}

// legalVersions are the current Terms and Privacy versions (0 = none published).
type legalVersions struct{ terms, privacy int64 }

func legalIDs(set AdminSettings) legalVersions {
	var l legalVersions
	for _, v := range set.TermsVersions {
		switch {
		case !v.Current:
		case v.Kind == "terms":
			l.terms = v.ID
		case v.Kind == "privacy":
			l.privacy = v.ID
		}
	}
	return l
}

// acceptLegal records userID's acceptance of l's versions now (a version already accepted keeps its first time).
func acceptLegal(q querier, userID int64, l legalVersions, now int64) error {
	for _, id := range []int64{l.terms, l.privacy} {
		if id == 0 {
			continue
		}
		if _, err := q.Exec(`INSERT OR IGNORE INTO terms_acceptances (user_id, version_id, accepted_at) VALUES (?, ?, ?)`, userID, id, now); err != nil {
			return err
		}
	}
	return nil
}

// signupPlan validates the plan chosen before sign-up: public, not archived, sold for period. nil when none was chosen.
func (s *Service) signupPlan(slug, period string) (*SignupPlan, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, nil
	}
	if period == "" {
		period = "monthly"
	}
	if period != "monthly" && period != "quarterly" {
		return nil, &FieldError{Field: "period"}
	}
	var ok bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM plans p JOIN plan_prices pp ON pp.plan_id = p.id AND pp.period = ?
		WHERE p.slug = ? AND p.visibility = 'public' AND p.archived_at IS NULL)`, period, slug).Scan(&ok); err != nil {
		return nil, err
	}
	if !ok {
		return nil, &FieldError{Field: "plan"}
	}
	return &SignupPlan{Slug: slug, Period: period}, nil
}

func (p *SignupPlan) stored() sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: p.Slug + ":" + p.Period, Valid: true}
}

// Signup creates an unverified account (no subscription: the paywall after the code) and emails it a 6-digit code.
// An unverified account with the email is taken over: new password, new chosen plan, a code unless one went out less
// than a minute ago. Only with Settings → Sign-ups Open and a published Terms version; 10 sign-ups per IP an hour.
func (s *Service) Signup(ip string, in SignupInput) (SignupResult, error) {
	set, err := s.Settings()
	if err != nil {
		return SignupResult{}, err
	}
	if set.SignupMode != "open" {
		return SignupResult{}, ErrSignupsClosed
	}
	if ok, wait := s.signupIPLimit.check(ip); !ok {
		return SignupResult{}, &LockedError{RetryAfter: wait}
	}
	email, err := normalizeEmail(in.Email)
	if err != nil {
		return SignupResult{}, err
	}
	if err := checkPassword(in.Password); err != nil {
		return SignupResult{}, err
	}
	if !in.Adult {
		return SignupResult{}, &FieldError{Field: "adult"}
	}
	if !in.AcceptTerms {
		return SignupResult{}, &FieldError{Field: "accept_terms"}
	}
	plan, err := s.signupPlan(in.Plan, in.Period)
	if err != nil {
		return SignupResult{}, err
	}
	legal := legalIDs(set)
	if legal.terms == 0 {
		return SignupResult{}, ErrTermsUnpublished
	}
	hash, err := hashPassword(in.Password)
	if err != nil {
		return SignupResult{}, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return SignupResult{}, err
	}
	defer tx.Rollback()
	now := s.nowMs()
	var uid int64
	var verified, disabled sql.NullInt64
	err = tx.QueryRow(`SELECT id, email_verified_at, disabled_at FROM users WHERE email = ? AND deleted_at IS NULL`, email).
		Scan(&uid, &verified, &disabled)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := tx.Exec(`INSERT INTO users (email, password_hash, role, created_at, signup_plan) VALUES (?, ?, ?, ?, ?)`,
			email, hash, RoleUser, now, plan.stored())
		if isUnique(err) {
			return SignupResult{}, ErrEmailTaken
		}
		if err != nil {
			return SignupResult{}, err
		}
		if uid, err = res.LastInsertId(); err != nil {
			return SignupResult{}, err
		}
	case err != nil:
		return SignupResult{}, err
	case verified.Valid || disabled.Valid:
		return SignupResult{}, ErrEmailTaken
	default:
		if _, err := tx.Exec(`UPDATE users SET password_hash = ?, signup_plan = ? WHERE id = ?`, hash, plan.stored(), uid); err != nil {
			return SignupResult{}, err
		}
	}
	if err := acceptLegal(tx, uid, legal, now); err != nil {
		return SignupResult{}, err
	}
	sent, err := s.issueCode(tx, uid, PurposeSignup, email)
	if err != nil {
		return SignupResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SignupResult{}, err
	}
	s.signupIPLimit.fail(ip) // counts sign-ups, not failures
	if sent.Sent {
		s.wakeMailer()
	}
	return SignupResult{Email: email, ResendAfter: secs(sent.ResendAfter), ExpiresIn: secs(sent.ExpiresIn), Plan: plan}, nil
}

// VerifyEmail checks a sign-up code and, when it is right, marks the email verified and signs the account in. Wrong
// codes count for the code (5) and for c.IP (20 in 15 min).
func (s *Service) VerifyEmail(c ClientInfo, email, code string) (Principal, string, error) {
	if ok, wait := s.codeIPLimit.check(c.IP); !ok {
		return Principal{}, "", &LockedError{RetryAfter: wait}
	}
	email = strings.ToLower(strings.TrimSpace(email))
	var p Principal
	var verified, disabled, onboarded sql.NullInt64
	err := s.db.QueryRow(`SELECT id, email, role, email_verified_at, disabled_at, onboarded_at FROM users
		WHERE email = ? AND deleted_at IS NULL`, email).Scan(&p.UserID, &p.Email, &p.Role, &verified, &disabled, &onboarded)
	if errors.Is(err, sql.ErrNoRows) {
		s.codeIPLimit.fail(c.IP)
		return Principal{}, "", ErrCodeInvalid
	}
	if err != nil {
		return Principal{}, "", err
	}
	if verified.Valid {
		return Principal{}, "", ErrAlreadyVerified
	}
	if disabled.Valid {
		return Principal{}, "", ErrDisabled
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Principal{}, "", err
	}
	defer tx.Rollback()
	id, _, err := s.checkCode(tx, p.UserID, PurposeSignup, code)
	var wrong *CodeWrongError
	if errors.As(err, &wrong) {
		tx.Rollback() // one connection: end the transaction before codeFailed writes
		s.codeIPLimit.fail(c.IP)
		return Principal{}, "", s.codeFailed(id)
	}
	if err != nil {
		return Principal{}, "", err
	}
	now := s.nowMs()
	if _, err := tx.Exec(`UPDATE email_codes SET used_at = ? WHERE id = ?`, now, id); err != nil {
		return Principal{}, "", err
	}
	if _, err := tx.Exec(`UPDATE users SET email_verified_at = ?, last_seen_at = ? WHERE id = ?`, now, now, p.UserID); err != nil {
		return Principal{}, "", err
	}
	token, sid, err := s.createSession(tx, p.UserID, c)
	if err != nil {
		return Principal{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return Principal{}, "", err
	}
	p.SessionID, p.Onboarded = sid, onboarded.Valid
	if err := s.fillAccess(&p); err != nil {
		return Principal{}, "", err
	}
	return p, token, nil
}

// ResendCode sends an unverified account a new sign-up code and returns when the next may be asked for. The answer is
// the same for an unknown, verified or disabled email (nothing is sent) and while the cooldown or the hourly cap runs
// (the time left).
func (s *Service) ResendCode(ip, email string) (time.Duration, error) {
	if ok, wait := s.codeIPLimit.check(ip); !ok {
		return 0, &LockedError{RetryAfter: wait}
	}
	email = strings.ToLower(strings.TrimSpace(email))
	var uid int64
	err := s.db.QueryRow(`SELECT id FROM users WHERE email = ? AND deleted_at IS NULL AND email_verified_at IS NULL
		AND disabled_at IS NULL`, email).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return codeCooldown, nil
	}
	if err != nil {
		return 0, err
	}
	sent, err := s.sendCode(uid, PurposeSignup, email)
	var soon *TooSoonError
	if errors.As(err, &soon) {
		return soon.RetryAfter, nil
	}
	if err != nil {
		return 0, err
	}
	return sent.ResendAfter, nil
}

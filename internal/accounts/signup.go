package accounts

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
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
	SignedIn    bool        `json:"-"` // email off: no code, the account is signed in (the handler answers signed_in and user)
	User        *MeView     `json:"-"`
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
// An unverified account with the email is taken over (new password, new chosen plan) only together with a new code to
// the mailbox: within a minute of the last code it changes nothing and answers TooSoonError, so a password is never
// replaced silently. Only with Settings → Sign-ups Open and a published Terms version. Every valid sign-up counts on
// the IP (10 an hour) before the email is looked up; a taken email (409) and a re-sign-up within the minute (429)
// answer before the expensive hash.
func (s *Service) Signup(ip string, in SignupInput) (SignupResult, error) {
	res, _, err := s.SignupFrom(ClientInfo{IP: ip}, in)
	return res, err
}

// SignupFrom is Signup for a caller that takes the session: with the email provider off (EMAIL_PROVIDER=off) it creates
// the account unverified, records Terms and Privacy, signs it in (the session token is returned, res.SignedIn and
// res.User set) and sends no code; an existing account with the email, verified or not, answers ErrEmailTaken (no
// takeover without a mailbox proof). Every other check and limit is the same.
func (s *Service) SignupFrom(c ClientInfo, in SignupInput) (SignupResult, string, error) {
	ip := c.IP
	set, err := s.Settings()
	if err != nil {
		return SignupResult{}, "", err
	}
	if set.SignupMode != "open" {
		return SignupResult{}, "", ErrSignupsClosed
	}
	email, err := normalizeEmail(in.Email)
	if err != nil {
		return SignupResult{}, "", err
	}
	if err := checkPassword(in.Password); err != nil {
		return SignupResult{}, "", err
	}
	if !in.Adult {
		return SignupResult{}, "", &FieldError{Field: "adult"}
	}
	if !in.AcceptTerms {
		return SignupResult{}, "", &FieldError{Field: "accept_terms"}
	}
	plan, err := s.signupPlan(in.Plan, in.Period)
	if err != nil {
		return SignupResult{}, "", err
	}
	legal := legalIDs(set)
	if legal.terms == 0 {
		return SignupResult{}, "", ErrTermsUnpublished
	}
	if ok, wait := s.signupIPLimit.take(ipKey(ip)); !ok {
		return SignupResult{}, "", &LockedError{RetryAfter: wait}
	}
	if _, err := s.signupTarget(s.db, email); err != nil { // before the hash; checked again in the transaction
		return SignupResult{}, "", err
	}
	hash, err := hashPassword(in.Password)
	if err != nil {
		return SignupResult{}, "", err
	}
	res, tok, err := s.signupWrite(c, email, hash, plan, legal)
	if errors.Is(err, errSignupRace) { // another first sign-up of the email won: answer as a re-sign-up
		res, tok, err = s.signupWrite(c, email, hash, plan, legal)
	}
	if errors.Is(err, errSignupRace) {
		err = ErrEmailTaken
	}
	return res, tok, err
}

// errSignupRace: the INSERT lost to another first sign-up of the same email (UNIQUE).
var errSignupRace = errors.New("signup race")

// signupTarget is the sign-up's view of email: the unverified account to take over (0 = none), ErrEmailTaken for a
// verified or disabled one, TooSoonError while the last code is less than a minute old.
func (s *Service) signupTarget(q querier, email string) (int64, error) {
	if held, err := s.emailReserved(q, email, 0); err != nil { // an email-bound invite holds the address
		return 0, err
	} else if held {
		return 0, ErrEmailTaken
	}
	var uid int64
	var verified, unproven, disabled, lastCode sql.NullInt64
	err := q.QueryRow(`SELECT id, email_verified_at, email_unproven_at, disabled_at,
		(SELECT created_at FROM email_codes WHERE user_id = users.id AND purpose = ? ORDER BY id DESC LIMIT 1)
		FROM users WHERE email = ? AND deleted_at IS NULL`, PurposeSignup, email).Scan(&uid, &verified, &unproven, &disabled, &lastCode)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, err
	case verified.Valid || unproven.Valid || disabled.Valid || !s.EmailEnabled(): // off: any account holds its address
		return 0, ErrEmailTaken
	}
	if wait := lastCode.Int64 + codeCooldown.Milliseconds() - s.nowMs(); lastCode.Valid && wait > 0 {
		return 0, &TooSoonError{RetryAfter: msDur(wait)}
	}
	return uid, nil
}

// signupWrite creates or takes over the account and issues its code, in one transaction.
func (s *Service) signupWrite(c ClientInfo, email, hash string, plan *SignupPlan, legal legalVersions) (SignupResult, string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return SignupResult{}, "", err
	}
	defer tx.Rollback()
	now := s.nowMs()
	var taken purged
	uid, err := s.signupTarget(tx, email)
	if err != nil {
		return SignupResult{}, "", err
	}
	if uid == 0 {
		res, err := tx.Exec(`INSERT INTO users (email, password_hash, role, created_at, signup_plan) VALUES (?, ?, ?, ?, ?)`,
			email, hash, RoleUser, now, plan.stored())
		if isUnique(err) {
			return SignupResult{}, "", errSignupRace
		}
		if err != nil {
			return SignupResult{}, "", err
		}
		if uid, err = res.LastInsertId(); err != nil {
			return SignupResult{}, "", err
		}
	} else {
		if _, err := tx.Exec(`UPDATE users SET password_hash = ?, signup_plan = ? WHERE id = ?`, hash, plan.stored(), uid); err != nil {
			return SignupResult{}, "", err
		}
		// A takeover of an abandoned row ends everything the old holder had.
		if taken, err = s.purgeAccess(tx, uid, now, purgeOpts{secrets: true}); err != nil {
			return SignupResult{}, "", err
		}
	}
	if err := acceptLegal(tx, uid, legal, now); err != nil {
		return SignupResult{}, "", err
	}
	if !s.EmailEnabled() { // off: no code; the account signs in, its address unproven
		if _, err := tx.Exec(`UPDATE users SET email_unproven_at = ?, last_seen_at = ? WHERE id = ?`, now, now, uid); err != nil {
			return SignupResult{}, "", err
		}
		token, sid, err := s.createSession(tx, uid, c)
		if err != nil {
			return SignupResult{}, "", err
		}
		if err := tx.Commit(); err != nil {
			return SignupResult{}, "", err
		}
		p := Principal{UserID: uid, Email: email, Role: RoleUser, SessionID: sid}
		if err := s.fillAccess(&p); err != nil {
			return SignupResult{}, "", err
		}
		res := SignupResult{Email: email, Plan: plan, SignedIn: true}
		if v, err := s.Me(p); err != nil {
			log.Error().Err(err).Int64("user", uid).Msg("signup: account data unreadable")
		} else {
			res.User = &v
		}
		return res, token, nil
	}
	sent, err := s.issueCode(tx, uid, PurposeSignup, email)
	if err != nil {
		return SignupResult{}, "", err
	}
	if !sent.Sent { // signupTarget checked the minute; kept so a password never changes without a new code
		return SignupResult{}, "", &TooSoonError{RetryAfter: sent.ResendAfter}
	}
	if err := tx.Commit(); err != nil {
		return SignupResult{}, "", err
	}
	if taken.userID != 0 {
		s.closePurged(taken, true)
	}
	s.wakeMailer()
	return SignupResult{Email: email, ResendAfter: secs(sent.ResendAfter), ExpiresIn: secs(sent.ExpiresIn), Plan: plan}, "", nil
}

// VerifyEmail checks a sign-up code together with the account's password and, when both are right, marks the email
// verified and signs the account in. The password proves the verifier is the one who set it (a re-sign-up may have
// replaced it); a wrong password answers like a wrong code and spends the attempt. A verified, disabled or unknown email
// answers ErrCodeInvalid, like an email with no open code. Every request counts on c.IP (20 in 15 min) before any work;
// every comparison spends one of the code's 5 attempts.
func (s *Service) VerifyEmail(c ClientInfo, email, code, password string) (Principal, string, error) {
	if !s.EmailEnabled() {
		return Principal{}, "", ErrEmailOff
	}
	if ok, wait := s.codeIPLimit.take(ipKey(c.IP)); !ok {
		return Principal{}, "", &LockedError{RetryAfter: wait}
	}
	email = strings.ToLower(strings.TrimSpace(email))
	var p Principal
	var hash string
	var onboarded sql.NullInt64
	err := s.db.QueryRow(`SELECT id, email, role, password_hash, onboarded_at FROM users
		WHERE email = ? AND deleted_at IS NULL AND email_verified_at IS NULL AND disabled_at IS NULL`, email).
		Scan(&p.UserID, &p.Email, &p.Role, &hash, &onboarded)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, "", ErrCodeInvalid
	}
	if err != nil {
		return Principal{}, "", err
	}
	try, err := s.tryCode(p.UserID, PurposeSignup, code)
	if err != nil {
		return Principal{}, "", err
	}
	// The password is checked on every counted attempt, right code or not, so the time taken tells neither apart.
	if passwordOK := verifyPassword(password, hash); !try.right || !passwordOK {
		return Principal{}, "", try.wrong()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Principal{}, "", err
	}
	defer tx.Rollback()
	now := s.nowMs()
	if err := useCode(tx, try.id, now); err != nil {
		return Principal{}, "", err
	}
	// Only the password just checked: a re-sign-up that replaced it meanwhile also superseded the code (useCode).
	res, err := tx.Exec(`UPDATE users SET email_verified_at = ?, email_unproven_at = NULL, last_seen_at = ? WHERE id = ? AND password_hash = ?
		AND email_verified_at IS NULL AND disabled_at IS NULL AND deleted_at IS NULL`, now, now, p.UserID, hash)
	if err != nil {
		return Principal{}, "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return Principal{}, "", err
	} else if n != 1 {
		return Principal{}, "", ErrCodeInvalid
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

// ResendCode sends an unverified account a new sign-up code when one may be sent (the 60 s cooldown and 5 an hour still
// hold) and always answers 60 s: the same for an unknown, verified or disabled email, within the cooldown and past the
// hourly cap, so the answer tells nothing about the email. Every request counts on ip (the code limit, 20 in 15 min).
func (s *Service) ResendCode(ip, email string) (time.Duration, error) {
	if !s.EmailEnabled() {
		return 0, ErrEmailOff
	}
	if ok, wait := s.codeIPLimit.take(ipKey(ip)); !ok {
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
	var soon *TooSoonError
	if _, err := s.sendCode(uid, PurposeSignup, email); err != nil && !errors.As(err, &soon) {
		return 0, err
	}
	return codeCooldown, nil
}

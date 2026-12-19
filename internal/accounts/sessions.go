package accounts

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	// SessionTTL: a session ends this long after its last use.
	SessionTTL = 30 * 24 * time.Hour
	// touchEvery: last-seen and expiry are written at most this often per session or code.
	touchEvery = time.Minute
)

func (s *Service) createSession(q querier, userID int64, c ClientInfo) (token string, id int64, err error) {
	token = newSessionToken()
	now := s.nowMs()
	res, err := q.Exec(`INSERT INTO sessions (token_hash, user_id, created_at, last_seen_at, expires_at, user_agent, ip)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, hashSecret(token), userID, now, now, now+SessionTTL.Milliseconds(), c.UserAgent, maskIP(c.IP))
	if err != nil {
		return "", 0, err
	}
	id, err = res.LastInsertId()
	return token, id, err
}

// Login is LoginFrom without a user agent (tests, callers outside HTTP).
func (s *Service) Login(ip, email, password string) (Principal, string, error) {
	return s.LoginFrom(ClientInfo{IP: ip}, email, password)
}

// LoginFrom checks email + password and starts a session. Locks (LockedError): 5 failures from one IP (an IPv6 /64)
// in 15 minutes lock that IP for 15 minutes; 20 failures for one account in an hour lock the account for 15 minutes
// from networks where it has no live session. From a network where it has one (knownNetwork) failures spend that
// network's own budget instead (20 an hour, 15 min lock, netLimit), so a stranger cannot lock the owner out of it,
// and a success there resets only that budget, never the account-wide lock. A disabled account answers ErrDisabled.
func (s *Service) LoginFrom(c ClientInfo, email, password string) (Principal, string, error) {
	ip := c.IP
	email = strings.ToLower(strings.TrimSpace(email))
	if err := s.checkIP(ip); err != nil {
		return Principal{}, "", err
	}
	var p Principal
	var hash string
	var onboarded, disabled, verified, unproven sql.NullInt64
	err := s.db.QueryRow(`SELECT id, email, role, password_hash, onboarded_at, disabled_at, email_verified_at, email_unproven_at FROM users
		WHERE email = ? AND deleted_at IS NULL`, email).Scan(&p.UserID, &p.Email, &p.Role, &hash, &onboarded, &disabled, &verified, &unproven)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Principal{}, "", err
	}
	found := err == nil
	known := false
	if found {
		if known, err = s.knownNetwork(p.UserID, c.IP); err != nil {
			return Principal{}, "", err
		}
	}
	// A known network spends its own budget (account + network); anywhere else the account-wide one.
	lim, key := s.emailLimit, email
	if known {
		lim, key = s.netLimit, email+"|"+maskIP(c.IP)
	}
	if ok, wait := lim.check(key); !ok {
		return Principal{}, "", &LockedError{RetryAfter: wait}
	}
	if !found {
		verifyPassword(password, dummyHash())
	}
	if !found || !verifyPassword(password, hash) {
		s.ipLimit.fail(ipKey(ip))
		lim.fail(key)
		return Principal{}, "", ErrInvalidCredentials
	}
	if disabled.Valid {
		return Principal{}, "", ErrDisabled
	}
	if !verified.Valid && !unproven.Valid && s.EmailEnabled() { // off: a pending account signs in, and so does an unproven one (made while off): reset link or verify code proves it
		lim.reset(key)
		sent, err := s.sendCode(p.UserID, PurposeSignup, p.Email)
		var soon *TooSoonError
		switch {
		case errors.As(err, &soon):
			return Principal{}, "", &UnverifiedError{Email: p.Email, ResendAfter: soon.RetryAfter}
		case err != nil:
			return Principal{}, "", err
		}
		return Principal{}, "", &UnverifiedError{Email: p.Email, ResendAfter: sent.ResendAfter}
	}
	lim.reset(key)
	token, sid, err := s.createSession(s.db, p.UserID, c)
	if err != nil {
		return Principal{}, "", err
	}
	p.SessionID = sid
	p.Onboarded = onboarded.Valid
	if err := s.fillAccess(&p); err != nil {
		return Principal{}, "", err
	}
	return p, token, nil
}

// knownNetwork reports whether userID has a live session from ip's network (the masked address sessions store).
func (s *Service) knownNetwork(userID int64, ip string) (bool, error) {
	m := maskIP(ip)
	if m == "" {
		return false, nil
	}
	var known bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sessions WHERE user_id = ? AND ip = ? AND expires_at > ?)`,
		userID, m, s.nowMs()).Scan(&known)
	return known, err
}

// Logout ends a session and closes its sockets.
func (s *Service) Logout(sessionID int64) error {
	if _, err := s.db.Exec(`DELETE FROM sessions WHERE id = ?`, sessionID); err != nil {
		return err
	}
	s.conns.CloseSession(sessionID)
	return nil
}

// AuthenticateSession returns the principal of a live session token and extends the session (no IP: the stored one
// stays). Requests go through Authenticate, which passes the client's IP.
func (s *Service) AuthenticateSession(token string) (Principal, bool, error) {
	return s.authenticateSession(token, "")
}

// authenticateSession is AuthenticateSession that also moves the session's masked IP with the device.
// Expired sessions and disabled users do not authenticate.
func (s *Service) authenticateSession(token, ip string) (Principal, bool, error) {
	if token == "" {
		return Principal{}, false, nil
	}
	var p Principal
	var lastSeen, expires int64
	var onboarded, disabled sql.NullInt64
	err := s.db.QueryRow(`SELECT s.id, s.last_seen_at, s.expires_at, u.id, u.email, u.role, u.onboarded_at, u.disabled_at
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ? AND u.deleted_at IS NULL`, hashSecret(token)).
		Scan(&p.SessionID, &lastSeen, &expires, &p.UserID, &p.Email, &p.Role, &onboarded, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, false, nil
	}
	if err != nil {
		return Principal{}, false, err
	}
	now := s.nowMs()
	if now >= expires {
		_, err := s.db.Exec(`DELETE FROM sessions WHERE id = ?`, p.SessionID)
		return Principal{}, false, err
	}
	if disabled.Valid {
		return Principal{}, false, nil
	}
	if now-lastSeen >= touchEvery.Milliseconds() {
		m := maskIP(ip)
		if _, err := s.db.Exec(`UPDATE sessions SET last_seen_at = ?, expires_at = ?, ip = CASE WHEN ? = '' THEN ip ELSE ? END
			WHERE id = ?`, now, now+SessionTTL.Milliseconds(), m, m, p.SessionID); err != nil {
			return Principal{}, false, err
		}
		if _, err := s.db.Exec(`UPDATE users SET last_seen_at = ? WHERE id = ?`, now, p.UserID); err != nil {
			return Principal{}, false, err
		}
	}
	p.Onboarded = onboarded.Valid
	if err := s.fillAccess(&p); err != nil {
		return Principal{}, false, err
	}
	return p, true, nil
}

// PurgeExpiredSessions deletes sessions past their expiry and returns how many were removed.
func (s *Service) PurgeExpiredSessions() (int64, error) {
	res, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, s.nowMs())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

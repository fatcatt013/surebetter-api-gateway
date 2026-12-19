package accounts

import (
	"database/sql"
	"errors"
	"strings"
)

// normalizeEmail lower-cases and trims; it rejects anything that is not one local@domain.tld.
func normalizeEmail(s string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(s))
	at := strings.IndexByte(e, '@')
	if len(e) > 254 || at < 1 || at != strings.LastIndexByte(e, '@') || strings.ContainsAny(e, " \t\r\n") {
		return "", ErrInvalidEmail
	}
	domain := e[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", ErrInvalidEmail
	}
	return e, nil
}

// RegisterInput is an invite registration. AcceptTerms (with Adult) records the current Terms and Privacy versions;
// clients from before Phase 3 send neither and register as before.
type RegisterInput struct {
	Code        string `json:"code"`
	Email       string `json:"email"`
	Password    string `json:"password"`
	Adult       bool   `json:"adult"`
	AcceptTerms bool   `json:"accept_terms"`
}

// Register is RegisterFrom without a user agent (tests).
func (s *Service) Register(ip, code, email, password string) (Principal, string, error) {
	return s.RegisterFrom(ClientInfo{IP: ip}, RegisterInput{Code: code, Email: email, Password: password})
}

// RegisterFrom uses up an invite and creates its user with the invite's role, signed in.
// ip is rate-limited: unusable invite codes count as failures.
func (s *Service) RegisterFrom(c ClientInfo, in RegisterInput) (Principal, string, error) {
	ip, code, email, password := c.IP, in.Code, in.Email, in.Password
	if err := s.checkIP(ip); err != nil {
		return Principal{}, "", err
	}
	var err error
	email, err = normalizeEmail(email)
	if err != nil {
		return Principal{}, "", err
	}
	if err := checkPassword(password); err != nil {
		return Principal{}, "", err
	}
	var legal legalVersions
	if in.AcceptTerms {
		if !in.Adult {
			return Principal{}, "", &FieldError{Field: "adult"}
		}
		set, err := s.Settings()
		if err != nil {
			return Principal{}, "", err
		}
		legal = legalIDs(set)
	}
	// Check the invite before the expensive hash, so junk codes cost nothing; re-checked in the tx.
	if pre, status, err := s.inviteByCode(s.db, code); err != nil {
		return Principal{}, "", err
	} else if status != InviteValid {
		s.ipLimit.fail(ipKey(ip))
		return Principal{}, "", &InviteError{Status: status}
	} else if pre.email.Valid && pre.email.String != email {
		return Principal{}, "", ErrInviteEmail // the code is right: not a guess, no IP failure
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
	inv, status, err := s.inviteByCode(tx, code)
	if err != nil {
		return Principal{}, "", err
	}
	if status != InviteValid {
		s.ipLimit.fail(ipKey(ip))
		return Principal{}, "", &InviteError{Status: status}
	}
	if inv.email.Valid && inv.email.String != email {
		return Principal{}, "", ErrInviteEmail
	}
	now := s.nowMs()
	res, err := tx.Exec(`INSERT INTO users (email, password_hash, role, created_at, last_seen_at) VALUES (?, ?, ?, ?, ?)`,
		email, hash, inv.role, now, now)
	if isUnique(err) {
		return Principal{}, "", ErrEmailTaken
	}
	if err != nil {
		return Principal{}, "", err
	}
	uid, err := res.LastInsertId()
	if err != nil {
		return Principal{}, "", err
	}
	if _, err := tx.Exec(`UPDATE invites SET used_by = ?, used_at = ? WHERE id = ?`, uid, now, inv.id); err != nil {
		return Principal{}, "", err
	}
	if err := s.setupNewAccount(tx, uid, inv, now); err != nil {
		return Principal{}, "", err
	}
	if err := acceptLegal(tx, uid, legal, now); err != nil {
		return Principal{}, "", err
	}
	token, sid, err := s.createSession(tx, uid, c)
	if err != nil {
		return Principal{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return Principal{}, "", err
	}
	p := Principal{UserID: uid, Email: email, Role: inv.role, SessionID: sid}
	if err := s.fillAccess(&p); err != nil {
		return Principal{}, "", err
	}
	return p, token, nil
}

// UserInfo is one row of the admin user list.
type UserInfo struct {
	ID          int64  `json:"id"`
	Email       string `json:"email"`
	Role        string `json:"role"`
	CreatedAt   int64  `json:"created_at"`
	OnboardedAt *int64 `json:"onboarded_at"`
	LastSeenAt  *int64 `json:"last_seen_at"`
	DisabledAt  *int64 `json:"disabled_at"`
}

// ListUsers returns every user, oldest first.
func (s *Service) ListUsers() ([]UserInfo, error) {
	rows, err := s.db.Query(`SELECT id, email, role, created_at, onboarded_at, last_seen_at, disabled_at FROM users ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserInfo{}
	for rows.Next() {
		var u UserInfo
		var onboarded, seen, disabled sql.NullInt64
		if err := rows.Scan(&u.ID, &u.Email, &u.Role, &u.CreatedAt, &onboarded, &seen, &disabled); err != nil {
			return nil, err
		}
		u.OnboardedAt, u.LastSeenAt, u.DisabledAt = nullable(onboarded), nullable(seen), nullable(disabled)
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetDisabled disables or re-enables a user. Disabling ends their sessions, deletes their bots' bookmaker logins, their
// bot proxies and window proxy assignments, and closes their sockets; their extension codes stop authenticating while
// disabled. Admins cannot disable themselves.
func (s *Service) SetDisabled(adminID, userID int64, disabled bool) error {
	if adminID == userID {
		return ErrSelf
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var staffRole sql.NullString
	if err := tx.QueryRow(`SELECT staff_role FROM users WHERE id = ?`, userID).Scan(&staffRole); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Disabling keeps the first disable time; enabling clears it.
	res, err := tx.Exec(`UPDATE users SET disabled_at = CASE WHEN ? THEN COALESCE(disabled_at, ?) ELSE NULL END WHERE id = ?`,
		disabled, s.nowMs(), userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if disabled {
		if staffRole.String == StaffOwner {
			// At least one enabled Owner must remain (checked in this transaction).
			others, err := enabledOwnersExcept(tx, userID)
			if err != nil {
				return err
			}
			if others == 0 {
				return ErrLastOwner
			}
		}
		if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM bot_logins WHERE user_id = ?`, userID); err != nil {
			return err
		}
		// Proxy logins are credentials too: the user's proxies go, their window assignments first (they reference them).
		if _, err := tx.Exec(`DELETE FROM bot_window_proxies WHERE user_id = ?`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM bot_proxies WHERE user_id = ?`, userID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if disabled {
		s.conns.CloseUser(userID)
	}
	return nil
}

// UserDisabled reports whether userID is disabled (an unknown user is not).
func (s *Service) UserDisabled(userID int64) (bool, error) {
	var disabled sql.NullInt64
	err := s.db.QueryRow(`SELECT disabled_at FROM users WHERE id = ?`, userID).Scan(&disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return disabled.Valid, err
}

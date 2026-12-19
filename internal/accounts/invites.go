package accounts

import (
	"database/sql"
	"errors"
	"time"
)

type InviteStatus string

const (
	InviteValid   InviteStatus = "valid"
	InviteExpired InviteStatus = "expired"
	InviteUsed    InviteStatus = "used"
	InviteRevoked InviteStatus = "revoked"
	InviteUnknown InviteStatus = "unknown"

	InviteTTL = 14 * 24 * time.Hour
)

// inviteFreeLabels is an invite's free time from sign-up as the audit log and the invite list read it (Phase 2a).
var inviteFreeLabels = map[string]string{
	"forever": "free without end", "7d": "7 days free from sign-up", "1m": "1 month free from sign-up", "3m": "3 months free from sign-up",
}

// inviteTTLs is how long a new invite link works (the invite form's Link expires).
var inviteTTLs = map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}

// NewInvite is returned once, when an invite is created: the code is never stored in clear.
type NewInvite struct {
	ID        int64  `json:"id"`
	Code      string `json:"code"`
	Path      string `json:"path"` // the frontend prefixes location.origin
	ExpiresAt int64  `json:"expires_at"`
}

// InviteInfo is one row of the admin invite list. A Phase 1 invite has no email, plan or free time (it gives Free ·
// Pro without end).
type InviteInfo struct {
	ID        int64        `json:"id"`
	Hint      string       `json:"hint"`
	Role      string       `json:"role"`
	Status    InviteStatus `json:"status"`
	CreatedAt int64        `json:"created_at"`
	ExpiresAt int64        `json:"expires_at"`
	UsedBy    *string      `json:"used_by"`
	UsedByID  *int64       `json:"used_by_id"` // the account that used it (the admin list links to the customer)
	Email     *string      `json:"email"`      // the email registration must use; null = any
	PlanID    *int64       `json:"plan_id"`    // null = a Phase 1 invite
	PlanName  string       `json:"plan_name"`  // "" for a Phase 1 invite
	Free      *string      `json:"free"`       // forever, 7d, 1m, 3m; null for a Phase 1 invite
}

type inviteRow struct {
	id        int64
	role      string
	bootstrap bool
	email     sql.NullString
	planID    sql.NullInt64
	free      sql.NullString
}

func inviteStatus(now, expiresAt int64, usedAt, revokedAt sql.NullInt64) InviteStatus {
	switch {
	case revokedAt.Valid:
		return InviteRevoked
	case usedAt.Valid:
		return InviteUsed
	case now >= expiresAt:
		return InviteExpired
	}
	return InviteValid
}

func (s *Service) inviteByCode(q querier, code string) (inviteRow, InviteStatus, error) {
	var r inviteRow
	var exp int64
	var usedAt, revokedAt sql.NullInt64
	err := q.QueryRow(`SELECT id, role, bootstrap, email, plan_id, free, expires_at, used_at, revoked_at FROM invites WHERE code_hash = ?`,
		hashSecret(normalizeCode(code))).Scan(&r.id, &r.role, &r.bootstrap, &r.email, &r.planID, &r.free, &exp, &usedAt, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, InviteUnknown, nil
	}
	if err != nil {
		return r, "", err
	}
	return r, inviteStatus(s.nowMs(), exp, usedAt, revokedAt), nil
}

// CheckInvite reports an invite code's status (onboarding step 1). Unknown codes count as failures for ip, so codes
// cannot be guessed.
func (s *Service) CheckInvite(ip, code string) (InviteStatus, error) {
	st, _, err := s.CheckInviteEmail(ip, code)
	return st, err
}

// CheckInviteEmail is CheckInvite plus the email a valid invite is for ("" = any email, or the invite is not valid).
func (s *Service) CheckInviteEmail(ip, code string) (InviteStatus, string, error) {
	if err := s.checkIP(ip); err != nil {
		return "", "", err
	}
	inv, st, err := s.inviteByCode(s.db, code)
	if err != nil {
		return "", "", err
	}
	if st == InviteUnknown {
		s.ipLimit.fail(ipKey(ip))
	}
	if st != InviteValid {
		return st, "", nil
	}
	return st, inv.email.String, nil
}

// CreateInvite makes a Phase 1 invite for role (empty = user): 14 days, no email, plan or free time. createdBy 0 = no
// creator. Staff use CreateInviteAs.
func (s *Service) CreateInvite(createdBy int64, role string) (NewInvite, error) {
	if role == "" {
		role = RoleUser
	}
	if !validRole(role) {
		return NewInvite{}, ErrBadRole
	}
	return s.insertInvite(s.db, inviteSpec{createdBy: createdBy, role: role, ttl: InviteTTL})
}

// inviteSpec is one invite to insert. email "" and planID 0 store NULL (any email; a Phase 1 invite), free "" too.
type inviteSpec struct {
	createdBy int64
	role      string
	bootstrap bool
	ttl       time.Duration
	email     string
	planID    int64
	free      string
}

func (s *Service) insertInvite(q querier, in inviteSpec) (NewInvite, error) {
	code := newShortCode()
	now := s.nowMs()
	exp := now + in.ttl.Milliseconds()
	res, err := q.Exec(`INSERT INTO invites (code_hash, hint, role, created_by, created_at, expires_at, bootstrap, email, plan_id, free)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, hashSecret(code), hint(code), in.role, nullID(in.createdBy), now, exp, in.bootstrap,
		nullString(in.email), nullID(in.planID), nullString(in.free))
	if err != nil {
		return NewInvite{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return NewInvite{}, err
	}
	return NewInvite{ID: id, Code: code, Path: "/app/invite?code=" + code, ExpiresAt: exp}, nil
}

// ListInvites returns every invite, newest first.
func (s *Service) ListInvites() ([]InviteInfo, error) {
	rows, err := s.db.Query(`SELECT i.id, i.hint, i.role, i.created_at, i.expires_at, i.used_at, i.revoked_at, u.email, u.id,
		i.email, i.plan_id, COALESCE(p.name, ''), i.free
		FROM invites i LEFT JOIN users u ON u.id = i.used_by LEFT JOIN plans p ON p.id = i.plan_id
		ORDER BY i.created_at DESC, i.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.nowMs()
	out := []InviteInfo{}
	for rows.Next() {
		var in InviteInfo
		var usedAt, revokedAt, usedByID, planID sql.NullInt64
		var usedBy, email, free sql.NullString
		if err := rows.Scan(&in.ID, &in.Hint, &in.Role, &in.CreatedAt, &in.ExpiresAt, &usedAt, &revokedAt, &usedBy, &usedByID,
			&email, &planID, &in.PlanName, &free); err != nil {
			return nil, err
		}
		in.Status = inviteStatus(now, in.ExpiresAt, usedAt, revokedAt)
		in.UsedBy, in.UsedByID = nullableString(usedBy), nullable(usedByID)
		in.Email, in.Free, in.PlanID = nullableString(email), nullableString(free), nullable(planID)
		out = append(out, in)
	}
	return out, rows.Err()
}

// RevokeInvite revokes an unused, unrevoked invite. ErrNotFound otherwise.
func (s *Service) RevokeInvite(id int64) error {
	res, err := s.db.Exec(`UPDATE invites SET revoked_at = ? WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL`, s.nowMs(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// EnsureBootstrapInvite: while no user exists, revokes earlier unused bootstrap invites and
// creates a fresh admin invite (created = true). Once a user exists it does nothing.
func (s *Service) EnsureBootstrapInvite() (NewInvite, bool, error) {
	var users int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users); err != nil {
		return NewInvite{}, false, err
	}
	if users > 0 {
		return NewInvite{}, false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return NewInvite{}, false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE invites SET revoked_at = ? WHERE bootstrap = 1 AND used_at IS NULL AND revoked_at IS NULL`, s.nowMs()); err != nil {
		return NewInvite{}, false, err
	}
	inv, err := s.insertInvite(tx, inviteSpec{role: RoleAdmin, bootstrap: true, ttl: InviteTTL})
	if err != nil {
		return NewInvite{}, false, err
	}
	return inv, true, tx.Commit()
}

// InviteGift is what a valid invite gives, for the invite page: its plan's name, its free time as stored ("forever"
// for none) and that free time's end counted from now (nil = without end).
func (s *Service) InviteGift(code string) (plan, free string, until *int64, err error) {
	inv, st, err := s.inviteByCode(s.db, code)
	if err != nil || st != InviteValid {
		return "", "", nil, err
	}
	planID, until, err := invitePlan(s.db, inv.planID, inv.free, s.nowMs())
	if err != nil {
		return "", "", nil, err
	}
	if plan, err = planName(s.db, planID); err != nil {
		return "", "", nil, err
	}
	free = "forever"
	if inv.free.Valid {
		free = inv.free.String
	}
	return plan, free, until, nil
}

// emailReserved reports whether a valid (unused, unrevoked, unexpired) email-bound invite other than exceptInvite
// holds email: a self sign-up or an email change may not take that address.
func (s *Service) emailReserved(q querier, email string, exceptInvite int64) (bool, error) {
	var held bool
	err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM invites WHERE email = ? AND id <> ? AND used_at IS NULL AND revoked_at IS NULL
		AND expires_at > ?)`, email, exceptInvite, s.nowMs()).Scan(&held)
	return held, err
}

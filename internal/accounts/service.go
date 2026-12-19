package accounts

import (
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Principal is who a request or a WebSocket acts as: a user signed in with a session cookie
// (SessionID set) or with an extension code (CodeID set). It marshals to the /api/auth/me body;
// code_id and code_kind appear only for a code (a session, login or register answer has neither).
type Principal struct {
	UserID    int64        `json:"-"`
	Email     string       `json:"email"`
	Role      string       `json:"role"`
	Onboarded bool         `json:"onboarded"`
	SessionID int64        `json:"-"`
	CodeID    int64        `json:"code_id,omitempty"`
	CodeName  string       `json:"code_name,omitempty"`
	CodeKind  string       `json:"code_kind,omitempty"`  // KindExtension or KindBot when CodeID is set; "" for a session
	StaffRole string       `json:"staff_role,omitempty"` // StaffOwner, StaffAdmin or StaffSupport; "" = not staff
	Ent       Entitlements `json:"entitlements"`         // the account's active entitlements when the principal was resolved
}

func (p Principal) IsAdmin() bool { return p.Role == RoleAdmin }

// Connections is what the service needs from the live WebSocket layer (cmd/gateway's registry).
type Connections interface {
	CloseUser(userID int64)
	CloseSession(sessionID int64)
	CloseCode(codeID int64)
	// NotifyState tells the user's open feed sockets that a state key changed, except the
	// writer's own socket, identified by its client id (exceptClient). Empty notifies all.
	NotifyState(userID int64, key string, exceptClient string)
	// AccessChanged re-reads the user's entitlements and closes the sockets that lost theirs (a plan changed or
	// ended). Call it after the commit, never inside a transaction.
	AccessChanged(userID int64)
}

type noConnections struct{}

func (noConnections) CloseUser(int64)                   {}
func (noConnections) CloseSession(int64)                {}
func (noConnections) CloseCode(int64)                   {}
func (noConnections) NotifyState(int64, string, string) {}
func (noConnections) AccessChanged(int64)               {}

// Errors. Their text is the API's "error" value.
var (
	ErrInvalidCredentials = errors.New("invalid_credentials")
	ErrDisabled           = errors.New("disabled")
	ErrUserDisabled       = errors.New("user_disabled")
	ErrEmailTaken         = errors.New("email_taken")
	ErrInviteEmail        = errors.New("invite_email_mismatch") // the invite names another email
	ErrInvalidEmail       = errors.New("invalid_email")
	ErrWeakPassword       = errors.New("weak_password")
	ErrResetInvalid       = errors.New("reset_invalid")
	ErrResetExpired       = errors.New("reset_expired") // an emailed reset link past its 60 minutes
	ErrResetUsed          = errors.New("reset_used")    // an emailed reset link already used
	ErrNotFound           = errors.New("not_found")
	ErrSelf               = errors.New("cannot_change_self")
	ErrCurrentSession     = errors.New("current_session") // Sessions list: this browser's own session
	ErrUnknownKey         = errors.New("unknown_key")
	ErrBadValue           = errors.New("invalid_value")
	ErrTooLarge           = errors.New("too_large")
	ErrPlanRequired       = errors.New("plan_required")
	ErrBadName            = errors.New("invalid_name")
	ErrBadRole            = errors.New("invalid_role")
	ErrBadKind            = errors.New("bad_kind")
	ErrCodeRevoked        = errors.New("revoked")
	ErrNotViewable        = errors.New("not_viewable")
	ErrForbidden          = errors.New("forbidden")
	ErrPaidSubscription   = errors.New("paid_subscription")
	ErrNothingToGrant     = errors.New("nothing_to_grant")
	ErrPlanDiffers        = errors.New("plan_differs")
	ErrPlanArchived       = errors.New("plan_archived")
	ErrNotFree            = errors.New("not_free")
	ErrNoSubscription     = errors.New("no_subscription")
	ErrSamePlan           = errors.New("same_plan")
	ErrLastOwner          = errors.New("last_owner")
	ErrWrongPassword      = errors.New("wrong_password")
	ErrBotOrdersOpen      = errors.New("bot_orders_open")
	ErrAlreadyStaff       = errors.New("already_staff")
	ErrVersionExists      = errors.New("version_exists")
)

// LockedError: too many failures from this IP or for this email; try again after RetryAfter.
type LockedError struct{ RetryAfter time.Duration }

func (e *LockedError) Error() string { return "locked" }

// InviteError: the invite code cannot be used, and why.
type InviteError struct{ Status InviteStatus }

func (e *InviteError) Error() string { return "invite_invalid: " + string(e.Status) }

// FieldError: an input field is missing or out of range. Answered 400 {"error":"invalid_value","field":<field>}.
type FieldError struct{ Field string }

func (e *FieldError) Error() string { return "invalid_value: " + e.Field }

// Service is the accounts API over one SQLite database.
type Service struct {
	db            *sql.DB
	now           func() time.Time
	conns         Connections
	emailLimit    *limiter // failed logins per account
	netLimit      *limiter // failed logins per account from a network where it has a live session (email|masked IP)
	ipLimit       *limiter // failed logins, unknown invite and reset codes per client IP
	signupIPLimit *limiter // sign-ups per IP: 10 an hour
	codeIPLimit   *limiter // wrong 6-digit codes per IP: 20 in 15 min
	forgotIPLimit *limiter // forgot-password requests per IP: 10 an hour
	tickets       *tickets
	stateHook     func(userID int64, key string) // SetStateHook; nil = none
	codes         CodeCipher                     // SetCodeCipher; nil = new codes are not viewable
	codesHTTP     bool                           // SetCodeCipher: the code route also answers over plain HTTP (dev)
	mailer        Mailer                         // SetMailer; LogMailer by default
	mailPendMu    sync.Mutex                     // guards mailPending
	mailPending   []pendingSettle                // sends whose settle write failed (mail.go)
	mailWake      chan struct{}                  // wakeMailer → RunMailer
	appURL        string                         // SetAppURL: https://host for links in emails ("" = paths only)
	mailFrom      string                         // SetMailSender: the sender the admin email card shows
	brevoSecret   string                         // SetBrevoWebhookSecret: the delivery webhook's secret ("" = route off)
}

// NewService wraps an opened database (OpenDB). now may be nil (time.Now).
func NewService(db *sql.DB, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	// emailLimit (Decision 6): 20 failures within an hour lock the account for 15 min, except from networks where it
	// has a live session (LoginFrom). Per IP stays 5 in 15 min → 15 min.
	return &Service{
		db:            db,
		now:           now,
		conns:         noConnections{},
		emailLimit:    newLimiter(20, time.Hour, 15*time.Minute, now),
		netLimit:      newLimiter(20, time.Hour, 15*time.Minute, now),
		ipLimit:       newLimiter(5, 15*time.Minute, 15*time.Minute, now),
		signupIPLimit: newLimiter(10, time.Hour, time.Hour, now),
		codeIPLimit:   newLimiter(20, 15*time.Minute, 15*time.Minute, now),
		forgotIPLimit: newLimiter(10, time.Hour, time.Hour, now),
		tickets:       newTickets(30*time.Second, now),
		mailer:        LogMailer{},
		mailWake:      make(chan struct{}, 1),
	}
}

// SetConnections connects the live WebSocket layer (call once at startup).
func (s *Service) SetConnections(c Connections) {
	if c != nil {
		s.conns = c
	}
}

// IssueTicket returns a 30-second single-use WebSocket ticket for p.
func (s *Service) IssueTicket(p Principal) string { return s.tickets.issue(p) }

// RedeemTicket returns the principal a ticket was issued to. A ticket works once, and not for a
// user disabled, a session ended or a code revoked since it was issued.
func (s *Service) RedeemTicket(t string) (Principal, bool) {
	p, ok := s.tickets.redeem(t)
	if !ok {
		return Principal{}, false
	}
	if !s.StillValid(p) {
		return Principal{}, false
	}
	if err := s.fillCodeAccess(&p); err != nil {
		log.Error().Err(err).Msg("ticket access read failed")
		return Principal{}, false
	}
	return p, true
}

// StillValid reports whether p's user exists and is enabled, its session (if any) still exists, its extension code (if
// any) is not revoked, and an extension code's account still has the extension entitlement.
func (s *Service) StillValid(p Principal) bool {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users u WHERE u.id = ? AND u.disabled_at IS NULL AND u.deleted_at IS NULL
		AND (? = 0 OR EXISTS (SELECT 1 FROM sessions WHERE id = ? AND user_id = u.id))
		AND (? = 0 OR EXISTS (SELECT 1 FROM extension_codes WHERE id = ? AND user_id = u.id AND revoked_at IS NULL))`,
		p.UserID, p.SessionID, p.SessionID, p.CodeID, p.CodeID).Scan(&n)
	if err != nil || n == 0 {
		return false
	}
	if p.CodeID != 0 && p.CodeKind != KindBot {
		ent, err := s.Entitlements(p.UserID)
		if err != nil || !codeAllowed(p.CodeKind, ent) {
			return false
		}
	}
	return true
}

func (s *Service) nowMs() int64 { return s.now().UnixMilli() }

func (s *Service) checkIP(ip string) error {
	if ok, wait := s.ipLimit.check(ipKey(ip)); !ok {
		return &LockedError{RetryAfter: wait}
	}
	return nil
}

// querier is satisfied by *sql.DB and *sql.Tx.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

func nullable(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	x := v.Int64
	return &x
}

// nullID stores 0 as NULL (foreign keys may be absent, e.g. the bootstrap invite's creator).
func nullID(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: id != 0} }

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func validRole(r string) bool { return r == RoleAdmin || r == RoleUser }

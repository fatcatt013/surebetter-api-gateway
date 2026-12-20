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
	ErrAlreadyVerified    = errors.New("already_verified")      // a signed-in verify of an account whose email is verified
	ErrEmailOff           = errors.New("email_off")             // the email provider is off: a route that only sends mail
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
	ErrPaymentsOff        = errors.New("payments_off")         // PAYMENTS_PROVIDER=off
	ErrPaymentsPaused     = errors.New("payments_paused")      // Settings › Disconnect: no new sales
	ErrProvider           = errors.New("provider_error")       // a FAPI call failed (502)
	ErrNotSellable        = errors.New("not_sellable")         // the offer has no FAPI form mapped
	ErrTrialNotAvailable  = errors.New("trial_not_available")  // trial asked for while trialEligible is false
	ErrAlreadySubscribed  = errors.New("already_subscribed")   // a paid plan is current: change it instead
	ErrCheckoutClosed     = errors.New("checkout_closed")      // the checkout is paid, failed or expired
	ErrNoTaxDocument      = errors.New("no_tax_document")      // refund before FAPI issued the tax document
	ErrPayLinkUnavailable = errors.New("pay_link_unavailable") // the unpaid invoice has no public order page
	ErrNotWithdrawable    = errors.New("not_withdrawable")
	ErrRefundTooLarge     = errors.New("refund_too_large")
	ErrNothingPending     = errors.New("nothing_pending")  // no scheduled change to cancel
	ErrNotPaid            = errors.New("not_paid")         // the subscription has no payment (free, invite)
	ErrConsentRequired    = errors.New("consent_required") // the start-now consent box (#c-payment)
	ErrPastDue            = errors.New("past_due")         // pay the failed charge before changing the plan
	ErrAlreadyCancelled   = errors.New("already_cancelled")
	ErrCouponLocked       = errors.New("coupon_locked")    // an every-payment coupon is on the subscription: staff change it
	ErrRefundInFlight     = errors.New("refund_in_flight") // another refund of this payment is not settled (requesting, unknown)
	ErrAlreadyRefunded    = errors.New("already_refunded") // this payment already has its withdrawal or cancel refund
	// ErrWithdrawAfterUpgrade: the period was upgraded (paid twice); staff refund instead (review 2, I7)
	ErrWithdrawAfterUpgrade = errors.New("withdraw_after_upgrade")
	// ErrRenewalPending: the issued renewal invoice can no longer be edited (its charge day) and the change would make
	// it charge something else than what is granted; try again after the renewal (review 3, N3, N4)
	ErrRenewalPending = errors.New("renewal_pending")
	// ErrStopStillNeeded: a failed suspend or cancel of the open invoice cannot be skipped while our row wants the
	// subscription stopped and FAPI does not report the template suspended with no open invoice (review 4, I2)
	ErrStopStillNeeded = errors.New("stop_still_needed")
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
	db                  *sql.DB
	now                 func() time.Time
	conns               Connections
	emailLimit          *limiter // failed logins per account
	netLimit            *limiter // failed logins per account from a network where it has a live session (email|masked IP)
	ipLimit             *limiter // failed logins, unknown invite and reset codes per client IP
	signupIPLimit       *limiter // sign-ups per IP: 10 an hour
	codeIPLimit         *limiter // wrong 6-digit codes per IP: 20 in 15 min
	emailChangeCooldown *limiter // change-email with the provider off: one a minute per account
	emailChangeHourly   *limiter // and 5 an hour
	forgotIPLimit       *limiter // forgot-password requests per IP: 10 an hour
	pwLimit             *limiter // wrong current passwords per account (change password, change email, delete): 10 an hour
	takenLimit          *limiter // email_taken answers of a change-email start, per account ("u:id") and IP ("ip:key"): 10 an hour
	tickets             *tickets
	stateHook           func(userID int64, key string) // SetStateHook; nil = none
	codes               CodeCipher                     // SetCodeCipher; nil = new codes are not viewable
	codesHTTP           bool                           // SetCodeCipher: the code route also answers over plain HTTP (dev)
	mailer              Mailer                         // SetMailer; LogMailer by default
	mailPendMu          sync.Mutex                     // guards mailPending
	mailPending         []pendingSettle                // sends whose settle write failed (mail.go)
	mailWake            chan struct{}                  // wakeMailer → RunMailer
	taskMu              sync.Mutex                     // one RunTasksOnce pass at a time
	taskNudge           chan struct{}                  // nudgeTasks → RunBilling
	appURL              string                         // SetAppURL: https://host for links in emails ("" = paths only)
	mailFrom            string                         // SetMailSender: the sender the admin email card shows
	brevoSecret         string                         // SetBrevoWebhookSecret: the delivery webhook's secret ("" = route off)
	bg                  sync.WaitGroup                 // background work started by requests (Forgot's link)
	bgHook              func()                         // tests: runs first in each background job
	public              publicCache                    // GET /api/public/plans, 30 s (public.go)
	pay                 *payments                      // SetPayments; nil = payments off (billing.go)
}

// background runs f in its own goroutine (the request has already been answered); waitBackground waits for every job.
func (s *Service) background(f func()) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		if s.bgHook != nil {
			s.bgHook()
		}
		f()
	}()
}

// waitBackground waits until every background job has finished (tests, shutdown).
func (s *Service) waitBackground() { s.bg.Wait() }

// WaitBackground waits for every background job (a forgot-password lookup and mail, a late deletion step) for at most
// timeout and reports whether they all finished: shutdown calls it before the database closes.
func (s *Service) WaitBackground(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { s.bg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// NewService wraps an opened database (OpenDB). now may be nil (time.Now).
func NewService(db *sql.DB, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	// emailLimit (Decision 6): 20 failures within an hour lock the account for 15 min, except from networks where it
	// has a live session (LoginFrom). Per IP stays 5 in 15 min → 15 min.
	return &Service{
		db:                  db,
		now:                 now,
		conns:               noConnections{},
		emailLimit:          newLimiter(20, time.Hour, 15*time.Minute, now),
		netLimit:            newLimiter(20, time.Hour, 15*time.Minute, now),
		ipLimit:             newLimiter(5, 15*time.Minute, 15*time.Minute, now),
		signupIPLimit:       newLimiter(10, time.Hour, time.Hour, now),
		codeIPLimit:         newLimiter(20, 15*time.Minute, 15*time.Minute, now),
		forgotIPLimit:       newLimiter(10, time.Hour, time.Hour, now),
		emailChangeCooldown: newLimiter(1, codeCooldown, codeCooldown, now),
		emailChangeHourly:   newLimiter(codesPerHour, time.Hour, time.Hour, now),
		pwLimit:             newLimiter(10, time.Hour, 15*time.Minute, now),
		takenLimit:          newLimiter(10, time.Hour, time.Hour, now),
		tickets:             newTickets(30*time.Second, now),
		mailer:              LogMailer{},
		mailWake:            make(chan struct{}, 1),
		taskNudge:           make(chan struct{}, 1),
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

// errNotValid: the principal's user, session or code is gone (validity).
var errNotValid = errors.New("not valid")

// validity is nil when p's user exists, is enabled and not deleted, its session (if any) still exists and its code (if
// any) is not revoked; ErrPlanRequired when all that holds but an extension code's account lacks extension; errNotValid
// or a read error otherwise.
func (s *Service) validity(p Principal) error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users u WHERE u.id = ? AND u.disabled_at IS NULL AND u.deleted_at IS NULL
		AND (? = 0 OR EXISTS (SELECT 1 FROM sessions WHERE id = ? AND user_id = u.id))
		AND (? = 0 OR EXISTS (SELECT 1 FROM extension_codes WHERE id = ? AND user_id = u.id AND revoked_at IS NULL))`,
		p.UserID, p.SessionID, p.SessionID, p.CodeID, p.CodeID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return errNotValid
	}
	if p.CodeID != 0 && p.CodeKind != KindBot {
		ent, err := s.Entitlements(p.UserID)
		if err != nil {
			return err
		}
		if !codeAllowed(p.CodeKind, ent) {
			return ErrPlanRequired
		}
	}
	return nil
}

// StillValid reports whether p is still valid (validity is nil).
func (s *Service) StillValid(p Principal) bool { return s.validity(p) == nil }

// Validity is nil while p is still valid; ErrPlanRequired when an extension or bot-less code's account lost what the
// code needs; any other error means p is not valid (signed out, disabled, deleted, code revoked) or could not be read.
func (s *Service) Validity(p Principal) error { return s.validity(p) }

// RedeemTicketErr returns the principal a ticket was issued to. A ticket works once, and not for a user disabled or
// deleted, a session ended or a code revoked since it was issued; an extension ticket whose account lost extension
// answers ErrPlanRequired (the socket is refused 403 plan_required).
func (s *Service) RedeemTicketErr(t string) (Principal, bool, error) {
	p, ok := s.tickets.redeem(t)
	if !ok {
		return Principal{}, false, nil
	}
	if err := s.validity(p); err != nil {
		if errors.Is(err, ErrPlanRequired) {
			return Principal{}, false, ErrPlanRequired
		}
		if !errors.Is(err, errNotValid) {
			log.Error().Err(err).Msg("ticket validity read failed")
		}
		return Principal{}, false, nil
	}
	if err := s.fillCodeAccess(&p); err != nil {
		log.Error().Err(err).Msg("ticket access read failed")
		return Principal{}, false, nil
	}
	return p, true, nil
}

// RedeemTicket is RedeemTicketErr without the reason (the remote view's agent socket).
func (s *Service) RedeemTicket(t string) (Principal, bool) {
	p, ok, _ := s.RedeemTicketErr(t)
	return p, ok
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

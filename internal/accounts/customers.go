package accounts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

// CustomerRow is one account in the admin customers list.
type CustomerRow struct {
	ID               int64   `json:"id"`
	Email            string  `json:"email"`
	StaffRole        string  `json:"staff_role,omitempty"`
	CreatedAt        int64   `json:"created_at"`
	EmailVerified    bool    `json:"email_verified"`
	LastSeenAt       *int64  `json:"last_seen_at"`
	DisabledAt       *int64  `json:"disabled_at"`
	PlanID           *int64  `json:"plan_id"`   // the current subscription's plan
	PlanName         string  `json:"plan_name"` // "" without a current subscription
	Status           string  `json:"status"`    // effective state; without a current subscription the last one's (expired, cancelled) or none
	Source           string  `json:"source"`
	Period           *string `json:"period"`
	Price            *int64  `json:"price"`
	CurrentPeriodEnd *int64  `json:"current_period_end"`
	CancelAt         *int64  `json:"cancel_at"`
	MRR              int64   `json:"mrr"`           // the monthly amount the row contributes (planCounts' rule)
	LifetimePaid     int64   `json:"lifetime_paid"` // paid − refunded over every payment of the account
}

const customerSelect = `SELECT u.id, u.email, u.staff_role, u.created_at, u.last_seen_at, u.disabled_at, u.email_verified_at IS NOT NULL,
	s.plan_id, p.name, s.state, s.source, s.period, s.price, s.current_period_end, s.cancel_at,
	(SELECT l.state FROM subscriptions l WHERE l.user_id = u.id ORDER BY l.id DESC LIMIT 1),
	(SELECT COALESCE(SUM(amount - refunded), 0) FROM payments WHERE user_id = u.id AND status IN ('paid', 'partially_refunded', 'refunded'))
	FROM users u
	LEFT JOIN subscriptions s ON s.user_id = u.id AND s.ended_at IS NULL
	LEFT JOIN plans p ON p.id = s.plan_id
	WHERE u.deleted_at IS NULL`

// customers runs customerSelect + where (more conditions, the order and limit).
func (s *Service) customers(where string, args ...any) ([]CustomerRow, error) {
	grace, err := s.grace(s.db)
	if err != nil {
		return nil, err
	}
	now := s.nowMs()
	rows, err := s.db.Query(customerSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CustomerRow{}
	for rows.Next() {
		var c CustomerRow
		var staff, plan, state, source, period, last sql.NullString
		var seen, disabled, planID, price, end, cancelAt sql.NullInt64
		if err := rows.Scan(&c.ID, &c.Email, &staff, &c.CreatedAt, &seen, &disabled, &c.EmailVerified, &planID, &plan, &state, &source,
			&period, &price, &end, &cancelAt, &last, &c.LifetimePaid); err != nil {
			return nil, err
		}
		c.StaffRole, c.PlanName, c.Source = staff.String, plan.String, source.String
		c.LastSeenAt, c.DisabledAt, c.PlanID = nullable(seen), nullable(disabled), nullable(planID)
		c.Period, c.Price, c.CurrentPeriodEnd, c.CancelAt = nullableString(period), nullable(price), nullable(end), nullable(cancelAt)
		switch {
		case state.Valid:
			c.Status = effectiveState(state.String, end, cancelAt, now, grace)
			c.MRR = monthlyAmount(c.Status, period.String, price.Int64)
		case last.Valid:
			c.Status = last.String
		default:
			c.Status = StateNone
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

var customerStatuses = map[string]bool{StateTrialing: true, StateActive: true, StateCancels: true, StatePastDue: true,
	StateFree: true, StateExpired: true, StateCancelled: true, StateNone: true}

const (
	defaultCustomerLimit = 50
	maxCustomerLimit     = 200
)

// CustomerFilter is the admin customers list's query. Limit 0 = 50 (otherwise 1–200, larger is clamped).
type CustomerFilter struct {
	Q      string // part of the email (any case); a whole number also matches the user id
	Status string // effective status, "" = all
	PlanID int64  // the current subscription's plan, 0 = any
	Period string // monthly or quarterly, "" = any
	Sort   string // "" or created = newest first; last_seen = most recently seen first, never seen last
	Limit  int
	Offset int
}

// CustomerPage is one page of the customers list. Total counts the customers matching every filter before paging;
// Counts is per effective status (plus "all") over the customers matching q, plan and period but NOT the status, for
// the chips; Truncated: more rows follow this page.
type CustomerPage struct {
	Rows      []CustomerRow  `json:"rows"`
	Total     int            `json:"total"`
	Counts    map[string]int `json:"counts"`
	Truncated bool           `json:"truncated"`
}

// ListCustomers lists accounts, newest first (or by last seen, f.Sort). The effective status is computed in Go, so
// the status filter, the counts and the paging all run in the one pass over the rows matching the SQL filters.
func (s *Service) ListCustomers(f CustomerFilter) (CustomerPage, error) {
	if f.Status != "" && !customerStatuses[f.Status] {
		return CustomerPage{}, &FieldError{Field: "status"}
	}
	if f.Period != "" && f.Period != "monthly" && f.Period != "quarterly" {
		return CustomerPage{}, &FieldError{Field: "period"}
	}
	order := ` ORDER BY u.created_at DESC, u.id DESC`
	switch f.Sort {
	case "", "created":
	case "last_seen":
		order = ` ORDER BY u.last_seen_at IS NULL, u.last_seen_at DESC, u.id DESC`
	default:
		return CustomerPage{}, &FieldError{Field: "sort"}
	}
	if f.Limit < 1 {
		f.Limit = defaultCustomerLimit
	}
	if f.Limit > maxCustomerLimit {
		f.Limit = maxCustomerLimit
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	q := strings.TrimSpace(f.Q)
	id := int64(-1)
	if n, err := strconv.ParseInt(q, 10, 64); err == nil && n > 0 {
		id = n
	}
	where := ` AND (? = '' OR instr(lower(u.email), lower(?)) > 0 OR u.id = ?)`
	args := []any{q, q, id}
	if f.PlanID > 0 {
		where, args = where+` AND s.plan_id = ?`, append(args, f.PlanID)
	}
	if f.Period != "" {
		where, args = where+` AND s.period = ?`, append(args, f.Period)
	}
	list, err := s.customers(where+order, args...)
	if err != nil {
		return CustomerPage{}, err
	}
	page := CustomerPage{Rows: []CustomerRow{}, Counts: map[string]int{"all": len(list)}}
	for _, c := range list {
		page.Counts[c.Status]++
		if f.Status != "" && c.Status != f.Status {
			continue
		}
		if page.Total >= f.Offset && len(page.Rows) < f.Limit {
			page.Rows = append(page.Rows, c)
		}
		page.Total++
	}
	page.Truncated = f.Offset+len(page.Rows) < page.Total
	return page, nil
}

// NoteView is one internal note on a customer.
type NoteView struct {
	ID          int64  `json:"id"`
	AuthorEmail string `json:"author_email"`
	Body        string `json:"body"`
	CreatedAt   int64  `json:"created_at"`
}

// AddNote adds staff member a's note (1–2000 characters) to userID, audited (note.added, the start of the note).
// Like every staff action on a user, a note on a staff member needs an Owner (checkTarget).
func (s *Service) AddNote(a Actor, userID int64, body string) (NoteView, error) {
	body = strings.TrimSpace(body)
	if n := utf8.RuneCountInString(body); n < 1 || n > 2000 {
		return NoteView{}, &FieldError{Field: "body"}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return NoteView{}, err
	}
	defer tx.Rollback()
	email, err := s.checkTarget(tx, a, userID, true)
	if err != nil {
		return NoteView{}, err
	}
	now := s.nowMs()
	res, err := tx.Exec(`INSERT INTO customer_notes (user_id, author_id, body, created_at) VALUES (?, ?, ?, ?)`, userID, a.ID, body, now)
	if err != nil {
		return NoteView{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return NoteView{}, err
	}
	excerpt := body
	if r := []rune(body); len(r) > 120 {
		excerpt = string(r[:120]) + "…"
	}
	if err := s.writeAudit(tx, a.entry("note.added", "user", userID, email, excerpt)); err != nil {
		return NoteView{}, err
	}
	if err := tx.Commit(); err != nil {
		return NoteView{}, err
	}
	return NoteView{ID: id, AuthorEmail: a.Email, Body: body, CreatedAt: now}, nil
}

// notes is userID's notes, newest first.
func (s *Service) notes(userID int64) ([]NoteView, error) {
	rows, err := s.db.Query(`SELECT n.id, COALESCE(u.email, ''), n.body, n.created_at FROM customer_notes n
		LEFT JOIN users u ON u.id = n.author_id WHERE n.user_id = ? ORDER BY n.created_at DESC, n.id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NoteView{}
	for rows.Next() {
		var n NoteView
		if err := rows.Scan(&n.ID, &n.AuthorEmail, &n.Body, &n.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CustomerDetail is the admin customer page: the list row plus subscription, timeline, sessions, codes, bot agents,
// notes, recent audit rows about the customer and terms accepted.
type CustomerDetail struct {
	CustomerRow
	Subscription     *SubscriptionView `json:"subscription"`
	Timeline         []TimelineEvent   `json:"timeline"`
	Sessions         []CustomerSession `json:"sessions"`
	Codes            []CustomerCode    `json:"codes"`
	BotAgents        int               `json:"bot_agents"`
	BotsPaused       bool              `json:"bots_paused"`        // the user's bots are paused (bot_settings)
	BotsPausedReason string            `json:"bots_paused_reason"` // "Plan ended" for a plan pause; the owner resumes, nothing auto-resumes
	Notes            []NoteView        `json:"notes"`
	Activity         []AuditRow        `json:"activity"`
	Terms            []TermsAcceptance `json:"terms"`
	Money            *CustomerMoney    `json:"money"`
}

// TimelineEvent is one subscription_events row, newest first.
type TimelineEvent struct {
	ID         int64           `json:"id"`
	At         int64           `json:"at"`
	Kind       string          `json:"kind"`        // created, extended, plan_changed, ended, expired
	ActorEmail string          `json:"actor_email"` // "" = the system or the customer
	Detail     json.RawMessage `json:"detail"`
}

// CustomerSession is one live session of the customer: its device (from the user agent at sign-in) and masked IP (the
// latest, written with last seen).
type CustomerSession struct {
	ID         int64  `json:"id"`
	Device     string `json:"device"`      // "Chrome 143 · Windows"; "Unknown device"
	DeviceKind string `json:"device_kind"` // desktop, phone, tablet
	IP         string `json:"ip"`          // "89.24.113.xx"; "" for a session from before migration 30
	CreatedAt  int64  `json:"created_at"`
	LastSeenAt int64  `json:"last_seen_at"`
	ExpiresAt  int64  `json:"expires_at"`
}

// CustomerCode is one extension or bot code (never the code itself).
type CustomerCode struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Hint       string `json:"hint"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt *int64 `json:"last_used_at"`
	RevokedAt  *int64 `json:"revoked_at"`
}

// TermsAcceptance is one accepted terms version.
type TermsAcceptance struct {
	Kind       string `json:"kind"`
	Version    string `json:"version"`
	AcceptedAt int64  `json:"accepted_at"`
}

// Customer is userID's admin page (ErrNotFound for an unknown or deleted user).
func (s *Service) Customer(userID int64) (CustomerDetail, error) {
	var d CustomerDetail
	rows, err := s.customers(` AND u.id = ?`, userID)
	if err != nil {
		return d, err
	}
	if len(rows) == 0 {
		return d, ErrNotFound
	}
	d.CustomerRow = rows[0]
	if d.Subscription, err = s.Subscription(userID); err != nil {
		return d, err
	}
	if d.Timeline, err = s.timeline(userID); err != nil {
		return d, err
	}
	if d.Sessions, err = s.customerSessions(userID); err != nil {
		return d, err
	}
	if d.Codes, err = s.customerCodes(userID); err != nil {
		return d, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM bot_agents WHERE user_id = ?`, userID).Scan(&d.BotAgents); err != nil {
		return d, err
	}
	if err := s.db.QueryRow(`SELECT paused, paused_reason FROM bot_settings WHERE user_id = ?`, userID).
		Scan(&d.BotsPaused, &d.BotsPausedReason); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	if d.Notes, err = s.notes(userID); err != nil {
		return d, err
	}
	if d.Activity, err = s.QueryAudit(AuditQuery{Target: userID, Limit: 50}); err != nil {
		return d, err
	}
	if d.Terms, err = s.termsAccepted(userID); err != nil {
		return d, err
	}
	d.Money, err = s.customerMoney(userID)
	return d, err
}

func (s *Service) timeline(userID int64) ([]TimelineEvent, error) {
	rows, err := s.db.Query(`SELECT e.id, e.at, e.kind, COALESCE(a.email, ''), e.detail_json FROM subscription_events e
		LEFT JOIN users a ON a.id = e.actor_id WHERE e.user_id = ? ORDER BY e.at DESC, e.id DESC LIMIT 100`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TimelineEvent{}
	for rows.Next() {
		var e TimelineEvent
		var detail string
		if err := rows.Scan(&e.ID, &e.At, &e.Kind, &e.ActorEmail, &detail); err != nil {
			return nil, err
		}
		e.Detail = json.RawMessage(detail)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // one connection: the name lookups below need it
	for i := range out {
		switch out[i].Kind {
		case "plan_changed":
			out[i].Detail = s.withPlanNames(out[i].Detail, "from", "to")
		case "created":
			out[i].Detail = s.withPlanNames(out[i].Detail, "plan_id")
		}
	}
	return out, nil
}

// withPlanNames adds a name for each plan id key of a timeline detail (from → from_name, to → to_name, plan_id →
// plan_name; archived plans keep their names). Only the event kinds whose keys are plan ids may use it: an extended
// event's from is a time. A detail that does not parse is returned as it is.
func (s *Service) withPlanNames(raw json.RawMessage, keys ...string) json.RawMessage {
	var d map[string]any
	if json.Unmarshal(raw, &d) != nil {
		return raw
	}
	for _, k := range keys {
		if id, ok := d[k].(float64); ok {
			if n, err := planName(s.db, int64(id)); err == nil {
				d[strings.TrimSuffix(k, "_id")+"_name"] = n
			}
		}
	}
	out, err := json.Marshal(d)
	if err != nil {
		return raw
	}
	return out
}

func (s *Service) customerSessions(userID int64) ([]CustomerSession, error) {
	rows, err := s.db.Query(`SELECT id, user_agent, ip, created_at, last_seen_at, expires_at FROM sessions
		WHERE user_id = ? AND expires_at > ? ORDER BY last_seen_at DESC, id DESC`, userID, s.nowMs())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CustomerSession{}
	for rows.Next() {
		var c CustomerSession
		var ua string
		if err := rows.Scan(&c.ID, &ua, &c.IP, &c.CreatedAt, &c.LastSeenAt, &c.ExpiresAt); err != nil {
			return nil, err
		}
		c.Device, c.DeviceKind = deviceOf(ua)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) customerCodes(userID int64) ([]CustomerCode, error) {
	rows, err := s.db.Query(`SELECT id, name, kind, hint, created_at, last_used_at, revoked_at FROM extension_codes
		WHERE user_id = ? ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CustomerCode{}
	for rows.Next() {
		var c CustomerCode
		var used, revoked sql.NullInt64
		if err := rows.Scan(&c.ID, &c.Name, &c.Kind, &c.Hint, &c.CreatedAt, &used, &revoked); err != nil {
			return nil, err
		}
		c.LastUsedAt, c.RevokedAt = nullable(used), nullable(revoked)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) termsAccepted(userID int64) ([]TermsAcceptance, error) {
	rows, err := s.db.Query(`SELECT v.kind, v.version, a.accepted_at FROM terms_acceptances a
		JOIN terms_versions v ON v.id = a.version_id WHERE a.user_id = ? ORDER BY a.accepted_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TermsAcceptance{}
	for rows.Next() {
		var t TermsAcceptance
		if err := rows.Scan(&t.Kind, &t.Version, &t.AcceptedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

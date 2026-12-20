package accounts

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// PaymentFilter is GET /api/admin/payments.
type PaymentFilter struct {
	Range  string // 7d, 30d, 90d, 12m, all (default 30d)
	Status string // "", paid, failed, refunded (refunded + partially_refunded), flagged
	UserID int64
	Query  string // email contains
	Limit  int
}

// PaymentRow is one row of #a-payments.
type PaymentRow struct {
	ID         int64  `json:"id"`
	UserID     int64  `json:"user_id"`
	Email      string `json:"email"`
	Plan       string `json:"plan"`
	Period     string `json:"period"`
	Kind       string `json:"kind"`
	Amount     int64  `json:"amount"`
	Refunded   int64  `json:"refunded"`
	Status     string `json:"status"`
	Flag       string `json:"flag"`
	InvoiceNo  string `json:"invoice_no"`
	Attempts   int    `json:"attempts"`
	Failure    string `json:"failure"`
	At         int64  `json:"at"`
	Refundable int64  `json:"refundable"` // amount − refunded − refunds in flight (requesting or unknown)
	// FlagResolvedAt / FlagNote: staff resolved the flag (it stays shown; review 3, minor 1). null = open.
	FlagResolvedAt *int64 `json:"flag_resolved_at"`
	FlagNote       string `json:"flag_note"`
}

// PaymentTiles are the tiles of #a-payments.
type PaymentTiles struct {
	Collected  int64 `json:"collected"` // paid in the range, before refunds; unmatched payments are not revenue (review 3, minor 4)
	Refunded   int64 `json:"refunded"`  // refunds done in the range that moved money (not FAPI-only credit notes)
	FailedOpen int   `json:"failed_open"`
	PastDue    int   `json:"past_due"` // effective past due (graceFor), the same definition as the customers list
}

// PaymentPage is the list answer.
type PaymentPage struct {
	Rows  []PaymentRow `json:"rows"`
	Tiles PaymentTiles `json:"tiles"`
}

func rangeFrom(r string, now int64) int64 {
	switch r {
	case "7d":
		return now - 7*86_400_000
	case "90d":
		return now - 90*86_400_000
	case "12m":
		return now - 365*86_400_000
	case "all":
		return 0
	}
	return now - 30*86_400_000
}

// paidStatuses are the payment statuses that mean money was taken.
const paidStatuses = `('paid', 'partially_refunded', 'refunded')`

// effectivePastDue counts current subscriptions whose EFFECTIVE state is past due (graceFor, never the raw setting).
func (s *Service) effectivePastDue() (int, error) {
	g, err := s.grace(s.db)
	if err != nil {
		return 0, err
	}
	rows, err := s.db.Query(`SELECT state, current_period_end, cancel_at FROM subscriptions WHERE ended_at IS NULL AND state = 'past_due'`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	now, n := s.nowMs(), 0
	for rows.Next() {
		var state string
		var end, cancelAt sql.NullInt64
		if err := rows.Scan(&state, &end, &cancelAt); err != nil {
			return 0, err
		}
		if effectiveState(state, end, cancelAt, now, g) == StatePastDue {
			n++
		}
	}
	return n, rows.Err()
}

// ListPayments lists payments newest first with the tiles of the range.
func (s *Service) ListPayments(f PaymentFilter) (PaymentPage, error) {
	now := s.nowMs()
	from := rangeFrom(f.Range, now)
	where := []string{"COALESCE(p.paid_at, p.created_at) >= ?"}
	args := []any{from}
	switch f.Status {
	case "paid":
		where, args = append(where, "p.status = ?"), append(args, f.Status)
	case "failed": // a failed charge whose invoice was cancelled too (status cancelled, review 2 minor 12)
		where = append(where, "p.status IN ('failed', 'cancelled')")
	case "refunded":
		where = append(where, "p.status IN ('refunded', 'partially_refunded')")
	case "flagged":
		where = append(where, "p.flag <> ''")
	case "":
	default:
		return PaymentPage{}, &FieldError{Field: "status"}
	}
	if f.UserID != 0 {
		where, args = append(where, "p.user_id = ?"), append(args, f.UserID)
	}
	if q := strings.TrimSpace(strings.ToLower(f.Query)); q != "" {
		where, args = append(where, "instr(u.email, ?) > 0"), append(args, q)
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 200
	}
	rows, err := s.db.Query(`SELECT p.id, p.user_id, u.email, COALESCE(pl.name, ''), COALESCE(p.period, ''), p.kind, p.amount, p.refunded,
			p.status, p.flag, p.invoice_no, p.retries, p.failure, COALESCE(p.paid_at, p.created_at),
			p.amount - p.refunded - (SELECT COALESCE(SUM(r.amount), 0) FROM refunds r WHERE r.payment_id = p.id AND r.status IN ('requesting', 'unknown')),
			p.flag_resolved_at, p.flag_note
		FROM payments p JOIN users u ON u.id = p.user_id LEFT JOIN plans pl ON pl.id = p.plan_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY p.id DESC LIMIT `+strconv.Itoa(f.Limit), args...)
	if err != nil {
		return PaymentPage{}, err
	}
	defer rows.Close()
	page := PaymentPage{Rows: []PaymentRow{}}
	for rows.Next() {
		var r PaymentRow
		if err := rows.Scan(&r.ID, &r.UserID, &r.Email, &r.Plan, &r.Period, &r.Kind, &r.Amount, &r.Refunded, &r.Status, &r.Flag,
			&r.InvoiceNo, &r.Attempts, &r.Failure, &r.At, &r.Refundable, &r.FlagResolvedAt, &r.FlagNote); err != nil {
			return page, err
		}
		if r.Status != "paid" && r.Status != "partially_refunded" || r.Refundable < 0 {
			r.Refundable = 0
		}
		page.Rows = append(page.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	rows.Close()
	err = s.db.QueryRow(`SELECT
		(SELECT COALESCE(SUM(amount), 0) FROM payments WHERE status IN `+paidStatuses+` AND flag <> 'unmatched' AND COALESCE(paid_at, created_at) >= ?),
		(SELECT COALESCE(SUM(amount), 0) FROM refunds WHERE status = 'done' AND kind <> 'fapi' AND updated_at >= ?),
		(SELECT COUNT(*) FROM payments p JOIN subscriptions s ON s.id = p.subscription_id WHERE p.status = 'failed' AND s.ended_at IS NULL)`,
		from, from).Scan(&page.Tiles.Collected, &page.Tiles.Refunded, &page.Tiles.FailedOpen)
	if err != nil {
		return page, err
	}
	page.Tiles.PastDue, err = s.effectivePastDue()
	return page, err
}

// PaymentLink is the order page of failed payment id (#a-retry "Copy link").
func (s *Service) PaymentLink(id int64) (string, error) {
	if err := s.requirePayments(false); err != nil {
		return "", err
	}
	var inv int64
	var status string
	err := s.db.QueryRow(`SELECT provider_invoice_id, status FROM payments WHERE id = ?`, id).Scan(&inv, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	if status != "failed" {
		return "", ErrNothingPending
	}
	return s.payLink(inv)
}

// SendPaymentLink mails the link to the customer (#a-retry "Send by email"; ErrEmailOff while email is off).
func (s *Service) SendPaymentLink(a Actor, id int64) error {
	if !s.EmailEnabled() {
		return ErrEmailOff
	}
	link, err := s.PaymentLink(id)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var userID, amount int64
	var email, plan string
	if err := tx.QueryRow(`SELECT p.user_id, p.amount, u.email, COALESCE(pl.name, '') FROM payments p JOIN users u ON u.id = p.user_id
		LEFT JOIN plans pl ON pl.id = p.plan_id WHERE p.id = ?`, id).Scan(&userID, &amount, &email, &plan); err != nil {
		return err
	}
	if _, err := s.queueMail(tx, Mail{Kind: MailPaymentLink, To: email, UserID: userID,
		Data: map[string]string{"plan": plan, "amount": kc(amount), "pay_url": link}}); err != nil {
		return err
	}
	if err := s.writeAudit(tx, a.entry("payment.link_sent", "user", userID, email, plan+" · "+kc(amount))); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.wakeMailer()
	return nil
}

// CustomerMoney is the money part of #a-customer.
type CustomerMoney struct {
	LifetimePaid int64          `json:"lifetime_paid"` // paid − refunded
	Payments     []PaymentRow   `json:"payments"`
	Refunds      []RefundView   `json:"refunds"`
	Pending      *PendingChange `json:"pending"`
	PastDue      *PastDueView   `json:"past_due"`
	Billing      BillingDetails `json:"billing"`
}

func (s *Service) customerMoney(userID int64) (*CustomerMoney, error) {
	m := &CustomerMoney{Refunds: []RefundView{}}
	page, err := s.ListPayments(PaymentFilter{Range: "all", UserID: userID, Limit: 500})
	if err != nil {
		return nil, err
	}
	m.Payments = page.Rows
	for _, r := range page.Rows {
		if r.Status != "failed" && r.Status != "cancelled" {
			m.LifetimePaid += r.Amount - r.Refunded
		}
	}
	for _, id := range s.queryInts(`SELECT id FROM refunds WHERE user_id = ? ORDER BY id DESC`, userID) {
		v, err := s.refundView(id)
		if err != nil {
			return nil, err
		}
		m.Refunds = append(m.Refunds, v)
	}
	bv, err := s.MyBilling(Principal{UserID: userID})
	if err != nil {
		return nil, err
	}
	m.Pending, m.PastDue, m.Billing = bv.Pending, bv.PastDue, bv.Billing
	return m, nil
}

func (s *Service) handleListPayments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	uid, _ := strconv.ParseInt(q.Get("user"), 10, 64)
	page, err := s.ListPayments(PaymentFilter{Range: q.Get("range"), Status: q.Get("status"), UserID: uid, Query: q.Get("q")})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Service) handlePaymentLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	link, err := s.PaymentLink(id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": link})
}

func (s *Service) handleSendPaymentLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.SendPaymentLink(ActorOf(r), id); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

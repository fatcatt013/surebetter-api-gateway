package accounts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

// PendingChange is a change scheduled for the renewal.
type PendingChange struct {
	Plan   string `json:"plan"`
	Period string `json:"period"`
	Price  int64  `json:"price"`
	From   int64  `json:"from"`
}

// PastDueView is the failed charge of #c-acc-pastdue.
type PastDueView struct {
	Amount      int64  `json:"amount"`
	Attempt     int    `json:"attempt"`
	Of          int    `json:"of"`
	Reason      string `json:"reason"`
	FailedAt    int64  `json:"failed_at"`
	AccessUntil int64  `json:"access_until"`  // the period end + the effective grace (graceFor)
	RetryByDate bool   `json:"retry_by_date"` // "Pay with the card on file" is offered
}

// InvoiceRow is one tax document of #c-acc-invoices.
type InvoiceRow struct {
	Kind   string `json:"kind"` // invoice, credit_note
	ID     int64  `json:"id"`   // payment id or refund id
	Number string `json:"number"`
	At     int64  `json:"at"`
	Amount int64  `json:"amount"` // credit notes negative
	Status string `json:"status"` // paid, partially_refunded, refunded, credit_note
	Label  string `json:"label"`  // "Pro · monthly"
}

// BillingView is GET /api/me/billing.
type BillingView struct {
	Payments     string            `json:"payments"` // off, paused, on
	Subscription *SubscriptionView `json:"subscription"`
	Method       string            `json:"method"` // "Card" (FAPI gives no brand or last 4, Decision 21); "" = never paid
	Pending      *PendingChange    `json:"pending"`
	PastDue      *PastDueView      `json:"past_due"`
	Invoices     []InvoiceRow      `json:"invoices"`
	Billing      BillingDetails    `json:"billing"`
	OpenCheckout *CheckoutView     `json:"open_checkout"` // an unpaid upgrade the page polls (Decision 27)
}

func (s *Service) billingDetails(q querier, userID int64) (BillingDetails, error) {
	var raw string
	var b BillingDetails
	if err := q.QueryRow(`SELECT billing_json FROM users WHERE id = ?`, userID).Scan(&raw); err != nil {
		return b, err
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &b)
	}
	return b, nil
}

// pastDue reads the open failed charge of userID's current subscription (nil = none). The access end uses graceFor
// (via s.grace), the same grace the entitlement uses.
func (s *Service) pastDue(userID int64) (*PastDueView, error) {
	var v PastDueView
	var end sql.NullInt64
	err := s.db.QueryRow(`SELECT p.amount, p.retries, p.failure, COALESCE(p.last_failed_at, p.updated_at), s.current_period_end
		FROM payments p JOIN subscriptions s ON s.id = p.subscription_id
		WHERE s.user_id = ? AND s.ended_at IS NULL AND p.status = 'failed' ORDER BY p.id DESC LIMIT 1`, userID).
		Scan(&v.Amount, &v.Attempt, &v.Reason, &v.FailedAt, &end)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	g, err := s.grace(s.db)
	if err != nil {
		return nil, err
	}
	v.Of, v.AccessUntil = maxRetries, end.Int64+g.Milliseconds()
	v.RetryByDate = s.pay != nil && s.pay.cfg.RetryByDate
	return &v, nil
}

func (s *Service) invoiceRows(userID int64) ([]InvoiceRow, error) {
	rows, err := s.db.Query(`SELECT 'invoice', p.id, p.invoice_no, COALESCE(p.paid_at, p.created_at) AS at, p.amount, p.status,
			COALESCE(pl.name, ''), COALESCE(p.period, '')
		FROM payments p LEFT JOIN plans pl ON pl.id = p.plan_id
		WHERE p.user_id = ? AND p.invoice_no <> '' AND p.status IN ('paid', 'partially_refunded', 'refunded')
		UNION ALL
		SELECT 'credit_note', r.id, r.credit_note_no, r.updated_at, -r.amount, 'credit_note', COALESCE(pl.name, ''), COALESCE(p.period, '')
		FROM refunds r JOIN payments p ON p.id = r.payment_id LEFT JOIN plans pl ON pl.id = p.plan_id
		WHERE r.user_id = ? AND r.status = 'done' AND r.credit_note_no <> ''
		ORDER BY at DESC, 2 DESC`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InvoiceRow{}
	for rows.Next() {
		var r InvoiceRow
		var plan, period string
		if err := rows.Scan(&r.Kind, &r.ID, &r.Number, &r.At, &r.Amount, &r.Status, &plan, &period); err != nil {
			return nil, err
		}
		r.Label = plan
		switch period {
		case PeriodQuarterly:
			r.Label += " · quarterly"
		case PeriodMonthly:
			r.Label += " · monthly"
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MyBilling is GET /api/me/billing (also while payments are off: the history stays readable).
func (s *Service) MyBilling(p Principal) (BillingView, error) {
	var v BillingView
	var err error
	if v.Payments, err = s.paymentsMode(s.db); err != nil {
		return v, err
	}
	if v.Subscription, err = s.Subscription(p.UserID); err != nil {
		return v, err
	}
	var paid int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM payments WHERE user_id = ? AND status IN ('paid', 'partially_refunded', 'refunded')`,
		p.UserID).Scan(&paid); err != nil {
		return v, err
	}
	if paid > 0 {
		v.Method = "Card"
	}
	var pp sql.NullInt64
	var pper sql.NullString
	var pprice, end sql.NullInt64
	err = s.db.QueryRow(`SELECT pending_plan_id, pending_period, pending_price, COALESCE(pending_from, current_period_end) FROM subscriptions
		WHERE user_id = ? AND ended_at IS NULL`, p.UserID).Scan(&pp, &pper, &pprice, &end)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	if pp.Valid || pper.Valid {
		v.Pending = &PendingChange{Period: pper.String, Price: pprice.Int64, From: end.Int64}
		if pp.Valid {
			if v.Pending.Plan, err = planName(s.db, pp.Int64); err != nil {
				return v, err
			}
		}
	}
	if v.PastDue, err = s.pastDue(p.UserID); err != nil {
		return v, err
	}
	if v.Invoices, err = s.invoiceRows(p.UserID); err != nil {
		return v, err
	}
	if v.Billing, err = s.billingDetails(s.db, p.UserID); err != nil {
		return v, err
	}
	var token string
	err = s.db.QueryRow(`SELECT token FROM checkouts WHERE user_id = ? AND kind = 'upgrade' AND status = 'pending' ORDER BY id DESC LIMIT 1`,
		p.UserID).Scan(&token)
	if err == nil {
		co, err := s.CheckoutStatus(p, token)
		if err != nil {
			return v, err
		}
		v.OpenCheckout = &co
	} else if !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	return v, nil
}

// InvoicePDF streams one of p's own documents from FAPI (kind invoice: a payment id, credit_note: a refund id).
func (s *Service) InvoicePDF(p Principal, kind string, id int64) ([]byte, error) {
	if s.pay == nil {
		return nil, ErrPaymentsOff
	}
	var doc sql.NullInt64
	var err error
	switch kind {
	case "invoice":
		err = s.db.QueryRow(`SELECT provider_document_id FROM payments WHERE id = ? AND user_id = ?`, id, p.UserID).Scan(&doc)
	case "credit_note":
		err = s.db.QueryRow(`SELECT provider_credit_note_id FROM refunds WHERE id = ? AND user_id = ? AND status = 'done'`, id, p.UserID).Scan(&doc)
	default:
		return nil, ErrNotFound
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !doc.Valid) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	pdf, err := s.pay.fapi.InvoicePDF(ctx, doc.Int64)
	if err != nil {
		return nil, providerErr("invoice pdf", err)
	}
	return pdf, nil
}

// SaveBillingDetails is PUT /api/me/billing-details: used on the next document (FAPI's client is updated at the
// next checkout; documents already issued never change).
func (s *Service) SaveBillingDetails(p Principal, b BillingDetails) error {
	if err := b.check(); err != nil {
		return err
	}
	raw, _ := json.Marshal(b)
	_, err := s.db.Exec(`UPDATE users SET billing_json = ? WHERE id = ?`, string(raw), p.UserID)
	return err
}

func (s *Service) handleMyBilling(w http.ResponseWriter, r *http.Request) {
	v, err := s.MyBilling(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) handleInvoicePDF(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found")
		return
	}
	pdf, err := s.InvoicePDF(principal(r), r.PathValue("kind"), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `inline; filename="`+r.PathValue("kind")+"-"+r.PathValue("id")+`.pdf"`)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Write(pdf)
}

func (s *Service) handleSaveBillingDetails(w http.ResponseWriter, r *http.Request) {
	var b BillingDetails
	if !decodeJSON(w, r, &b, 4<<10) {
		return
	}
	if err := s.SaveBillingDetails(principal(r), b); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

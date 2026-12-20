package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// maxRetries is FAPI's automatic attempts per invoice (the form setting "daily, up to 5"; Settings card).
const maxRetries = 5

// fapiAlert is FAPI's alert webhook body (JSON, no signature; data undocumented for these types, FAPI question 4).
type fapiAlert struct {
	ID         int64          `json:"id"`
	Type       string         `json:"type"`
	OccurredAt string         `json:"occurred_at"`
	Data       map[string]any `json:"data"`
}

func dataID(d map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := d[k].(type) {
		case float64:
			return int64(v)
		case string:
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return n
			}
		case map[string]any:
			if id := dataID(v, "id"); id != 0 {
				return id
			}
		}
	}
	return 0
}

// processAlert applies a failed-charge alert (Decision 11): the invoice's payment row failed (retries + 1; the
// stopped-in-gateway type is final), the subscription past due, payment_failed mailed on the first failure.
func (s *Service) processAlert(a fapiAlert) (string, error) {
	final := a.Type == "recurring-failed-to-charge-stopped-in-gateway"
	if a.Type != "recurring-failed-to-charge" && !final {
		return "ignored", nil
	}
	var dup bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM provider_events WHERE channel = 'alert' AND ext_id = ? AND status < 300)`,
		strconv.FormatInt(a.ID, 10)).Scan(&dup); err != nil {
		return "", err
	}
	if dup {
		return "duplicate", nil
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	var inv fapi.Invoice
	if id := dataID(a.Data, "invoice_id", "invoice"); id != 0 {
		got, err := s.pay.fapi.Invoice(ctx, id)
		if err != nil && !errors.Is(err, fapi.ErrNotFound) {
			return "", providerErr("fetch invoice", err)
		}
		inv = got
	}
	if inv.ID == 0 {
		pid := dataID(a.Data, "periodic_invoice_id", "periodic_invoice")
		if pid == 0 {
			return "unmatched", nil
		}
		open, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Status: "issued", Limit: 1})
		if err != nil {
			return "", providerErr("open invoice", err)
		}
		if len(open) == 0 {
			return "unmatched", nil
		}
		inv = open[0]
	}
	reason := "Card declined"
	if r, ok := a.Data["reason"].(string); ok && strings.TrimSpace(r) != "" {
		reason = strings.TrimSpace(r)
	}
	out, userID, err := s.applyFailure(a.ID, inv, final, reason)
	if err == nil && userID != 0 {
		s.conns.AccessChanged(userID)
		s.wakeMailer()
	}
	return out, err
}

// applyFailure records one failed attempt of invoice inv for FAPI alert alertID. The alert is marked applied in the same
// transaction (provider_alerts), so two deliveries processed at once count one attempt (review 2, minor 4).
func (s *Service) applyFailure(alertID int64, inv fapi.Invoice, final bool, reason string) (string, int64, error) {
	if inv.PeriodicInvoice == nil || inv.Paid {
		return "ignored", 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	sub, err := subByProviderRef(tx, strconv.FormatInt(*inv.PeriodicInvoice, 10))
	if errors.Is(err, ErrNotFound) {
		return "unmatched", 0, nil
	} else if err != nil {
		return "", 0, err
	}
	now := s.nowMs()
	if alertID != 0 {
		res, err := tx.Exec(`INSERT INTO provider_alerts (alert_id, at) VALUES (?, ?) ON CONFLICT DO NOTHING`, alertID, now)
		if err != nil {
			return "", 0, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return "duplicate", 0, nil
		}
	}
	var payID int64
	var retries int
	err = tx.QueryRow(`SELECT id, retries FROM payments WHERE provider_invoice_id = ?`, inv.ID).Scan(&payID, &retries)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	retries++
	if final {
		retries, reason = maxRetries, reason+" · Stopped after "+strconv.Itoa(maxRetries)+" attempts"
	}
	if payID == 0 {
		_, err = tx.Exec(`INSERT INTO payments (user_id, subscription_id, kind, plan_id, period, amount, status, method, provider_invoice_id,
				failure, retries, last_failed_at, created_at, updated_at) VALUES (?, ?, 'renewal', ?, ?, ?, 'failed', 'Card', ?, ?, ?, ?, ?, ?)`,
			sub.userID, sub.id, sub.planID, sub.period, inv.Total.Kc(), inv.ID, reason, retries, now, now, now)
	} else {
		_, err = tx.Exec(`UPDATE payments SET status = 'failed', failure = ?, retries = ?, last_failed_at = ?, updated_at = ? WHERE id = ?`,
			reason, retries, now, now, payID)
	}
	if err != nil {
		return "", 0, err
	}
	if sub.endedAt.Valid {
		return "ignored", 0, tx.Commit()
	}
	if sub.state == StateActive || sub.state == StateTrialing {
		if _, err := tx.Exec(`UPDATE subscriptions SET state = 'past_due', updated_at = ? WHERE id = ?`, now, sub.id); err != nil {
			return "", 0, err
		}
	}
	if err := s.subscriptionEvent(tx, sub.id, sub.userID, "payment_failed", 0, map[string]any{"invoice": inv.ID,
		"attempt": retries, "final": final, "reason": reason}); err != nil {
		return "", 0, err
	}
	var email string
	if err := tx.QueryRow(`SELECT email FROM users WHERE id = ?`, sub.userID).Scan(&email); err != nil {
		return "", 0, err
	}
	name, err := planName(tx, sub.planID)
	if err != nil {
		return "", 0, err
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorWebhook, Action: "payment.failed", TargetKind: "user", TargetID: sub.userID,
		TargetLabel: email, Detail: fmt.Sprintf("%s · %s · attempt %d of %d · %s", name, kc(inv.Total.Kc()), retries, maxRetries, reason)}); err != nil {
		return "", 0, err
	}
	if retries == 1 {
		pay := s.appURL + "/app/account/billing"
		if inv.Path != nil && *inv.Path != "" {
			pay = s.orderPage(*inv.Path)
		}
		if _, err := s.queueMail(tx, Mail{Kind: MailPaymentFailed, To: email, UserID: sub.userID,
			Data: map[string]string{"plan": name, "amount": kc(inv.Total.Kc()), "pay_url": pay}}); err != nil {
			return "", 0, err
		}
	}
	return "applied", sub.userID, tx.Commit()
}

// orderPage is FAPI's public order page of an invoice path (pay with another card, Decision 12).
func (s *Service) orderPage(path string) string {
	return s.pay.cfg.FormURL + "/order-status-page/" + path
}

// openFailedInvoice is the FAPI invoice id of userID's current subscription's unpaid failed charge (ErrNothingPending).
func (s *Service) openFailedInvoice(q querier, userID int64) (int64, error) {
	var inv int64
	err := q.QueryRow(`SELECT p.provider_invoice_id FROM payments p JOIN subscriptions s ON s.id = p.subscription_id
		WHERE s.user_id = ? AND s.ended_at IS NULL AND p.status = 'failed' ORDER BY p.id DESC LIMIT 1`, userID).Scan(&inv)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNothingPending
	}
	return inv, err
}

// payLink is the order page of unpaid invoice id (ErrPayLinkUnavailable: FAPI gave it no public path).
func (s *Service) payLink(id int64) (string, error) {
	ctx, cancel := fapiCtx()
	defer cancel()
	inv, err := s.pay.fapi.Invoice(ctx, id)
	if err != nil {
		return "", providerErr("fetch invoice", err)
	}
	if inv.Paid || inv.Cancelled {
		return "", ErrNothingPending
	}
	if inv.Path == nil || *inv.Path == "" {
		return "", ErrPayLinkUnavailable
	}
	return s.orderPage(*inv.Path), nil
}

// MyPayLink is GET /api/me/billing/pay-link (#c-acc-pastdue "Pay … with another card").
func (s *Service) MyPayLink(p Principal) (string, error) {
	if err := s.requirePayments(false); err != nil {
		return "", err
	}
	inv, err := s.openFailedInvoice(s.db, p.UserID)
	if err != nil {
		return "", err
	}
	return s.payLink(inv)
}

// RetryCharge is POST /api/me/billing/retry ("Pay with the card on file"): only with FAPI_RETRY_BY_DATE=1 (Decision 12),
// it moves the open invoice's automatic charge date to tomorrow (Prague).
func (s *Service) RetryCharge(p Principal) error {
	if err := s.requirePayments(false); err != nil {
		return err
	}
	if !s.pay.cfg.RetryByDate {
		return ErrNotFound
	}
	inv, err := s.openFailedInvoice(s.db, p.UserID)
	if err != nil {
		return err
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	day := time.UnixMilli(s.nowMs()).In(prague).AddDate(0, 0, 1).Format("2006-01-02")
	if err := s.pay.fapi.SetChargeDate(ctx, inv, day); err != nil {
		return providerErr("set charge date", err)
	}
	return nil
}

func (s *Service) handlePayLink(w http.ResponseWriter, r *http.Request) {
	link, err := s.MyPayLink(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": link})
}

func (s *Service) handleRetryCharge(w http.ResponseWriter, r *http.Request) {
	if err := s.RetryCharge(principal(r)); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

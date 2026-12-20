package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// paidInvoice is a paid FAPI document as processInvoice fetched it.
type paidInvoice struct {
	inv   fapi.Invoice // the paid invoice (or proforma)
	docID int64        // its tax document (the invoice itself, or a proforma's child); 0 = not issued yet
	docNo string       // the tax document's number ("" = not issued yet)
}

func (pi paidInvoice) amount() int64 { return pi.inv.Total.Kc() }

// method is how the invoice was paid, for the payments table ("Card": FAPI gives no card data, Decision 21).
func (pi paidInvoice) method() string {
	switch strings.ToLower(pi.inv.PaymentType) {
	case "", "credit card", "card", "credit_card":
		return "Card"
	}
	return pi.inv.PaymentType
}

func (pi paidInvoice) periodic() string {
	if pi.inv.PeriodicInvoice == nil {
		return ""
	}
	return strconv.FormatInt(*pi.inv.PeriodicInvoice, 10)
}

// checkoutRow is a checkout as stored.
type checkoutRow struct {
	id, userID, planID int64
	kind, period       string
	trial              bool
	couponID           sql.NullInt64
	amountDue, then    int64
	status             string
	subID              sql.NullInt64
}

const checkoutCols = `id, user_id, plan_id, kind, period, trial, coupon_id, amount_due, then_amount, status, subscription_id`

func scanCheckout(sc scanner) (checkoutRow, error) {
	var c checkoutRow
	err := sc.Scan(&c.id, &c.userID, &c.planID, &c.kind, &c.period, &c.trial, &c.couponID, &c.amountDue, &c.then, &c.status, &c.subID)
	return c, err
}

func checkoutByToken(q querier, token string) (checkoutRow, error) {
	c, err := scanCheckout(q.QueryRow(`SELECT `+checkoutCols+` FROM checkouts WHERE token = ?`, token))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// kc formats whole Kč the Czech way for mails: "1 990 Kč".
func kc(v int64) string {
	s := strconv.FormatInt(v, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteRune(' ')
		}
		b.WriteRune(r)
	}
	if neg {
		return "−" + b.String() + " Kč"
	}
	return b.String() + " Kč"
}

// czDate is "26. 12. 2026" (Prague) for mails.
func czDate(ms int64) string {
	t := time.UnixMilli(ms).In(prague)
	return fmt.Sprintf("%d. %d. %d", t.Day(), int(t.Month()), t.Year())
}

// insertPayment records a paid FAPI invoice.
func (s *Service) insertPayment(tx *sql.Tx, userID int64, subID, checkoutID sql.NullInt64, kind string, planID int64, period string,
	pi paidInvoice, flag string) (int64, error) {
	now := s.nowMs()
	res, err := tx.Exec(`INSERT INTO payments (user_id, subscription_id, checkout_id, kind, plan_id, period, amount, status, method,
			provider_invoice_id, provider_document_id, invoice_no, flag, created_at, paid_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'paid', ?, ?, ?, ?, ?, ?, ?, ?)`,
		userID, subID, checkoutID, kind, planID, period, pi.amount(), pi.method(), pi.inv.ID, nullID(pi.docID), pi.docNo, flag, now, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// mailPaid queues payment_received (no tax document number yet: the FAPI invoice number).
func (s *Service) mailPaid(tx *sql.Tx, userID int64, email, plan string, pi paidInvoice) error {
	no := pi.docNo
	if no == "" {
		no = pi.inv.Number
	}
	_, err := s.queueMail(tx, Mail{Kind: MailPaymentReceived, To: email, UserID: userID, Data: map[string]string{
		"plan": plan, "amount": kc(pi.amount()), "invoice_no": no, "invoice_url": s.appURL + "/app/account/billing?tab=invoices"}})
	return err
}

// applyFirstPayment turns paid checkout co into a subscription (Decision 10): trialing or active, the price locked,
// provider_ref = the FAPI periodic invoice, the FAPI client stored, the coupon redeemed, the checkout paid. A paid
// plan already entitled → recorded with flag double_purchase, nothing granted ("flagged"). Free time (invite, grant)
// is replaced. Outcome "applied" or "flagged"; the account id for AccessChanged after the commit.
func (s *Service) applyFirstPayment(tx *sql.Tx, pi paidInvoice, co checkoutRow) (string, int64, error) {
	now := s.nowMs()
	var email string
	if err := tx.QueryRow(`SELECT email FROM users WHERE id = ?`, co.userID).Scan(&email); err != nil {
		return "", 0, err
	}
	plan, err := s.planByID(tx, co.planID)
	if err != nil {
		return "", 0, err
	}
	coID := sql.NullInt64{Int64: co.id, Valid: true}
	kind := "first"
	if co.trial {
		kind = "trial"
	}
	if cur, ok, err := s.currentSub(tx, co.userID); err != nil {
		return "", 0, err
	} else if ok {
		var price sql.NullInt64
		if err := tx.QueryRow(`SELECT price FROM subscriptions WHERE id = ?`, cur.id).Scan(&price); err != nil {
			return "", 0, err
		}
		grace, err := s.grace(tx)
		if err != nil {
			return "", 0, err
		}
		if price.Valid && cur.entitled(now, grace) {
			if _, err := s.insertPayment(tx, co.userID, sql.NullInt64{Int64: cur.id, Valid: true}, coID, kind, co.planID, co.period, pi, "double_purchase"); err != nil {
				return "", 0, err
			}
			_, err := tx.Exec(`UPDATE checkouts SET status = 'paid', provider_invoice_id = ?, updated_at = ? WHERE id = ?`, pi.inv.ID, now, co.id)
			return "flagged", co.userID, err
		}
		if err := s.endSubscription(tx, cur.id, co.userID, StateCancelled, 0, "Replaced by a paid plan"); err != nil {
			return "", 0, err
		}
	}
	state, end := StateActive, periodEnd(now, co.period)
	var trialEndAt sql.NullInt64
	if co.trial {
		state, end = StateTrialing, trialEnd(now, plan.TrialDays)
		trialEndAt = sql.NullInt64{Int64: end, Valid: true}
	}
	res, err := tx.Exec(`INSERT INTO subscriptions (user_id, plan_id, state, source, period, price, started_at, current_period_end,
			trial_end, provider_ref, first_paid_at, coupon_id, updated_at)
		VALUES (?, ?, ?, 'self', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		co.userID, co.planID, state, co.period, co.then, now, end, trialEndAt, pi.periodic(), now, co.couponID, now)
	if err != nil {
		return "", 0, err
	}
	subID, _ := res.LastInsertId()
	sub := sql.NullInt64{Int64: subID, Valid: true}
	if err := s.subscriptionEvent(tx, subID, co.userID, "created", 0, map[string]any{"plan_id": co.planID, "period": co.period,
		"price": co.then, "trial": co.trial, "checkout": co.id, "invoice": pi.inv.ID}); err != nil {
		return "", 0, err
	}
	flag := ""
	if pi.amount() != co.amountDue {
		flag = "amount_mismatch"
	}
	if _, err := s.insertPayment(tx, co.userID, sub, coID, kind, co.planID, co.period, pi, flag); err != nil {
		return "", 0, err
	}
	if _, err := tx.Exec(`UPDATE users SET provider_client_id = ? WHERE id = ?`, pi.inv.Client, co.userID); err != nil {
		return "", 0, err
	}
	if co.couponID.Valid {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO coupon_redemptions (coupon_id, user_id, checkout_id, at) VALUES (?, ?, ?, ?)`,
			co.couponID.Int64, co.userID, co.id, now); err != nil {
			return "", 0, err
		}
		var duration string
		if err := tx.QueryRow(`SELECT duration FROM coupons WHERE id = ?`, co.couponID.Int64).Scan(&duration); err != nil {
			return "", 0, err
		}
		if duration == "first" && pi.inv.PeriodicInvoice != nil {
			if err := s.queueTask(tx, "delete_discount_item", subID, map[string]any{"periodic": *pi.inv.PeriodicInvoice}); err != nil {
				return "", 0, err
			}
		}
	}
	if _, err := tx.Exec(`UPDATE checkouts SET status = 'paid', subscription_id = ?, provider_invoice_id = ?, updated_at = ? WHERE id = ?`,
		subID, pi.inv.ID, now, co.id); err != nil {
		return "", 0, err
	}
	label := fmt.Sprintf("%s · %s · %s", plan.Name, co.period, kc(pi.amount()))
	if co.trial {
		label = fmt.Sprintf("%s · trial %d days · %s", plan.Name, plan.TrialDays, kc(pi.amount()))
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorWebhook, Action: "subscription.purchased", TargetKind: "user",
		TargetID: co.userID, TargetLabel: email, Detail: label}); err != nil {
		return "", 0, err
	}
	return "applied", co.userID, s.mailPaid(tx, co.userID, email, plan.Name, pi)
}

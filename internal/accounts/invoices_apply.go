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
	// upTiming is the FAPI timing of the subscription an upgrade invoice belongs to, asked before the transaction
	// (review 4, I1): the upgrade records what an issued renewal invoice charges.
	upTiming changeTiming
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
	periodEnd          sql.NullInt64 // an upgrade: the period end it was priced for
}

const checkoutCols = `id, user_id, plan_id, kind, period, trial, coupon_id, amount_due, then_amount, status, subscription_id, period_end`

func scanCheckout(sc scanner) (checkoutRow, error) {
	var c checkoutRow
	err := sc.Scan(&c.id, &c.userID, &c.planID, &c.kind, &c.period, &c.trial, &c.couponID, &c.amountDue, &c.then, &c.status, &c.subID, &c.periodEnd)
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

func absDiff(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

// invoiceCharges: paid renewal pi charged plan planID · period at price (review 2, C1): the amount within ±1 Kč, and
// then, when a line carries an item code, that offer's code (codes are unique across plans and periods: the code
// decides, review 4 M1); without codes (renewal invoices usually carry none), when the amount cannot tell it from the
// current price (cur, ±2 Kč), the plan line named as the template edit names it. sameAsCur: price is the current
// plan's own (the row wants the current plan), which the amount proves when no line carries a code.
func (s *Service) invoiceCharges(tx *sql.Tx, pi paidInvoice, planID int64, period string, price, cur int64, sameAsCur bool) (bool, error) {
	if absDiff(pi.amount(), price) > 1 {
		return false, nil
	}
	coded := false
	for _, it := range pi.inv.Items {
		coded = coded || (it.Code != nil && *it.Code != "")
	}
	if coded {
		o, err := s.offerFor(tx, planID, period)
		if errors.Is(err, ErrNotSellable) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		return pi.inv.HasItemCode(o.ItemCode), nil
	}
	if sameAsCur || absDiff(price, cur) > 2 {
		return true, nil
	}
	name, err := planName(tx, planID)
	if err != nil {
		return false, err
	}
	want := itemName(name, period)
	for _, it := range pi.inv.Items {
		if it.Name == want {
			return true, nil
		}
	}
	return false, nil
}

// offerOfInvoice is the plan and period of the paid offer (monthly or quarterly) whose item code a plan line of inv
// carries; ok false when no line carries a known code.
func offerOfInvoice(q querier, inv fapi.Invoice) (int64, string, bool, error) {
	for _, it := range inv.Items {
		if it.Code == nil || *it.Code == "" || it.Type == "discount" || it.Price < 0 {
			continue
		}
		var planID int64
		var kind string
		err := q.QueryRow(`SELECT plan_id, kind FROM plan_offers WHERE item_code = ? AND kind IN ('monthly', 'quarterly')`, *it.Code).Scan(&planID, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return 0, "", false, err
		}
		return planID, kind, true, nil
	}
	return 0, "", false, nil
}

// checkPurchase is "" when paid invoice pi is what checkout co offered, else the payment flag (nothing is granted):
// amount_mismatch (paid less than the amount due, ±1 Kč), offer_mismatch (the invoice lacks the offer's item code, a
// trial is paid for by an account that may not take it now, or a discount the checkout did not carry).
func (s *Service) checkPurchase(tx *sql.Tx, pi paidInvoice, co checkoutRow) (string, error) {
	if pi.amount() < co.amountDue-1 {
		return "amount_mismatch", nil
	}
	kind := co.period
	if co.trial {
		kind = "trial"
	}
	if o, err := s.offerFor(tx, co.planID, kind); err == nil {
		if !pi.inv.HasItemCode(o.ItemCode) { // never skipped: an offer always has a code (review 2, I10)
			return "offer_mismatch", nil
		}
	} else if !errors.Is(err, ErrNotSellable) {
		return "", err
	} else {
		return "offer_mismatch", nil // the offer is no longer mapped: cannot tell what was bought
	}
	if co.trial {
		var email string
		if err := tx.QueryRow(`SELECT email FROM users WHERE id = ?`, co.userID).Scan(&email); err != nil {
			return "", err
		}
		if ok, err := s.trialEligible(tx, co.userID, email); err != nil {
			return "", err
		} else if !ok {
			return "offer_mismatch", nil
		}
	}
	if !co.couponID.Valid && invoiceHasDiscount(pi.inv) {
		return "offer_mismatch", nil
	}
	return "", nil
}

// invoiceHasDiscount: a discount line (FAPI discount code) is on the invoice.
func invoiceHasDiscount(inv fapi.Invoice) bool {
	for _, it := range inv.Items {
		if it.Type == "discount" || it.Price < 0 {
			return true
		}
	}
	return false
}

// closeCheckouts expires userID's pending checkouts and queues the FAPI cancel of an unpaid upgrade invoice (account
// deletion, review 2 I6): nothing opened before can be paid into the account afterwards.
func (s *Service) closeCheckouts(tx *sql.Tx, userID int64, reason string) error {
	rows, err := tx.Query(`SELECT id, COALESCE(provider_invoice_id, 0), kind FROM checkouts WHERE user_id = ? AND status = 'pending'`, userID)
	if err != nil {
		return err
	}
	type open struct {
		id, inv int64
		kind    string
	}
	var list []open
	for rows.Next() {
		var o open
		if err := rows.Scan(&o.id, &o.inv, &o.kind); err != nil {
			rows.Close()
			return err
		}
		list = append(list, o)
	}
	rows.Close()
	for _, o := range list {
		if _, err := tx.Exec(`UPDATE checkouts SET status = 'expired', failure = ?, updated_at = ? WHERE id = ?`, reason, s.nowMs(), o.id); err != nil {
			return err
		}
		if o.kind == "upgrade" && o.inv != 0 {
			if err := s.queueTask(tx, "cancel_invoice", 0, map[string]any{"invoice": o.inv, "reason": reason}); err != nil {
				return err
			}
		}
	}
	return nil
}

// userDeleted reads userID's email and whether the account is deleted.
func userDeleted(tx *sql.Tx, userID int64) (string, bool, error) {
	var email string
	var deleted bool
	err := tx.QueryRow(`SELECT email, deleted_at IS NOT NULL FROM users WHERE id = ?`, userID).Scan(&email, &deleted)
	return email, deleted, err
}

// stopPeriodic queues the FAPI stop of periodic invoice pid that no subscription of ours holds (a first payment into a
// deleted account, a flagged first payment or upgrade, an unmatched payment of ours). The tasks have no subscription and
// do nothing when one that holds pid by then wants it running (review 4, M2).
func (s *Service) stopPeriodic(tx *sql.Tx, pid *int64, reason string) error {
	if pid == nil || *pid == 0 {
		return nil
	}
	if err := s.queueTask(tx, "suspend", 0, map[string]any{"periodic": *pid}); err != nil {
		return err
	}
	return s.queueTask(tx, "cancel_open_invoice", 0, map[string]any{"periodic": *pid, "reason": reason})
}

// applyFirstPayment turns paid checkout co into a subscription (Decision 10): trialing or active, the price locked,
// provider_ref = the FAPI periodic invoice, the FAPI client stored, the coupon redeemed, the checkout paid. A paid
// plan already entitled → recorded with flag double_purchase, nothing granted ("flagged"). Free time (invite, grant)
// is replaced. Outcome "applied" or "flagged"; the account id for AccessChanged after the commit.
func (s *Service) applyFirstPayment(tx *sql.Tx, pi paidInvoice, co checkoutRow) (string, int64, error) {
	now := s.nowMs()
	email, deleted, err := userDeleted(tx, co.userID)
	if err != nil {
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
	if deleted { // paid after the account was deleted (review 2, I6): recorded, FAPI stopped, nothing granted
		if _, err := s.insertPayment(tx, co.userID, sql.NullInt64{}, coID, kind, co.planID, co.period, pi, "account_deleted"); err != nil {
			return "", 0, err
		}
		if _, err := tx.Exec(`UPDATE checkouts SET status = 'failed', failure = 'Account deleted', provider_invoice_id = ?, updated_at = ? WHERE id = ?`,
			pi.inv.ID, now, co.id); err != nil {
			return "", 0, err
		}
		if err := s.stopPeriodic(tx, pi.inv.PeriodicInvoice, "Account deleted"); err != nil {
			return "", 0, err
		}
		return "flagged", 0, s.writeAudit(tx, AuditEntry{ActorKind: ActorWebhook, Action: "payment.flagged", TargetKind: "user", TargetID: co.userID,
			TargetLabel: email, Detail: fmt.Sprintf("%s · %s · account_deleted: nothing granted", plan.Name, kc(pi.amount()))})
	}
	// Grant only what was bought (review C1): the token and the form come from the customer's URL.
	if flag, err := s.checkPurchase(tx, pi, co); err != nil {
		return "", 0, err
	} else if flag != "" {
		if _, err := s.insertPayment(tx, co.userID, sql.NullInt64{}, coID, kind, co.planID, co.period, pi, flag); err != nil {
			return "", 0, err
		}
		if _, err := tx.Exec(`UPDATE checkouts SET status = 'failed', failure = 'Payment does not match the order',
			provider_invoice_id = ?, updated_at = ? WHERE id = ?`, pi.inv.ID, now, co.id); err != nil {
			return "", 0, err
		}
		if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorWebhook, Action: "payment.flagged", TargetKind: "user", TargetID: co.userID,
			TargetLabel: email, Detail: fmt.Sprintf("%s · %s · %s: nothing granted", plan.Name, kc(pi.amount()), flag)}); err != nil {
			return "", 0, err
		}
		// nothing granted: FAPI must not charge its periodic invoice again (review 4, I3 b)
		return "flagged", 0, s.stopPeriodic(tx, pi.inv.PeriodicInvoice, "Payment does not match the order")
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
			if _, err := tx.Exec(`UPDATE checkouts SET status = 'paid', provider_invoice_id = ?, updated_at = ? WHERE id = ?`, pi.inv.ID, now, co.id); err != nil {
				return "", 0, err
			}
			// nothing granted: FAPI must not charge the second periodic invoice again (review 4, I3 b)
			return "flagged", co.userID, s.stopPeriodic(tx, pi.inv.PeriodicInvoice, "Already on a paid plan")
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
	payFlag := ""
	if co.couponID.Valid { // review 2, minor 11: the use limit re-checked at payment; over it still grants (paid), flagged
		var over bool
		if err := tx.QueryRow(`SELECT c.max_uses IS NOT NULL AND (SELECT COUNT(*) FROM coupon_redemptions r WHERE r.coupon_id = c.id
				AND r.checkout_id <> ?) >= c.max_uses FROM coupons c WHERE c.id = ?`, co.id, co.couponID.Int64).Scan(&over); err != nil {
			return "", 0, err
		}
		if over {
			payFlag = "coupon_overused"
		}
	}
	if _, err := s.insertPayment(tx, co.userID, sub, coID, kind, co.planID, co.period, pi, payFlag); err != nil {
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

// subRow is a subscription found by its FAPI periodic invoice (ended ones included: the newest).
type subRow struct {
	id, userID, planID int64
	state, period      string
	price              int64
	end, cancelAt      sql.NullInt64
	trialEnd, endedAt  sql.NullInt64
	pendingPlan        sql.NullInt64
	pendingPeriod      sql.NullString
	pendingPrice       sql.NullInt64
	pendingFrom        sql.NullInt64
	firstPaid          sql.NullInt64
	couponID           sql.NullInt64
	providerRef        int64 // the FAPI periodic invoice id (0 = none)
	// What the issued next invoice openID charges as far as we know (review 3 N4, review 4 I1): what
	// update_open_invoice last wrote to FAPI, or what that invoice, issued before a change of ours, charges.
	openPlan   sql.NullInt64
	openPeriod sql.NullString
	openPrice  sql.NullInt64
	openID     sql.NullInt64
}

const subCols = `id, user_id, plan_id, state, COALESCE(period, ''), COALESCE(price, 0), current_period_end, cancel_at, trial_end,
	ended_at, pending_plan_id, pending_period, pending_price, pending_from, first_paid_at, coupon_id,
	CAST(COALESCE(NULLIF(provider_ref, ''), '0') AS INTEGER), open_inv_plan_id, open_inv_period, open_inv_price, open_inv_id`

func scanSub(sc scanner) (subRow, error) {
	var r subRow
	err := sc.Scan(&r.id, &r.userID, &r.planID, &r.state, &r.period, &r.price, &r.end, &r.cancelAt, &r.trialEnd, &r.endedAt,
		&r.pendingPlan, &r.pendingPeriod, &r.pendingPrice, &r.pendingFrom, &r.firstPaid, &r.couponID, &r.providerRef,
		&r.openPlan, &r.openPeriod, &r.openPrice, &r.openID)
	return r, err
}

// periodicID is the FAPI periodic invoice id of r (0 = none).
func (r subRow) periodicID() int64 { return r.providerRef }

// subByProviderRef is the subscription whose FAPI periodic invoice is ref (ErrNotFound: none).
func subByProviderRef(q querier, ref string) (subRow, error) {
	if ref == "" {
		return subRow{}, ErrNotFound
	}
	r, err := scanSub(q.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE provider_ref = ? ORDER BY id DESC LIMIT 1`, ref))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// applyRenewal applies paid renewal pi to sub (Decision 10): the period runs from the old end (a trial's end on
// conversion), a pending change is applied, past due recovers, the payment row an earlier failure wrote becomes paid.
// An ended subscription is not revived: recorded paid_after_end ("flagged"). A renewal paid after a cancel moves
// cancel_at to the new end (charged_after_cancel).
func (s *Service) applyRenewal(tx *sql.Tx, pi paidInvoice, sub subRow) (string, int64, error) {
	now := s.nowMs()
	subID := sql.NullInt64{Int64: sub.id, Valid: true}
	email, deleted, err := userDeleted(tx, sub.userID)
	if err != nil {
		return "", 0, err
	}
	var payID int64
	var payStatus string
	err = tx.QueryRow(`SELECT id, status FROM payments WHERE provider_invoice_id = ?`, pi.inv.ID).Scan(&payID, &payStatus)
	switch {
	case err == nil && payStatus != "failed" && payStatus != "pending" && payStatus != "cancelled":
		return "duplicate", 0, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return "", 0, err
	}
	if sub.endedAt.Valid || deleted {
		// FAPI is stopped again (the deletion's or the end's tasks may not have reached it: review 2 I6, review 4 I2)
		flag, reason := "paid_after_end", "Subscription ended"
		if deleted {
			flag, reason = "account_deleted", "Account deleted"
		}
		if err := s.queueStopTasks(tx, sub, reason); err != nil {
			return "", 0, err
		}
		if payID != 0 {
			_, err := tx.Exec(`UPDATE payments SET status = 'paid', flag = ?, amount = ?, provider_document_id = ?, invoice_no = ?, paid_at = ?,
				updated_at = ? WHERE id = ?`, flag, pi.amount(), nullID(pi.docID), pi.docNo, now, now, payID)
			return "flagged", sub.userID, err
		}
		_, err := s.insertPayment(tx, sub.userID, subID, sql.NullInt64{}, "renewal", sub.planID, sub.period, pi, flag)
		return "flagged", sub.userID, err
	}
	base := renewalBase(sub)
	// What the renewal grants is what this invoice charged (review 2 C1, review 3 N4):
	//  1. what our row wants for this renewal (the pending change due now, else the current plan), when the invoice
	//     proves it (invoiceCharges: an item code decides; without codes the current plan by the amount alone);
	//  2. else what update_open_invoice last wrote to this invoice, or what it charged when issued before our last
	//     change (open_inv_*), when the invoice proves that;
	//  3. else the offer the invoice's plan line names by its item code (review 4, I1), at the amount charged;
	//  4. else the current plan, as before: flagged change_not_charged when a due change was not charged, else
	//     amount_mismatch when the amount differs.
	// When 2, 3 or 4 grants something else than what the row wants, what it wants stays pending for the next renewal (the
	// template carries it) and the payment is flagged change_not_charged.
	cur := charge{sub.planID, sub.period, sub.price}
	want := renewalWant(sub)
	hasPending := sub.pendingPlan.Valid || sub.pendingPeriod.Valid
	got, proven := cur, false
	// the current plan by the amount alone only when no line carries an item code (review 4, M1)
	if proven, err = s.invoiceCharges(tx, pi, want.planID, want.period, want.price, cur.price, want == cur); err != nil {
		return "", 0, err
	}
	if proven {
		got = want
	} else if sub.openPrice.Valid && sub.openPlan.Valid && sub.openPeriod.Valid && sub.openID.Valid && sub.openID.Int64 == pi.inv.ID {
		rec := charge{sub.openPlan.Int64, sub.openPeriod.String, sub.openPrice.Int64}
		ok, err := s.invoiceCharges(tx, pi, rec.planID, rec.period, rec.price, want.price, false)
		if err != nil {
			return "", 0, err
		}
		if ok {
			got, proven = rec, true
		}
	}
	if !proven { // 3. the offer the invoice's item code names (codes are unique across plans and periods, review 4 I1)
		planID, period, ok, err := offerOfInvoice(tx, pi.inv)
		if err != nil {
			return "", 0, err
		}
		switch {
		case !ok:
		case planID == want.planID && period == want.period:
			got = want // what the row wants, at another amount: amount_mismatch
		case planID == cur.planID && period == cur.period && absDiff(pi.amount(), cur.price) <= 1:
			got, proven = cur, true
		default:
			got, proven = charge{planID, period, pi.amount()}, true
		}
	}
	flag := ""
	switch {
	case got != want:
		flag = "change_not_charged" // granted as charged; what the row wants waits for the next invoice
	case !proven:
		flag = "amount_mismatch" // granted (FAPI charged what its template says), staff check (review 2, I4)
	}
	planID, period, price := got.planID, got.period, got.price
	newEnd := renewEnd(renewalAnchor(sub), base, period)
	cancelAt := sub.cancelAt
	if cancelAt.Valid {
		// a mismatch (change_not_charged, amount_mismatch) is the more serious flag and stays; the cancel then shows in
		// the audit detail (review 3, minor 2)
		if flag == "" {
			flag = "charged_after_cancel"
		}
		cancelAt = sql.NullInt64{Int64: newEnd, Valid: true}
		// FAPI charged after the cancel: its stop did not land (or staff skipped it); queue it again (review 4, I2)
		if err := s.queueStopTasks(tx, sub, "Subscription cancelled"); err != nil {
			return "", 0, err
		}
	}
	// pending afterwards: cleared when the due change was granted; set to what the row wanted when that was the current
	// plan but the invoice charged something else; else kept (a deferred change, or a due one not charged).
	pendingSQL, pendingArgs := ``, []any{}
	stillPending := hasPending
	switch {
	case got == want && hasPending && want != cur:
		pendingSQL, stillPending = `pending_plan_id = NULL, pending_period = NULL, pending_price = NULL, pending_from = NULL,`, false
	case got != want && !hasPending:
		pendingSQL, pendingArgs, stillPending = `pending_plan_id = ?, pending_period = ?, pending_price = ?, pending_from = ?,`,
			[]any{want.planID, want.period, want.price, newEnd}, true
	}
	args := append([]any{planID, period, price, newEnd, cancelAt}, pendingArgs...)
	args = append(args, now, sub.id)
	if _, err := tx.Exec(`UPDATE subscriptions SET state = 'active', plan_id = ?, period = ?, price = ?, current_period_end = ?,
			cancel_at = ?, `+pendingSQL+` open_inv_plan_id = NULL, open_inv_period = NULL, open_inv_price = NULL, open_inv_id = NULL,
			renewals = renewals + 1, updated_at = ?
		WHERE id = ?`, args...); err != nil {
		return "", 0, err
	}
	changed := got != cur
	if stillPending && sub.periodicID() != 0 {
		// The template should already carry what is pending; edit it again so the next invoice charges it.
		after, err := scanSub(tx.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE id = ?`, sub.id))
		if err != nil {
			return "", 0, err
		}
		w := got // the pending change over what was granted (the tasks read the row; this is for the log and set_period)
		if after.pendingPlan.Valid {
			w.planID = after.pendingPlan.Int64
		}
		if after.pendingPeriod.Valid {
			w.period = after.pendingPeriod.String
		}
		if after.pendingPrice.Valid {
			w.price = after.pendingPrice.Int64
		}
		pname, err := planName(tx, w.planID)
		if err != nil {
			return "", 0, err
		}
		if err := s.queueTemplateEdit(tx, after, pname, w.period, w.price, w.period != period, false); err != nil {
			return "", 0, err
		}
	}
	kind := "renewed"
	if sub.state == StateTrialing {
		kind = "converted"
	}
	if err := s.subscriptionEvent(tx, sub.id, sub.userID, kind, 0, map[string]any{"invoice": pi.inv.ID, "until": newEnd,
		"plan_id": planID, "period": period, "price": price, "changed": changed}); err != nil {
		return "", 0, err
	}
	if payID != 0 {
		if _, err := tx.Exec(`UPDATE payments SET status = 'paid', amount = ?, method = ?, provider_document_id = ?, invoice_no = ?,
				flag = ?, paid_at = ?, updated_at = ? WHERE id = ?`, pi.amount(), pi.method(), nullID(pi.docID), pi.docNo, flag, now, now, payID); err != nil {
			return "", 0, err
		}
	} else if _, err := s.insertPayment(tx, sub.userID, subID, sql.NullInt64{}, "renewal", planID, period, pi, flag); err != nil {
		return "", 0, err
	}
	name, err := planName(tx, planID)
	if err != nil {
		return "", 0, err
	}
	detail := fmt.Sprintf("%s · %s · until %s", name, kc(pi.amount()), czDate(newEnd))
	if flag != "" {
		detail += " · " + flag
	}
	if sub.cancelAt.Valid && flag != "charged_after_cancel" {
		detail += " · charged after cancel"
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorWebhook, Action: "subscription.renewed", TargetKind: "user",
		TargetID: sub.userID, TargetLabel: email, Detail: detail}); err != nil {
		return "", 0, err
	}
	return "applied", sub.userID, s.mailPaid(tx, sub.userID, email, name, pi)
}

// currentPaid reads userID's current paid subscription (ErrNoSubscription, ErrNotPaid: free time or an invite).
func currentPaid(q querier, userID int64) (subRow, error) {
	sub, err := scanSub(q.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE user_id = ? AND ended_at IS NULL`, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return sub, ErrNoSubscription
	}
	if err == nil && (sub.price == 0 || sub.period == "") {
		return sub, ErrNotPaid
	}
	return sub, err
}

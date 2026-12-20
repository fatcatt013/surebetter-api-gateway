package accounts

import (
	"strconv"
	"testing"

	"github.com/surebetter/api-gateway/internal/fapi"
)

func strp(s string) *string { return &s }
func i64p(v int64) *int64   { return &v }

// paidInv is a paid FAPI invoice as processInvoice hands it on.
func paidInv(id, periodic, client int64, total float64) paidInvoice {
	inv := fapi.Invoice{ID: id, Number: "2026" + strconv.FormatInt(id, 10), Paid: true, Client: client, Total: fapi.Amount(total),
		PeriodicInvoice: i64p(periodic), Path: strp("p" + strconv.FormatInt(id, 10)), PaymentType: "credit card"}
	return paidInvoice{inv: inv, docID: id, docNo: inv.Number}
}

// applyFirst runs applyFirstPayment for the checkout token in one transaction.
func (e *billingEnv) applyFirst(t *testing.T, token string, pi paidInvoice) string {
	t.Helper()
	tx, err := e.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	co, err := checkoutByToken(tx, token)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := e.s.applyFirstPayment(tx, pi, co)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFirstPayment_MonthlyStartsActive(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "first@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if out := e.applyFirst(t, st.Token, paidInv(501, 900, 77, 1990)); out != "applied" {
		t.Fatalf("outcome %q", out)
	}
	sub, _ := e.s.Subscription(p.UserID)
	now := e.s.nowMs()
	if sub == nil || sub.State != StateActive || sub.Source != "self" || *sub.Price != 1990 || *sub.Period != PeriodMonthly ||
		*sub.CurrentPeriodEnd != periodEnd(now, PeriodMonthly) || sub.TrialEnd != nil || !sub.Entitlements.Has(EntArbsLive) {
		t.Fatalf("subscription = %+v", sub)
	}
	var ref string
	var firstPaid, client int64
	e.s.db.QueryRow(`SELECT s.provider_ref, s.first_paid_at, u.provider_client_id FROM subscriptions s JOIN users u ON u.id = s.user_id
		WHERE s.id = ?`, sub.ID).Scan(&ref, &firstPaid, &client)
	if ref != "900" || firstPaid != now || client != 77 {
		t.Fatalf("provider_ref %q first_paid_at %d client %d", ref, firstPaid, client)
	}
	var kind, status, invNo, flag string
	var amount int64
	e.s.db.QueryRow(`SELECT kind, status, amount, invoice_no, flag FROM payments WHERE provider_invoice_id = 501`).
		Scan(&kind, &status, &amount, &invNo, &flag)
	if kind != "first" || status != "paid" || amount != 1990 || invNo != "2026501" || flag != "" {
		t.Fatalf("payment %s %s %d %q %q", kind, status, amount, invNo, flag)
	}
	if v, _ := e.s.CheckoutStatus(p, st.Token); v.Status != "paid" {
		t.Fatalf("checkout %q", v.Status)
	}
	var mails, audits int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM email_log WHERE kind = 'payment_received' AND user_id = ?`, p.UserID).Scan(&mails)
	e.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'subscription.purchased' AND actor_kind = 'webhook'`).Scan(&audits)
	if mails != 1 || audits != 1 {
		t.Fatalf("mails %d audits %d", mails, audits)
	}
}

func TestFirstPayment_TrialAndCouponFirst(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "trial@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Consent: true, Billing: testBilling})
	e.applyFirst(t, st.Token, paidInv(601, 901, 78, 99))
	sub, _ := e.s.Subscription(p.UserID)
	if sub.State != StateTrialing || *sub.Price != 3990 || *sub.TrialEnd != trialEnd(e.s.nowMs(), 8) || *sub.CurrentPeriodEnd != *sub.TrialEnd {
		t.Fatalf("trial subscription = %+v", sub)
	}
	var kind string
	e.s.db.QueryRow(`SELECT kind FROM payments WHERE provider_invoice_id = 601`).Scan(&kind)
	if kind != "trial" {
		t.Fatalf("payment kind %q", kind)
	}

	q := e.customer(t, "coupon@example.com")
	e.s.CreateCoupon(owner, CouponInput{Code: "VANOCE26", Kind: "percent", Value: 20, Duration: "first"})
	st2, _ := e.s.CreateCheckout(q, CheckoutInput{Plan: "live", Period: PeriodMonthly, Coupon: "VANOCE26", Consent: true, Billing: testBilling})
	e.applyFirst(t, st2.Token, paidInv(602, 902, 79, 1592))
	sub2, _ := e.s.Subscription(q.UserID)
	var redeemed, tasks int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM coupon_redemptions WHERE user_id = ?`, q.UserID).Scan(&redeemed)
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE kind = 'delete_discount_item' AND subscription_id = ?`, sub2.ID).Scan(&tasks)
	if *sub2.Price != 1990 || redeemed != 1 || tasks != 1 {
		t.Fatalf("first-payment coupon: price %d redeemed %d tasks %d (renewals charge the full price)", *sub2.Price, redeemed, tasks)
	}
}

func TestFirstPayment_OddMoney(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "odd@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.applyFirst(t, st.Token, paidInv(701, 903, 80, 1500)) // the FAPI form price differs from our plan
	var flag string
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 701`).Scan(&flag)
	if flag != "amount_mismatch" {
		t.Fatalf("flag %q, want amount_mismatch", flag)
	}
	if sub, _ := e.s.Subscription(p.UserID); sub == nil || sub.State != StateActive {
		t.Fatal("a mismatched amount still grants (the customer paid)")
	}
	// A second checkout paid while the first plan is entitled (created before the first was paid).
	st2 := CheckoutStart{Token: newCheckoutToken()}
	e.s.db.Exec(`INSERT INTO checkouts (token, user_id, kind, plan_id, period, amount_due, then_amount, status, created_at, updated_at)
		VALUES (?, ?, 'new', ?, 'monthly', 3990, 3990, 'pending', 1, 1)`, st2.Token, p.UserID, e.planID(t, "pro"))
	if out := e.applyFirst(t, st2.Token, paidInv(702, 904, 80, 3990)); out != "flagged" {
		t.Fatalf("double purchase outcome %q", out)
	}
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 702`).Scan(&flag)
	if sub, _ := e.s.Subscription(p.UserID); flag != "double_purchase" || sub.PlanName != "Live" {
		t.Fatalf("double purchase: flag %q plan %s", flag, sub.PlanName)
	}
}

func TestFirstPayment_ReplacesFreeTime(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _ := mustUser(t, e.s, "free@example.com", RoleUser) // Free · Full access without end (invite)
	e.s.db.Exec(`UPDATE subscriptions SET plan_id = ? WHERE user_id = ?`, e.planID(t, "live"), p.UserID)
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatalf("a Free account may buy: %v", err)
	}
	e.applyFirst(t, st.Token, paidInv(801, 905, 81, 3990))
	var ended int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND state = 'cancelled' AND ended_at IS NOT NULL`, p.UserID).Scan(&ended)
	if sub, _ := e.s.Subscription(p.UserID); ended != 1 || sub.State != StateActive || sub.PlanName != "Pro" {
		t.Fatalf("free time not replaced: ended %d sub %+v", ended, sub)
	}
}

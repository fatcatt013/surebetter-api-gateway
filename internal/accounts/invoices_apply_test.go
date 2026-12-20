package accounts

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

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
	if len(pi.inv.Items) == 0 { // a paidInv literal: carry the offer's item as FAPI's form would
		kind := co.period
		if co.trial {
			kind = "trial"
		}
		o, err := e.s.offerFor(tx, co.planID, kind)
		if err != nil {
			t.Fatal(err)
		}
		pi.inv.Items = []fapi.Item{{Name: "item", Code: &o.ItemCode, Price: pi.inv.Total, Count: 1, Type: "service"}}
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
	// Underpaid (the FAPI form price differs from our plan): recorded, flagged, nothing granted (review C1).
	if out := e.applyFirst(t, st.Token, paidInv(701, 903, 80, 1500)); out != "flagged" {
		t.Fatalf("underpayment outcome %q", out)
	}
	var flag, status string
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 701`).Scan(&flag)
	e.s.db.QueryRow(`SELECT status FROM checkouts WHERE token = ?`, st.Token).Scan(&status)
	if sub, _ := e.s.Subscription(p.UserID); flag != "amount_mismatch" || sub != nil || status != "failed" {
		t.Fatalf("underpayment: flag %q sub %+v checkout %q", flag, sub, status)
	}
	// Within ±1 Kč and an overpayment grant.
	st1, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if out := e.applyFirst(t, st1.Token, paidInv(711, 913, 80, 1989)); out != "applied" {
		t.Fatalf("1 Kč under: %q", out)
	}
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 711`).Scan(&flag)
	if flag != "" {
		t.Fatalf("flag %q on a payment inside the tolerance", flag)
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

// C1: swapping the form (pay the trial's 99 Kč for a quarterly checkout), a trial for an account that may not take
// it, or a discount the checkout did not carry grants nothing.
func TestFirstPayment_GrantsOnlyWhatWasBought(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "swap@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodQuarterly, Consent: true, Billing: testBilling})
	pi := paidInv(801, 921, 81, 99) // the trial form's price and item
	code := "PRO-T"
	pi.inv.Items = []fapi.Item{{Name: "trial", Code: &code, Price: 99, Count: 1, Type: "service"}}
	if out := e.applyFirst(t, st.Token, pi); out != "flagged" {
		t.Fatalf("form swap: %q", out)
	}
	var flag string
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 801`).Scan(&flag)
	if sub, _ := e.s.Subscription(p.UserID); sub != nil || flag != "amount_mismatch" {
		t.Fatalf("form swap granted: %+v flag %q", sub, flag)
	}
	// The right amount but another offer's item (monthly price paid for the quarterly checkout's amount ≤ it).
	q := e.customer(t, "swap2@example.com")
	st2, _ := e.s.CreateCheckout(q, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	pi2 := paidInv(802, 922, 82, 3990)
	other := "PRO-Q"
	pi2.inv.Items = []fapi.Item{{Name: "quarterly", Code: &other, Price: 3990, Count: 1, Type: "service"}}
	if out := e.applyFirst(t, st2.Token, pi2); out != "flagged" {
		t.Fatalf("item swap: %q", out)
	}
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 802`).Scan(&flag)
	if sub, _ := e.s.Subscription(q.UserID); sub != nil || flag != "offer_mismatch" {
		t.Fatalf("item swap granted: %+v flag %q", sub, flag)
	}
	// A trial checkout whose account is no longer eligible (email off at payment time).
	r := e.customer(t, "late-off@example.com")
	st3, _ := e.s.CreateCheckout(r, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Consent: true, Billing: testBilling})
	e.s.SetMailer(OffMailer{})
	if out := e.applyFirst(t, st3.Token, paidInv(803, 923, 83, 99)); out != "flagged" {
		t.Fatalf("trial while not eligible: %q", out)
	}
	e.s.SetMailer(&fakeMailer{})
	// A discount line on a checkout without a coupon.
	u := e.customer(t, "disc@example.com")
	st4, _ := e.s.CreateCheckout(u, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	pi4 := paidInv(804, 924, 84, 1990)
	lc := "LIVE-M"
	pi4.inv.Items = []fapi.Item{{Name: "m", Code: &lc, Price: 2490, Count: 1, Type: "service"}, {Name: "code", Price: -500, Count: 1, Type: "discount"}}
	if out := e.applyFirst(t, st4.Token, pi4); out != "flagged" {
		t.Fatalf("foreign discount: %q", out)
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

// subscribed gives p a paid live monthly subscription with provider_ref periodic (through applyFirstPayment).
func (e *billingEnv) subscribed(t *testing.T, p Principal, plan string, periodic, invoice int64, trial bool) *SubscriptionView {
	t.Helper()
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: plan, Period: PeriodMonthly, Trial: trial, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	co, _ := checkoutByToken(e.s.db, st.Token)
	e.applyFirst(t, st.Token, paidInv(invoice, periodic, 90, float64(co.amountDue)))
	sub, _ := e.s.Subscription(p.UserID)
	return sub
}

func (e *billingEnv) applyRenew(t *testing.T, pi paidInvoice) string {
	t.Helper()
	tx, _ := e.s.db.Begin()
	defer tx.Rollback()
	sub, err := subByProviderRef(tx, pi.periodic())
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := e.s.applyRenewal(tx, pi, sub)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	return out
}

func TestRenewal_ExtendsFromThePeriodEnd(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "renew@example.com")
	sub := e.subscribed(t, p, "live", 910, 1001, false)
	end := *sub.CurrentPeriodEnd
	e.clk.advance(31 * 24 * time.Hour) // paid a little after the end
	if out := e.applyRenew(t, paidInv(1002, 910, 90, 1990)); out != "applied" {
		t.Fatalf("outcome %q", out)
	}
	sub, _ = e.s.Subscription(p.UserID)
	if *sub.CurrentPeriodEnd != periodEnd(end, PeriodMonthly) || sub.State != StateActive {
		t.Fatalf("end %v, want end + 1 month from the old end (never from now)", time.UnixMilli(*sub.CurrentPeriodEnd))
	}
	var kind string
	var renewals int
	e.s.db.QueryRow(`SELECT kind FROM payments WHERE provider_invoice_id = 1002`).Scan(&kind)
	e.s.db.QueryRow(`SELECT renewals FROM subscriptions WHERE id = ?`, sub.ID).Scan(&renewals)
	if kind != "renewal" || renewals != 1 {
		t.Fatalf("kind %q renewals %d", kind, renewals)
	}
}

func TestRenewal_TrialConverts(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "convert@example.com")
	sub := e.subscribed(t, p, "pro", 911, 1101, true)
	trialEndAt := *sub.TrialEnd
	e.clk.advance(8 * 24 * time.Hour)
	e.applyRenew(t, paidInv(1102, 911, 90, 3990))
	sub, _ = e.s.Subscription(p.UserID)
	if sub.State != StateActive || *sub.CurrentPeriodEnd != periodEnd(trialEndAt, PeriodMonthly) || *sub.TrialEnd != trialEndAt {
		t.Fatalf("converted = %+v", sub)
	}
}

func TestRenewal_AppliesThePendingChange(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "down@example.com")
	sub := e.subscribed(t, p, "pro", 912, 1201, false)
	e.s.db.Exec(`UPDATE subscriptions SET pending_plan_id = ?, pending_period = 'monthly', pending_price = 1990 WHERE id = ?`,
		e.planID(t, "live"), sub.ID)
	e.clk.advance(31 * 24 * time.Hour)
	e.applyRenew(t, paidInv(1202, 912, 90, 1990))
	sub, _ = e.s.Subscription(p.UserID)
	var pending sql.NullInt64
	e.s.db.QueryRow(`SELECT pending_plan_id FROM subscriptions WHERE id = ?`, sub.ID).Scan(&pending)
	if sub.PlanName != "Live" || *sub.Price != 1990 || pending.Valid {
		t.Fatalf("pending change not applied: %+v pending %v", sub, pending)
	}
}

func TestRenewal_RecoversAFailedPayment(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "recover@example.com")
	sub := e.subscribed(t, p, "live", 913, 1301, false)
	e.s.db.Exec(`UPDATE subscriptions SET state = 'past_due' WHERE id = ?`, sub.ID)
	e.s.db.Exec(`INSERT INTO payments (user_id, subscription_id, kind, amount, status, provider_invoice_id, retries, created_at, updated_at)
		VALUES (?, ?, 'renewal', 1990, 'failed', 1302, 2, 1, 1)`, p.UserID, sub.ID)
	e.clk.advance(33 * 24 * time.Hour)
	e.applyRenew(t, paidInv(1302, 913, 90, 1990))
	var status string
	var n int
	e.s.db.QueryRow(`SELECT status, (SELECT COUNT(*) FROM payments WHERE provider_invoice_id = 1302) FROM payments WHERE provider_invoice_id = 1302`).Scan(&status, &n)
	sub, _ = e.s.Subscription(p.UserID)
	if status != "paid" || n != 1 || sub.State != StateActive {
		t.Fatalf("recovery: payment %q (%d rows), state %q", status, n, sub.State)
	}
}

func TestRenewal_OddMoney(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "late@example.com")
	sub := e.subscribed(t, p, "live", 914, 1401, false)
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = current_period_end WHERE id = ?`, sub.ID)
	e.clk.advance(31 * 24 * time.Hour)
	e.applyRenew(t, paidInv(1402, 914, 90, 1990))
	var flag string
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 1402`).Scan(&flag)
	sub2, _ := e.s.Subscription(p.UserID)
	if flag != "charged_after_cancel" || *sub2.CancelAt != *sub2.CurrentPeriodEnd {
		t.Fatalf("charged after cancel: flag %q, cancel_at must move to the new end", flag)
	}
	e.s.db.Exec(`UPDATE subscriptions SET state = 'expired', ended_at = 5 WHERE id = ?`, sub.ID)
	if out := e.applyRenew(t, paidInv(1403, 914, 90, 1990)); out != "flagged" {
		t.Fatalf("paid after end: %q", out)
	}
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = 1403`).Scan(&flag)
	if flag != "paid_after_end" {
		t.Fatalf("flag %q", flag)
	}
	if sub3, _ := e.s.Subscription(p.UserID); sub3 != nil {
		t.Fatal("a payment for an ended subscription must not grant")
	}
}

// I3: with payments on a past-due subscription stays entitled for at least 7 days (FAPI retries daily up to 5 times),
// whatever the grace_days setting says; a trial ends with the end of its last Prague day.
func TestPaidGraceIsAtLeastSevenDays(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.s.db.Exec(`UPDATE settings SET value = '1' WHERE key = 'grace_days'`)
	p := e.customer(t, "grace@example.com")
	sub := e.subscribed(t, p, "live", 960, 1601, false)
	e.s.db.Exec(`UPDATE subscriptions SET state = 'past_due' WHERE id = ?`, sub.ID)
	e.clk.advance(time.Duration(*sub.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond + 6*24*time.Hour)
	if got, _ := e.s.Subscription(p.UserID); got.State != StatePastDue || !got.Entitlements.Has(EntArbsLive) {
		t.Fatalf("6 days past due: %+v, want past due and still entitled", got)
	}
	e.clk.advance(2 * 24 * time.Hour)
	if got, _ := e.s.Subscription(p.UserID); got.State != StateExpired {
		t.Fatalf("8 days past due: %+v, want expired", got)
	}
	q := e.customer(t, "trialday@example.com")
	ts := e.subscribed(t, q, "pro", 961, 1602, true)
	if end := time.UnixMilli(*ts.TrialEnd).In(prague); end.Hour() != 23 || end.Minute() != 59 {
		t.Fatalf("trial ends %v, want the end of its last Prague day", end)
	}
}

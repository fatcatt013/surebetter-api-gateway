package accounts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func (e *billingEnv) subRowOf(t *testing.T, userID int64) subRow {
	t.Helper()
	sub, err := scanSub(e.s.db.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE user_id = ? AND ended_at IS NULL`, userID))
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func TestChange_UpgradeQuoteMatchesTheMockup(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, _ := e.paidSubscription(t, "up@example.com") // Live 1 990
	e.clk.advance(6 * 24 * time.Hour)
	sub := e.subRowOf(t, p.UserID)
	q, err := e.s.ChangeQuote(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil {
		t.Fatal(err)
	}
	left, total := daysBetween(e.s.nowMs(), sub.end.Int64), daysBetween(periodStartOf(sub), sub.end.Int64)
	want := proration(1990, 3990, left, total)
	if q.Kind != "upgrade" || q.When != "now" || q.DueNow != want.Due || q.Credit != want.Credit || q.Then != 3990 ||
		q.ThenFrom != *sv.CurrentPeriodEnd || q.DaysLeft != left || q.DaysTotal != total || q.DueNow <= 0 {
		t.Fatalf("quote = %+v, want %+v", q, want)
	}
}

func TestChange_UpgradePaidSwitchesNowAndEditsTheTemplate(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, pid := e.paidSubscription(t, "up2@example.com")
	e.clk.advance(6 * 24 * time.Hour)
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil {
		t.Fatal(err)
	}
	if res.Kind != "upgrade" || res.Checkout == nil || !strings.Contains(res.Checkout.PayURL, "/order-status-page/") {
		t.Fatalf("result = %+v", res)
	}
	if sub, _ := e.s.Subscription(p.UserID); sub.PlanName != "Live" {
		t.Fatal("not paid yet: the plan must not change")
	}
	path := res.Checkout.PayURL[strings.LastIndex(res.Checkout.PayURL, "/")+1:]
	if _, err := e.fake.PayPath(path); err != nil {
		t.Fatal(err)
	}
	sub, _ := e.s.Subscription(p.UserID)
	if sub.PlanName != "Full access" && sub.PlanName != "Pro" || *sub.Price != 3990 || !sub.Entitlements.Has(EntBots) {
		t.Fatalf("after the upgrade = %+v", sub)
	}
	e.s.RunTasksOnce()
	per, _ := e.s.pay.fapi.PeriodicInvoice(context.Background(), pid)
	tmpl, _ := e.s.pay.fapi.Invoice(context.Background(), per.Invoice)
	if tmpl.Total.Kc() != 3990 {
		t.Fatalf("template total %d: renewals must charge the new price", tmpl.Total.Kc())
	}
	var kind string
	e.s.db.QueryRow(`SELECT kind FROM payments WHERE checkout_id = (SELECT id FROM checkouts WHERE token = ?)`, res.Checkout.Token).Scan(&kind)
	if kind != "upgrade" {
		t.Fatalf("payment kind %q", kind)
	}
	// The same webhook again changes nothing (no double application).
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM payments WHERE kind = 'upgrade'`).Scan(&n)
	e.fake.PayPath(path)
	var n2 int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM payments WHERE kind = 'upgrade'`).Scan(&n2)
	if n != 1 || n2 != 1 {
		t.Fatalf("upgrade payments %d then %d", n, n2)
	}
}

func TestChange_UpgradeUnderpaidGrantsNothing(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "under@example.com")
	e.clk.advance(6 * 24 * time.Hour)
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil {
		t.Fatal(err)
	}
	// The checkout's amount due was raised after the invoice was made: the paid invoice no longer covers it.
	e.s.db.Exec(`UPDATE checkouts SET amount_due = amount_due + 500 WHERE token = ?`, res.Checkout.Token)
	path := res.Checkout.PayURL[strings.LastIndex(res.Checkout.PayURL, "/")+1:]
	e.fake.PayPath(path)
	sub, _ := e.s.Subscription(p.UserID)
	var flag, st string
	e.s.db.QueryRow(`SELECT flag FROM payments WHERE kind = 'upgrade'`).Scan(&flag)
	e.s.db.QueryRow(`SELECT status FROM checkouts WHERE token = ?`, res.Checkout.Token).Scan(&st)
	if sub.PlanName != "Live" || flag != "amount_mismatch" || st != "failed" {
		t.Fatalf("plan %s flag %q checkout %q: an underpaid upgrade grants nothing", sub.PlanName, flag, st)
	}
}

func TestChange_DowngradeAtRenewalAndKeep(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "down2@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.payCheckout(t, st)
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly})
	if err != nil || res.Kind != "downgrade" || res.When != "renewal" || res.Checkout != nil {
		t.Fatalf("downgrade = %+v, %v", res, err)
	}
	b, _ := e.s.Subscription(p.UserID)
	if b.PlanName == "Live" {
		t.Fatal("a downgrade waits for the renewal")
	}
	var pending int64
	e.s.db.QueryRow(`SELECT COALESCE(pending_plan_id, 0) FROM subscriptions WHERE id = ?`, b.ID).Scan(&pending)
	if pending != e.planID(t, "live") {
		t.Fatal("pending plan not stored")
	}
	if err := e.s.CancelPendingChange(p); err != nil {
		t.Fatal(err)
	}
	if err := e.s.CancelPendingChange(p); !errors.Is(err, ErrNothingPending) {
		t.Fatalf("second keep: %v", err)
	}
	var kinds []string
	rows, _ := e.s.db.Query(`SELECT kind FROM provider_tasks WHERE kind = 'update_template' ORDER BY id`)
	for rows.Next() {
		var k string
		rows.Scan(&k)
		kinds = append(kinds, k)
	}
	rows.Close()
	if strings.Join(kinds, ",") != "update_template,update_template" {
		t.Fatalf("tasks %v: edit the template, then revert it", kinds)
	}
}

func TestChange_TrialAndRefusals(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "trialchange@example.com")
	e.s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE id = ?`, p.UserID)
	free := e.customer(t, "freechange@example.com")
	if _, err := e.s.ChangeQuote(free, ChangeInput{Plan: "live", Period: PeriodMonthly}); !errors.Is(err, ErrNoSubscription) {
		t.Fatalf("no subscription: %v", err)
	}
	pp, _, pid := e.paidSubscription(t, "samechange@example.com")
	if _, err := e.s.ChangeQuote(pp, ChangeInput{Plan: "live", Period: PeriodMonthly}); !errors.Is(err, ErrSamePlan) {
		t.Fatalf("same plan: %v", err)
	}
	e.clk.advance(31 * 24 * time.Hour)
	e.fake.Fail(pid, false)
	if _, err := e.s.ChangeQuote(pp, ChangeInput{Plan: "pro", Period: PeriodMonthly}); !errors.Is(err, ErrPastDue) {
		t.Fatalf("past due: %v", err)
	}
}

func TestChange_EveryCouponIsLocked(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, _ := e.paidSubscription(t, "coupon@example.com")
	e.s.db.Exec(`INSERT INTO coupons (code, kind, value, duration, created_at, updated_at) VALUES ('EV', 'percent', 10, 'every', 1, 1)`)
	e.s.db.Exec(`UPDATE subscriptions SET coupon_id = (SELECT id FROM coupons WHERE code = 'EV') WHERE id = ?`, sv.ID)
	if _, err := e.s.ChangeQuote(p, ChangeInput{Plan: "pro", Period: PeriodMonthly}); !errors.Is(err, ErrCouponLocked) {
		t.Fatalf("every coupon: %v", err)
	}
}

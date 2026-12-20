package accounts

import (
	"errors"
	"testing"
	"time"
)

func TestAdminCancel_ImmediatelyWithUnusedRefundOnce(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, _ := e.paidSubscription(t, "admincancel@example.com")
	sub := e.subRowOf(t, p.UserID)
	e.clk.advance(10 * 24 * time.Hour)
	total, used := daysBetween(periodStartOf(sub), sub.end.Int64), daysBetween(periodStartOf(sub), e.s.nowMs())
	res, err := e.s.AdminCancel(a, p.UserID, AdminCancelInput{When: "now", Refund: "unused", Reason: "customer_request"})
	if err != nil || res.Refund == nil || res.Refund.Amount != withdrawalRefund(1990, used, total) || res.Refund.Status != "done" {
		t.Fatalf("admin cancel = %+v, %v", res, err)
	}
	if got, _ := e.s.Subscription(p.UserID); got != nil {
		t.Fatal("cancelled now: no current subscription")
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'subscription.cancelled' AND actor_kind = 'staff'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audit rows %d", n)
	}
}

// A cancel retried after the refund went through (the cancel itself failed once) refunds nothing more.
func TestAdminCancel_RetryDoesNotRefundTwice(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, _ := e.paidSubscription(t, "retrycancel@example.com")
	e.clk.advance(5 * 24 * time.Hour)
	if _, err := e.s.AdminCancel(a, p.UserID, AdminCancelInput{When: "now", Refund: "full", Reason: "customer_request"}); err != nil {
		t.Fatal(err)
	}
	// Put the subscription back as if the cancel had not committed.
	e.s.db.Exec(`UPDATE subscriptions SET ended_at = NULL, state = 'active' WHERE user_id = ?`, p.UserID)
	res, err := e.s.AdminCancel(a, p.UserID, AdminCancelInput{When: "now", Refund: "full", Reason: "customer_request"})
	if err != nil || res.Refund != nil {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM refunds WHERE status = 'done'`).Scan(&n)
	if n != 1 {
		t.Fatalf("done refunds %d, want 1", n)
	}
}

func TestAdminCancel_AtPeriodEnd(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, sub, _ := e.paidSubscription(t, "adminend@example.com")
	if _, err := e.s.AdminCancel(a, p.UserID, AdminCancelInput{When: "period_end", Reason: "customer_request"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.s.Subscription(p.UserID); *got.CancelAt != *sub.CurrentPeriodEnd {
		t.Fatalf("cancel_at = %v", got.CancelAt)
	}
}

func TestAdminChange_PaidNowAndAtRenewal(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, pid := e.paidSubscription(t, "adminchange@example.com")
	if _, err := e.s.ChangePlanPaid(a, p.UserID, e.planID(t, "pro"), "now", "goodwill"); err != nil {
		t.Fatal(err)
	}
	got, _ := e.s.Subscription(p.UserID)
	if got.PlanName == "Live" || *got.Price != 1990 {
		t.Fatalf("now, no charge: plan %s price %d (price stays locked)", got.PlanName, *got.Price)
	}
	if _, err := e.s.ChangePlanPaid(a, p.UserID, e.planID(t, "live"), "renewal", ""); err != nil {
		t.Fatal(err)
	}
	var pending int64
	e.s.db.QueryRow(`SELECT COALESCE(pending_plan_id, 0) FROM subscriptions WHERE id = ?`, got.ID).Scan(&pending)
	if pending != e.planID(t, "live") {
		t.Fatal("at renewal: pending plan not stored")
	}
	if _, err := e.s.ChangePlanPaid(a, p.UserID, 9999, "now", ""); err == nil {
		t.Fatal("unknown plan")
	}
	e.s.db.Exec(`INSERT INTO coupons (code, kind, value, duration, created_at, updated_at) VALUES ('EV', 'percent', 10, 'every', 1, 1)`)
	e.s.db.Exec(`UPDATE subscriptions SET coupon_id = (SELECT id FROM coupons WHERE code = 'EV') WHERE id = ?`, got.ID)
	if _, err := e.s.ChangePlanPaid(a, p.UserID, e.planID(t, "live"), "renewal", ""); !errors.Is(err, ErrCouponLocked) {
		t.Fatalf("every coupon at renewal: %v", err)
	}
	_ = pid
}

func TestDeleteAccount_WithPaidPlanStopsFAPI(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, pid := e.paidSubscription(t, "delete@example.com")
	if err := e.s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatalf("delete with a paid plan: %v (Decision 25: allowed)", err)
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("template %q after deletion", st)
	}
}

func TestExpiry_QueuesFAPIStop(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sub, pid := e.paidSubscription(t, "expire@example.com")
	// Paid grace is at least 7 days while payments are on: 6 days past the end the account is still entitled.
	e.clk.advance(time.Duration(daysBetween(e.s.nowMs(), *sub.CurrentPeriodEnd)+6) * 24 * time.Hour)
	if users, _ := e.s.ExpireDue(); len(users) != 0 {
		t.Fatalf("expired inside the paid grace: %v", users)
	}
	e.clk.advance(3 * 24 * time.Hour)
	if _, err := e.s.ExpireDue(); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("template %q after expiry", st)
	}
}

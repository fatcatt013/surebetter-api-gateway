package accounts

import (
	"testing"
	"time"
)

func TestReconcile_LostFirstPaymentWebhook(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.fake.SetHooksOff(true)
	p := e.customer(t, "lost@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.payCheckout(t, st) // customer closed the tab before the thank-you page; the webhook never came
	e.clk.advance(3 * time.Minute)
	e.s.ReconcileOnce()
	if sub, _ := e.s.Subscription(p.UserID); sub == nil || sub.State != StateActive {
		t.Fatalf("reconcile did not find the paid first invoice: %+v", sub)
	}
}

func TestReconcile_LostRenewalWebhook(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.paidSubscription(t, "lostrenew@example.com")
	e.fake.SetHooksOff(true)
	e.clk.advance(31 * 24 * time.Hour)
	e.fake.Renew(pid)
	e.s.ReconcileOnce()
	got, _ := e.s.Subscription(p.UserID)
	if *got.CurrentPeriodEnd != periodEnd(*sub.CurrentPeriodEnd, PeriodMonthly) {
		t.Fatal("reconcile did not apply the renewal")
	}
}

func TestReconcile_ExpiresOldPendingCheckouts(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "old@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.clk.advance(25 * time.Hour)
	e.s.ReconcileOnce()
	if v, _ := e.s.CheckoutStatus(p, st.Token); v.Status != "expired" {
		t.Fatalf("checkout after 25 h: %q", v.Status)
	}
}

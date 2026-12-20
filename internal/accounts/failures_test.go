package accounts

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// paidSubscription pays a live monthly checkout through the fake and returns the subscription and its periodic id.
func (e *billingEnv) paidSubscription(t *testing.T, email string) (Principal, *SubscriptionView, int64) {
	t.Helper()
	p := e.customer(t, email)
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st)
	sub, _ := e.s.Subscription(p.UserID)
	if sub == nil {
		t.Fatal("no subscription after paying")
	}
	var ref string
	e.s.db.QueryRow(`SELECT provider_ref FROM subscriptions WHERE id = ?`, sub.ID).Scan(&ref)
	pid, _ := strconv.ParseInt(ref, 10, 64)
	return p, sub, pid
}

func TestFailure_AlertMakesPastDueThenRecovers(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.paidSubscription(t, "fail@example.com")
	e.clk.advance(31 * 24 * time.Hour)
	inv, err := e.fake.Fail(pid, false)
	if err != nil {
		t.Fatal(err)
	}
	var status string
	var retries int
	e.s.db.QueryRow(`SELECT status, retries FROM payments WHERE provider_invoice_id = ?`, inv).Scan(&status, &retries)
	got, _ := e.s.Subscription(p.UserID)
	if status != "failed" || retries != 1 || got.State != StatePastDue {
		t.Fatalf("after 1st failure: payment %q retries %d state %q", status, retries, got.State)
	}
	e.fake.Fail(pid, false)
	var mails int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM email_log WHERE kind = 'payment_failed' AND user_id = ?`, p.UserID).Scan(&mails)
	e.s.db.QueryRow(`SELECT retries FROM payments WHERE provider_invoice_id = ?`, inv).Scan(&retries)
	if retries != 2 || mails != 1 {
		t.Fatalf("2nd failure: retries %d, payment_failed mails %d (one per invoice)", retries, mails)
	}
	if _, err := e.fake.Renew(pid); err != nil { // the bank lets the 3rd attempt through
		t.Fatal(err)
	}
	got, _ = e.s.Subscription(p.UserID)
	if got.State != StateActive || *got.CurrentPeriodEnd != periodEnd(*sub.CurrentPeriodEnd, PeriodMonthly) {
		t.Fatalf("recovered = %+v", got)
	}
}

func TestFailure_StoppedInGatewayIsFinal(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, _, pid := e.paidSubscription(t, "stop@example.com")
	inv, _ := e.fake.Fail(pid, true)
	var retries int
	var failure string
	e.s.db.QueryRow(`SELECT retries, failure FROM payments WHERE provider_invoice_id = ?`, inv).Scan(&retries, &failure)
	if retries != maxRetries || !strings.Contains(failure, "Stopped") {
		t.Fatalf("final failure: retries %d failure %q", retries, failure)
	}
}

func TestFailure_AlertReplayAndUnknownData(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sub, pid := e.paidSubscription(t, "replay@example.com")
	e.fake.SetHooksOff(true) // an issued renewal invoice exists, its alert not delivered yet
	e.fake.Fail(pid, false)
	e.fake.SetHooksOff(false)
	a := fapiAlert{ID: 77, Type: "recurring-failed-to-charge", Data: map[string]any{"periodic_invoice_id": float64(pid)}}
	if out, err := e.s.processAlert(a); err != nil || out != "applied" {
		t.Fatalf("periodic-only data: %q %v", out, err)
	}
	e.s.recordProviderEvent("alert", "77", 200, "applied", nil)
	if out, _ := e.s.processAlert(a); out != "duplicate" {
		t.Fatalf("same alert id again: %q", out)
	}
	if out, _ := e.s.processAlert(fapiAlert{ID: 78, Type: "something-else"}); out != "ignored" {
		t.Fatalf("other alert type: %q", out)
	}
	if out, _ := e.s.processAlert(fapiAlert{ID: 79, Type: "recurring-failed-to-charge", Data: map[string]any{"foo": 1}}); out != "unmatched" {
		t.Fatalf("data without ids: %q", out)
	}
	_ = sub
}

func TestPayLink(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, pid := e.paidSubscription(t, "link@example.com")
	e.fake.Fail(pid, false)
	if _, err := e.s.MyPayLink(p); !errors.Is(err, ErrPayLinkUnavailable) {
		t.Fatalf("renewal invoice without a path: %v", err)
	}
	q, _, pid2 := e.paidSubscription(t, "link2@example.com")
	e.fake.SetRenewalPaths(true)
	e.fake.Fail(pid2, false)
	link, err := e.s.MyPayLink(q)
	if err != nil || !strings.HasPrefix(link, e.api.URL+"/order-status-page/") {
		t.Fatalf("pay link %q, %v", link, err)
	}
	if _, err := e.s.MyPayLink(e.customer(t, "none@example.com")); !errors.Is(err, ErrNothingPending) {
		t.Fatalf("nothing to pay: %v", err)
	}
}

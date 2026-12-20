package accounts

import (
	"strconv"
	"testing"
	"time"
)

// TestCP4_Rehearsal walks one customer through every money event against the fake FAPI over real webhooks.
func TestCP4_Rehearsal(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.s.SetMailer(LogMailer{})
	p := e.customer(t, "cp4@example.com")
	if _, err := e.s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE id = ?`, p.UserID); err != nil {
		t.Fatal(err)
	}

	q, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true})
	if err != nil || !q.Trial {
		t.Fatalf("1 quote with trial: %+v %v", q, err)
	}
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatalf("1 checkout: %v", err)
	}
	e.payCheckout(t, st)
	sub, _ := e.s.Subscription(p.UserID)
	if sub == nil || sub.State != StateTrialing {
		t.Fatalf("2 trial: %+v", sub)
	}
	var ref string
	e.s.db.QueryRow(`SELECT provider_ref FROM subscriptions WHERE id = ?`, sub.ID).Scan(&ref)
	pid, err := strconv.ParseInt(ref, 10, 64)
	if err != nil {
		t.Fatalf("provider ref %q", ref)
	}
	if m, _ := e.s.Metrics("30d"); m.Trialing != 1 || m.Paying != 0 || m.MRR != 0 {
		t.Fatalf("2 metrics while trialing: %+v", m)
	}

	e.clk.advance(8 * 24 * time.Hour)
	if _, err := e.fake.Renew(pid); err != nil { // 3 trial converts
		t.Fatal(err)
	}
	if sub, _ = e.s.Subscription(p.UserID); sub.State != StateActive || *sub.Price != 3990 {
		t.Fatalf("3 conversion: %+v", sub)
	}
	e.clk.advance(30 * 24 * time.Hour)
	if _, err := e.fake.Fail(pid, false); err != nil { // 4 failure → past due
		t.Fatal(err)
	}
	if sub, _ = e.s.Subscription(p.UserID); sub.State != StatePastDue {
		t.Fatalf("4 past due: %s", sub.State)
	}
	if o, _ := e.s.Overview("30d"); !hasKind(o, "past_due") {
		t.Fatalf("4 attention: %v", attentionKinds(o))
	}
	if _, err := e.fake.Renew(pid); err != nil { // 5 recovered
		t.Fatal(err)
	}
	if sub, _ = e.s.Subscription(p.UserID); sub.State != StateActive {
		t.Fatalf("5 recovered: %s", sub.State)
	}
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatalf("6 downgrade at renewal: %v", err)
	}
	e.s.RunTasksOnce()
	e.clk.advance(31 * 24 * time.Hour)
	if _, err := e.fake.Renew(pid); err != nil {
		t.Fatal(err)
	}
	if sub, _ = e.s.Subscription(p.UserID); sub.PlanName != "Live" || *sub.Price != 1990 {
		t.Fatalf("6 downgrade applied: %+v", sub)
	}
	if _, err := e.s.RefundPayment(owner, paymentOf(t, e, p.UserID), RefundInput{Amount: 200, Reason: "service_issue"}); err != nil { // 7
		t.Fatalf("7 refund: %v", err)
	}
	e.s.RunTasksOnce() // the credit note
	if _, err := e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"}); err != nil {
		t.Fatalf("8 cancel: %v", err)
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("8 template %q", st)
	}
	e.clk.advance(32 * 24 * time.Hour)
	e.s.ExpireDue()
	if sub, _ = e.s.Subscription(p.UserID); sub != nil {
		t.Fatalf("9 ended: %+v", sub)
	}
	v, err := e.s.MyBilling(p)
	if err != nil {
		t.Fatal(err)
	}
	var credit int
	for _, r := range v.Invoices {
		if r.Kind == "credit_note" {
			credit++
		}
	}
	if len(v.Invoices) < 5 || credit != 1 {
		t.Fatalf("10 documents: %+v", v.Invoices)
	}
	// nothing odd is left behind for staff
	o, _ := e.s.Overview("30d")
	for _, r := range o.Attention {
		if r.UserID == p.UserID && r.Kind != "free_ending" {
			t.Fatalf("11 needs attention after a clean run: %+v", r)
		}
	}
	if h, _ := e.s.webhookHealth(e.s.db); h.Failing {
		t.Fatalf("11 webhooks failing: %+v", h)
	}
	e.s.RunTasksOnce() // expiry queued its own FAPI stops
	var open int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE status IN ('queued', 'running', 'failed')`).Scan(&open)
	if open != 0 {
		t.Fatalf("11 provider tasks left: %d", open)
	}
}

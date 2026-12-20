package accounts

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func attentionKinds(o Overview) []string {
	var k []string
	for _, r := range o.Attention {
		k = append(k, r.Kind)
	}
	return k
}

func hasKind(o Overview, kind string) bool {
	for _, r := range o.Attention {
		if r.Kind == kind {
			return true
		}
	}
	return false
}

func TestMetrics_MRRPayingTrialingChurn(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.paidSubscription(t, "m1@example.com") // live 1 990 monthly
	p := e.customer(t, "m2@example.com")
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodQuarterly, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st) // pro quarterly 10 170 → 3 390 a month
	e.s.SetMailer(LogMailer{})
	tr := e.customer(t, "m3@example.com")
	e.s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE id = ?`, tr.UserID)
	st, err = e.s.CreateCheckout(tr, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st)
	if err := e.s.SnapshotMRR(); err != nil {
		t.Fatal(err)
	}
	e.s.db.Exec(`UPDATE mrr_snapshots SET day = '2000-01-01'`) // at or before the range start (Decision 26)
	m, err := e.s.Metrics("30d")
	if err != nil || m.MRR != 1990+3390 || m.Paying != 2 || m.Trialing != 1 || m.Payments != "on" {
		t.Fatalf("metrics = %+v, %v", m, err)
	}
	e.clk.advance(24 * time.Hour)
	if _, err := e.s.Withdraw(p); err != nil {
		t.Fatal(err)
	}
	m, _ = e.s.Metrics("30d")
	if m.Churn == nil || *m.Churn != 0.5 || m.MRR != 1990 {
		t.Fatalf("after one of two paying left: churn %v mrr %d", m.Churn, m.MRR)
	}
	if len(m.Chart) != 12 || m.Chart[11].MRR != 1990 {
		t.Fatalf("chart = %+v", m.Chart)
	}
}

// An expired trial never paid a plan: it is not churn.
func TestMetrics_ExpiredTrialIsNotChurn(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.s.SetMailer(LogMailer{})
	e.paidSubscription(t, "stay@example.com")
	tr := e.customer(t, "trial@example.com")
	e.s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE id = ?`, tr.UserID)
	st, _ := e.s.CreateCheckout(tr, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Consent: true, Billing: testBilling})
	e.payCheckout(t, st)
	e.s.SnapshotMRR()
	e.s.db.Exec(`UPDATE mrr_snapshots SET day = '2000-01-01'`)
	e.s.db.Exec(`UPDATE subscriptions SET state = 'expired', ended_at = ? WHERE user_id = ?`, e.s.nowMs(), tr.UserID)
	m, _ := e.s.Metrics("30d")
	if m.Churn == nil || *m.Churn != 0 {
		t.Fatalf("an unconverted trial counted as churn: %v", m.Churn)
	}
}

// The tallies use the effective grace (at least 7 days while payments are on), not the raw setting.
func TestMetrics_UseEffectiveGraceEverywhere(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sub, pid := e.paidSubscription(t, "grace@example.com")
	e.clk.advance(time.Duration(*sub.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - time.Hour)
	e.fake.Fail(pid, false)
	// 6 days after the period end: past the stored grace_days (5) but inside the 7 days payments enforce
	e.clk.advance(6*24*time.Hour + 2*time.Hour)
	m, _ := e.s.Metrics("30d")
	if m.MRR != 1990 || m.Paying != 1 {
		t.Fatalf("metrics ignore the effective grace: %+v", m)
	}
	plans, _ := e.s.ListPlans()
	for _, p := range plans {
		if p.Slug == "live" && (p.Subscribers != 1 || p.MRR != 1990) {
			t.Fatalf("plan tally ignores the effective grace: %+v", p)
		}
	}
	page, _ := e.s.ListPayments(PaymentFilter{Range: "30d"})
	if page.Tiles.PastDue != 1 {
		t.Fatalf("payments tile past due = %d", page.Tiles.PastDue)
	}
	if !hasKind(mustOverview(t, e), "past_due") {
		t.Fatal("past_due attention row missing inside the effective grace")
	}
}

func mustOverview(t *testing.T, e *billingEnv) Overview {
	t.Helper()
	o, err := e.s.Overview("30d")
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOverview_MoneyAttentionAndFunnel(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, _, pid := e.paidSubscription(t, "att@example.com")
	e.fake.Fail(pid, false)
	o := mustOverview(t, e)
	if o.Money == nil || o.Money.FailedPayments != 1 {
		t.Fatalf("overview money = %+v", o.Money)
	}
	if !hasKind(o, "past_due") {
		t.Fatalf("attention kinds %v", attentionKinds(o))
	}
	if o.Funnel.PaidOrTrial != 1 {
		t.Fatalf("funnel paid or trial %d", o.Funnel.PaidOrTrial)
	}
	if !strings.Contains(string(mustJSON(t, o.Funnel)), `"paid_or_trial":1`) {
		t.Fatal("funnel JSON misses paid_or_trial")
	}
}

func TestOverview_MoneyAttentionRows(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "rows@example.com")
	pay := paymentOf(t, e, p.UserID)
	now := e.s.nowMs()
	// every payment flag is its own row, resolved by a done refund
	for i, flag := range []string{"amount_mismatch", "offer_mismatch", "paid_after_end", "charged_after_cancel", "double_purchase", "unmatched"} {
		if _, err := e.s.db.Exec(`INSERT INTO payments (user_id, kind, amount, status, provider_invoice_id, invoice_no, flag, created_at, paid_at, updated_at)
			VALUES (?, 'first', 100, 'paid', ?, 'X', ?, ?, ?, ?)`, p.UserID, 9000+i, flag, now, now, now); err != nil {
			t.Fatal(err)
		}
	}
	// a refund unknown, one stuck requesting for > 2 min, one requesting for less (not a row), a failed task, a failing webhook
	e.s.db.Exec(`INSERT INTO refunds (payment_id, user_id, kind, amount, reason, status, created_at, updated_at) VALUES (?, ?, 'staff', 10, 'other', 'unknown', ?, ?)`, pay, p.UserID, now, now)
	e.s.db.Exec(`INSERT INTO refunds (payment_id, user_id, kind, amount, reason, status, created_at, updated_at) VALUES (?, ?, 'staff', 20, 'other', 'requesting', ?, ?)`, pay, p.UserID, now-3*60_000, now-3*60_000)
	e.s.db.Exec(`INSERT INTO refunds (payment_id, user_id, kind, amount, reason, status, created_at, updated_at) VALUES (?, ?, 'staff', 30, 'other', 'requesting', ?, ?)`, pay, p.UserID, now-30_000, now-30_000)
	e.s.db.Exec(`INSERT INTO provider_tasks (kind, status, attempts, next_attempt_at, last_error, created_at, updated_at) VALUES ('suspend', 'failed', 6, ?, 'boom', ?, ?)`, now, now, now)
	e.s.recordProviderEvent("paid", "1", 500, "", errTest)
	o := mustOverview(t, e)
	count := map[string]int{}
	for _, r := range o.Attention {
		count[r.Kind]++
	}
	for _, k := range []string{"amount_mismatch", "offer_mismatch", "paid_after_end", "charged_after_cancel", "double_purchase", "unmatched",
		"provider_task_failed", "provider_webhook_failing"} {
		if count[k] != 1 {
			t.Fatalf("kind %s rows %d; all %v", k, count[k], attentionKinds(o))
		}
	}
	if count["refund_unknown"] != 2 {
		t.Fatalf("refund_unknown rows %d (unknown + requesting > 2 min), kinds %v", count["refund_unknown"], attentionKinds(o))
	}
	for _, r := range o.Attention {
		if r.Kind == "refund_unknown" && (r.PaymentID != pay || r.RefundID == 0) {
			t.Fatalf("refund row needs the payment link: %+v", r)
		}
		if strings.HasPrefix(r.Kind, "amount") && r.PaymentID == 0 {
			t.Fatalf("flagged row needs its payment id: %+v", r)
		}
	}
	// a done refund resolves a flagged payment's row
	var flagged int64
	e.s.db.QueryRow(`SELECT id FROM payments WHERE flag = 'unmatched'`).Scan(&flagged)
	e.s.db.Exec(`INSERT INTO refunds (payment_id, user_id, kind, amount, reason, status, created_at, updated_at) VALUES (?, ?, 'staff', 100, 'other', 'done', ?, ?)`, flagged, p.UserID, now, now)
	if hasKind(mustOverview(t, e), "unmatched") {
		t.Fatal("a refunded flagged payment must leave Needs attention")
	}
	if n, err := e.s.Attention(); err != nil || n == 0 {
		t.Fatalf("menu count %d %v", n, err)
	}
}

var errTest = errors.New("webhook down")

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSweep_WritesOneSnapshotADayRefreshedHourly(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.paidSubscription(t, "snap@example.com")
	count := func() (n int, mrr int64) {
		e.s.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(mrr), 0) FROM mrr_snapshots`).Scan(&n, &mrr)
		return
	}
	e.s.SweepOnce()
	if n, mrr := count(); n != 1 || mrr != 1990 {
		t.Fatalf("after the first sweep: %d rows, mrr %d", n, mrr)
	}
	e.paidSubscription(t, "snap2@example.com")
	e.s.SweepOnce() // within the hour: kept
	if n, mrr := count(); n != 1 || mrr != 1990 {
		t.Fatalf("within the hour: %d rows, mrr %d", n, mrr)
	}
	e.clk.advance(2 * time.Hour)
	e.s.SweepOnce() // the day's row is refreshed, not duplicated
	if n, mrr := count(); n != 1 || mrr != 3980 {
		t.Fatalf("after two hours: %d rows, mrr %d", n, mrr)
	}
}

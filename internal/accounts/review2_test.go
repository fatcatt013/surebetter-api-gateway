package accounts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
	"github.com/surebetter/api-gateway/internal/fapi/fake"
)

// proformaForm turns live-monthly into a proforma form: FAPI issues the tax document when the proforma is paid and
// sends "paid" for the document first (review 2, C2).
func (e *billingEnv) proformaForm() {
	f := testForms[3]
	f.Proforma = true
	e.fake.SetForm(f)
}

func (e *billingEnv) countPayments(t *testing.T, userID int64) int {
	t.Helper()
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM payments WHERE user_id = ?`, userID).Scan(&n)
	return n
}

func TestReview2C2_ProformaChildFirstAppliesOnce(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.proformaForm()
	p := e.customer(t, "pf-child@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	res := e.payCheckout(t, st)
	if res.DocumentID == 0 {
		t.Fatal("the fake issued no tax document")
	}
	var subs int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ?`, p.UserID).Scan(&subs)
	if n := e.countPayments(t, p.UserID); n != 1 || subs != 1 {
		t.Fatalf("payments %d subscriptions %d: a proforma and its tax document are one payment", n, subs)
	}
	var inv, doc int64
	e.s.db.QueryRow(`SELECT provider_invoice_id, COALESCE(provider_document_id, 0) FROM payments WHERE user_id = ?`, p.UserID).Scan(&inv, &doc)
	if inv != res.InvoiceID || doc != res.DocumentID {
		t.Fatalf("payment keyed on %d (document %d), want the proforma %d with its document %d", inv, doc, res.InvoiceID, res.DocumentID)
	}
	for _, id := range []int64{res.DocumentID, res.InvoiceID} {
		if out, err := e.s.processInvoice(id); err != nil || out != "duplicate" {
			t.Fatalf("replay %d: %q %v", id, out, err)
		}
	}
}

func TestReview2C2_ReconcileNewestFirstAppliesOnce(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.proformaForm()
	e.fake.SetHooksOff(true)
	p := e.customer(t, "pf-rec@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.payCheckout(t, st)
	e.clk.advance(3 * time.Minute)
	e.s.ReconcileOnce() // lists the paid invoices newest first: the tax document, then the proforma
	if n := e.countPayments(t, p.UserID); n != 1 {
		t.Fatalf("payments %d after the reconcile, want 1", n)
	}
	if sub, _ := e.s.Subscription(p.UserID); sub == nil || sub.State != StateActive {
		t.Fatalf("subscription %+v", sub)
	}
}

// The twin check alone (applyPaid, no fetch): the child recorded first, then its proforma with that child known.
func TestReview2C2_TwinCheckKnowsTheChild(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "pf-twin@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	code := "LIVE-M"
	items := []fapi.Item{{Name: "m", Code: &code, Price: 1990, Count: 1, Type: "service"}}
	field := []fapi.CustomField{{ID: testCheckoutField, Value: st.Token}}
	child := paidInvoice{inv: fapi.Invoice{ID: 9202, Number: "20260019", Type: "invoice", Paid: true, Client: 5, Total: 1990,
		Parent: i64p(9201), PeriodicInvoice: i64p(960), Items: items, CustomFields: field}, docID: 9202, docNo: "20260019"}
	if out, _, err := e.s.applyPaid(child); err != nil || out != "applied" {
		t.Fatalf("child: %q %v", out, err)
	}
	proforma := paidInvoice{inv: fapi.Invoice{ID: 9201, Number: "P9", Type: "proforma", Paid: true, Client: 5, Total: 1990,
		PeriodicInvoice: i64p(960), Items: items, CustomFields: field}, docID: 9202, docNo: "20260019"}
	if out, _, err := e.s.applyPaid(proforma); err != nil || out != "duplicate" {
		t.Fatalf("its proforma: %q %v (must not apply again)", out, err)
	}
	if n := e.countPayments(t, p.UserID); n != 1 {
		t.Fatalf("payments %d", n)
	}
}

var _ = fake.Form{}

// mapLiveQuarterly also maps live's quarterly offer (5 070 Kč).
func (e *billingEnv) mapLiveQuarterly(t *testing.T) {
	t.Helper()
	if _, err := e.s.SetPlanOffers(Actor{Email: "owner@example.com", Role: StaffOwner}, e.planID(t, "live"), []OfferInput{
		{Kind: "monthly", FormID: 201, FormPath: "live-monthly", ItemCode: "LIVE-M"},
		{Kind: "quarterly", FormID: 202, FormPath: "live-quarterly", ItemCode: "LIVE-Q"},
	}); err != nil {
		t.Fatal(err)
	}
}

// pragueDay is ms's Prague day as FAPI's automatic_charge_date.
func pragueDay(ms int64) string { return time.UnixMilli(ms).In(prague).Format("2006-01-02") }

// trialSub pays a pro monthly trial (8 days, 99 Kč) and returns it with its periodic invoice id.
func (e *billingEnv) trialSub(t *testing.T, email string) (Principal, *SubscriptionView, int64) {
	t.Helper()
	e.s.SetMailer(LogMailer{})
	p := e.customer(t, email)
	e.s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE id = ?`, p.UserID)
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st)
	sub, _ := e.s.Subscription(p.UserID)
	if sub == nil || sub.State != StateTrialing {
		t.Fatalf("trial = %+v", sub)
	}
	return p, sub, e.subRowOf(t, p.UserID).periodicID()
}

func (e *billingEnv) payFlag(t *testing.T, invoice int64) string {
	t.Helper()
	var flag string
	if err := e.s.db.QueryRow(`SELECT flag FROM payments WHERE provider_invoice_id = ?`, invoice).Scan(&flag); err != nil {
		t.Fatal(err)
	}
	return flag
}

// C1, the reviewer's case: a trial's conversion invoice is already issued (8 days, issued 7 days before the end) when
// the customer switches monthly → quarterly. The issued invoice is edited (its charge is days away) and the renewal
// applies the change only because the paid invoice charged the quarterly price.
func TestReview2C1_TrialChangeEditsTheIssuedInvoice(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.trialSub(t, "c1-trial@example.com")
	e.clk.advance(24 * time.Hour)
	open, err := e.fake.IssueNext(pid, pragueDay(*sub.TrialEnd))
	if err != nil {
		t.Fatal(err)
	}
	q, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodQuarterly})
	if err != nil {
		t.Fatal(err)
	}
	if q.When != "conversion" || q.Deferred || q.EffectiveAt != *sub.TrialEnd {
		t.Fatalf("quote = %+v: the conversion invoice can still be edited", q.ChangeQuote)
	}
	e.s.RunTasksOnce()
	if total, _ := e.fake.InvoiceTotal(open); total != 10170 {
		t.Fatalf("issued conversion invoice charges %d, want the quarterly 10 170", total)
	}
	e.clk.advance(time.Duration(*sub.TrialEnd-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.period != PeriodQuarterly || got.price != 10170 || got.pendingPeriod.Valid || e.payFlag(t, inv) != "" {
		t.Fatalf("after conversion: %+v flag %q", got, e.payFlag(t, inv))
	}
}

// C1: the issued conversion invoice was NOT edited (the task never ran): the renewal charged the monthly price, so the
// subscription converts monthly at 3 990, keeps the quarterly change for the next renewal and flags the payment.
func TestReview2C1_TrialChangeNotChargedStaysMonthly(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.trialSub(t, "c1-trial2@example.com")
	e.clk.advance(24 * time.Hour)
	e.fake.IssueNext(pid, pragueDay(*sub.TrialEnd))
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodQuarterly}); err != nil {
		t.Fatal(err)
	}
	e.s.db.Exec(`DELETE FROM provider_tasks`) // FAPI was never told
	e.clk.advance(time.Duration(*sub.TrialEnd-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.period != PeriodMonthly || got.price != 3990 || got.end.Int64 != renewEnd(*sub.TrialEnd, *sub.TrialEnd, PeriodMonthly) {
		t.Fatalf("converted as %s at %d until %d: 3 990 Kč buys one month", got.period, got.price, got.end.Int64)
	}
	if !got.pendingPeriod.Valid || got.pendingPeriod.String != PeriodQuarterly || e.payFlag(t, inv) != "change_not_charged" {
		t.Fatalf("pending %+v flag %q: keep the change and flag the payment", got.pendingPeriod, e.payFlag(t, inv))
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE kind = 'update_template' AND status = 'queued'`).Scan(&n)
	if n == 0 {
		t.Fatal("the template edit is queued again so the next invoice charges the change")
	}
}

// C1: a period change inside the last 7 days, with the next invoice already issued and charged tomorrow: the change
// is deferred one renewal (said in the quote), the issued invoice renews the current period unflagged, the one after
// it carries the change.
func TestReview2C1_ChangeInsideTheWindowIsDeferred(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.mapLiveQuarterly(t)
	p, sv, pid := e.paidSubscription(t, "c1-window@example.com") // live monthly 1 990
	end := *sv.CurrentPeriodEnd
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 36*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	q, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodQuarterly})
	if err != nil {
		t.Fatal(err)
	}
	sub := e.subRowOf(t, p.UserID)
	next := renewEnd(sub.firstPaid.Int64, end, PeriodMonthly)
	if !q.Deferred || q.EffectiveAt != next || q.ThenFrom != next {
		t.Fatalf("quote = %+v, want deferred to %d", q.ChangeQuote, next)
	}
	e.s.RunTasksOnce()
	if total, _ := e.fake.InvoiceTotal(open); total != 1990 {
		t.Fatalf("the issued invoice was edited to %d: a deferred change leaves it alone", total)
	}
	e.clk.advance(48 * time.Hour)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.period != PeriodMonthly || got.end.Int64 != next || !got.pendingPeriod.Valid || e.payFlag(t, inv) != "" {
		t.Fatalf("1st renewal: %+v flag %q (deferred: current period, no flag)", got, e.payFlag(t, inv))
	}
	e.clk.advance(time.Duration(next-e.s.nowMs()) * time.Millisecond)
	inv2, _ := e.fake.Renew(pid)
	got = e.subRowOf(t, p.UserID)
	if got.period != PeriodQuarterly || got.price != 5070 || got.pendingPeriod.Valid || e.payFlag(t, inv2) != "" {
		t.Fatalf("2nd renewal: %+v flag %q (the change applies)", got, e.payFlag(t, inv2))
	}
}

// C1 in reverse: a downgrade's renewal invoice still charged the old, higher price: the customer keeps the plan paid for.
func TestReview2C1_DowngradeNotChargedKeepsThePaidPlan(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "c1-down@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.payCheckout(t, st)
	sub := e.subRowOf(t, p.UserID)
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	e.s.db.Exec(`DELETE FROM provider_tasks`)
	e.clk.advance(time.Duration(sub.end.Int64-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(sub.periodicID())
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "pro") || got.price != 3990 || e.payFlag(t, inv) != "change_not_charged" {
		t.Fatalf("plan %d price %d flag %q: 3 990 Kč paid for Pro", got.planID, got.price, e.payFlag(t, inv))
	}
}

// I4: a renewal that charged something else than the locked price is granted and flagged amount_mismatch.
func TestReview2I4_RenewalAmountMismatchFlagged(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "i4@example.com")
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - 24*time.Hour)
	open, _ := e.fake.IssueNext(pid, "")
	ctx, cancel := fapiCtx()
	inv, _ := e.s.pay.fapi.Invoice(ctx, open)
	e.s.pay.fapi.UpdateItem(ctx, inv.Items[0].ID, inv.Items[0].Name, 990, "")
	cancel()
	e.clk.advance(24 * time.Hour)
	e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.end.Int64 <= *sv.CurrentPeriodEnd || e.payFlag(t, open) != "amount_mismatch" {
		t.Fatalf("end %d flag %q: granted and flagged", got.end.Int64, e.payFlag(t, open))
	}
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	found := false
	for _, r := range rows {
		found = found || r.Kind == "amount_mismatch"
	}
	if !found {
		t.Fatal("amount_mismatch not in Needs attention")
	}
}

// flaky fails the next n periodic status writes (suspend / activate) like a FAPI outage.
type flaky struct {
	billingProvider
	statusFails int
	statuses    []string // every status write that reached FAPI
}

func (f *flaky) SetPeriodicStatus(ctx context.Context, id int64, status string) (fapi.PeriodicInvoice, error) {
	if f.statusFails > 0 {
		f.statusFails--
		return fapi.PeriodicInvoice{}, errors.New("fapi: HTTP 503")
	}
	f.statuses = append(f.statuses, status)
	return f.billingProvider.SetPeriodicStatus(ctx, id, status)
}

// I2: cancel → the suspend fails → resume → the old suspend retries: it must not undo the resume.
func TestReview2I2_OldSuspendNeverUndoesAResume(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, pid := e.paidSubscription(t, "i2@example.com")
	f := &flaky{billingProvider: e.s.pay.fapi, statusFails: 1}
	e.s.pay.fapi = f
	if _, err := e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce() // the suspend fails and waits 30 s
	if _, err := e.s.ResumeSubscription(p); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce() // the activate waits behind the suspend
	e.clk.advance(time.Minute)
	e.s.RunTasksOnce()
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "active" {
		t.Fatalf("template %q after cancel, failed suspend, resume (writes %v): the newer choice wins", st, f.statuses)
	}
	var open int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE status <> 'done'`).Scan(&open)
	if open != 0 || len(f.statuses) != 1 || f.statuses[0] != "active" {
		t.Fatalf("tasks left %d, writes %v: the stale suspend is a no-op", open, f.statuses)
	}
}

// I2: a later template edit of a subscription waits while an earlier one is queued, running or failed (the order
// rule of review 3, N2: stop and start tasks never wait).
func TestReview2I2_TasksOfASubscriptionRunInOrder(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sv, pid := e.paidSubscription(t, "i2order@example.com")
	e.s.RunTasksOnce()
	e.s.db.Exec(`DELETE FROM provider_tasks`)
	e.s.queueTask(e.s.db, "update_template", sv.ID, map[string]any{"periodic": pid})
	e.s.queueTask(e.s.db, "set_period", sv.ID, map[string]any{"periodic": pid})
	e.s.db.Exec(`UPDATE provider_tasks SET status = 'failed' WHERE kind = 'update_template'`)
	if n := e.s.RunTasksOnce(); n != 0 {
		t.Fatalf("ran %d: set_period waits behind the failed template edit", n)
	}
	var taskID int64
	e.s.db.QueryRow(`SELECT id FROM provider_tasks WHERE kind = 'update_template'`).Scan(&taskID)
	if err := e.s.RetryProviderTask(Actor{Email: "owner@example.com", Role: StaffOwner}, taskID); err != nil {
		t.Fatal(err)
	}
	if n := e.s.RunTasksOnce(); n != 2 {
		t.Fatalf("ran %d after the retry, want 2", n)
	}
}

// I1: a task a crash left running is put back after 2 minutes, shown meanwhile, and a stale running suspend is not
// "ours" for a FAPI-side resume.
func TestReview2I1_StaleRunningTasksAreRequeued(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "i1@example.com")
	e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"})
	e.s.db.Exec(`UPDATE provider_tasks SET status = 'running', updated_at = ?`, e.s.nowMs())
	e.clk.advance(3 * time.Minute)
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	found := false
	for _, r := range rows {
		found = found || (r.Kind == "provider_task_failed" && r.TaskID != 0)
	}
	if !found {
		t.Fatalf("stale running task not in Needs attention: %+v", rows)
	}
	// The customer resumed on FAPI's page meanwhile (template active): our crashed suspend is not "ours" any more.
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = cancel_at WHERE id = ?`, sv.ID)
	if out, err := e.s.processFormAction("resumed", pid); err != nil || out != "applied" {
		t.Fatalf("FAPI-side resume with a stale running suspend: %q %v", out, err)
	}
	e.s.RunTasksOnce()
	var left int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE status = 'running'`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d tasks still running after a pass", left)
	}
}

// Minor 3: a refund request runs only its own credit note, never the whole task queue.
func TestReview2M3_RefundRunsOnlyItsCreditNote(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, pid := e.paidSubscription(t, "m3@example.com")
	e.s.queueTask(e.s.db, "suspend", 0, map[string]any{"periodic": pid})
	r, err := e.s.RefundPayment(a, paymentOf(t, e, p.UserID), RefundInput{Amount: 100, Reason: "service_issue"})
	if err != nil {
		t.Fatal(err)
	}
	if r, _ = e.s.refundView(r.ID); r.CreditNoteNo == "" {
		t.Fatal("the refund's credit note is made at once")
	}
	var st string
	e.s.db.QueryRow(`SELECT status FROM provider_tasks WHERE kind = 'suspend'`).Scan(&st)
	if st != "queued" || e.periodicStatus(t, pid) != "active" {
		t.Fatalf("unrelated suspend task %q: a refund request must not run the queue", st)
	}
}

// I3: a cancel inside the 7-day window cancelled the issued renewal invoice; a resume issues the next one again.
func TestReview2I3_ResumeIssuesTheCancelledRenewalAgain(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "i3@example.com")
	end := *sv.CurrentPeriodEnd
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 72*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"})
	e.s.RunTasksOnce()
	if _, cancelled := e.fake.InvoiceTotal(open); !cancelled {
		t.Fatal("the cancel did not cancel the issued renewal invoice")
	}
	if _, err := e.s.ResumeSubscription(p); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	e.s.RunTasksOnce()
	if got := e.fake.CreatedNext(); len(got) != 1 {
		t.Fatalf("create-next-invoice calls %v, want 1", got)
	}
	e.clk.advance(72 * time.Hour)
	if _, err := e.fake.Renew(pid); err != nil {
		t.Fatal(err)
	}
	if got := e.subRowOf(t, p.UserID); got.end.Int64 <= end {
		t.Fatal("the re-issued renewal did not renew")
	}
	// A resume without a cancelled invoice issues nothing.
	q, _, _ := e.paidSubscription(t, "i3b@example.com")
	e.s.CancelSubscription(q, CancelInput{Reason: "taking_break"})
	e.s.RunTasksOnce()
	e.s.ResumeSubscription(q)
	e.s.RunTasksOnce()
	if got := e.fake.CreatedNext(); len(got) != 1 {
		t.Fatalf("create-next-invoice calls %v: nothing was cancelled the second time", got)
	}
}

// I5: a paid invoice that matches nothing is recorded: on the account FAPI's client id (or the email) names, flagged
// unmatched; otherwise in unmatched_payments. Both show in Needs attention with FAPI's invoice id, amount and email.
func TestReview2I5_UnmatchedPaymentsAreRecorded(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "i5@example.com")
	var client int64
	e.s.db.QueryRow(`SELECT provider_client_id FROM users WHERE id = ?`, p.UserID).Scan(&client)
	known := paidInv(9301, 0, client, 777)
	known.inv.PeriodicInvoice = nil
	if out, _, err := e.s.applyPaid(known); err != nil || out != "unmatched" {
		t.Fatalf("known client: %q %v", out, err)
	}
	if e.payFlag(t, 9301) != "unmatched" {
		t.Fatal("not recorded on the client's account")
	}
	stranger := paidInv(9302, 0, 0, 555)
	stranger.inv.PeriodicInvoice = nil
	stranger.inv.Customer.Email = "Nobody@Example.com"
	for i := 0; i < 2; i++ {
		if out, _, err := e.s.applyPaid(stranger); err != nil || out != "unmatched" {
			t.Fatalf("stranger: %q %v", out, err)
		}
	}
	var n int
	var email string
	var amount int64
	e.s.db.QueryRow(`SELECT COUNT(*), MAX(email), MAX(amount) FROM unmatched_payments WHERE provider_invoice_id = 9302`).Scan(&n, &email, &amount)
	if n != 1 || email != "nobody@example.com" || amount != 555 {
		t.Fatalf("unmatched rows %d %q %d", n, email, amount)
	}
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	var mine, theirs *AttentionRow
	for i := range rows {
		if rows[i].Kind == "unmatched" && rows[i].ProviderInvoiceID == 9301 {
			mine = &rows[i]
		}
		if rows[i].Kind == "unmatched" && rows[i].ProviderInvoiceID == 9302 {
			theirs = &rows[i]
		}
	}
	if mine == nil || mine.UserID != p.UserID || theirs == nil || theirs.Email != "nobody@example.com" || theirs.UnmatchedID == 0 {
		t.Fatalf("attention rows %+v", rows)
	}
	a := testActor(t, e.s)
	if err := e.s.ResolveUnmatched(a, theirs.UnmatchedID, "refunded in FAPI"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ResolveUnmatched(a, theirs.UnmatchedID, "again"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second resolve: %v", err)
	}
	rows, _ = e.s.moneyAttention(e.s.nowMs())
	for _, r := range rows {
		if r.UnmatchedID == theirs.UnmatchedID {
			t.Fatal("a resolved unmatched payment stays in Needs attention")
		}
	}
}

// I6: money that arrives after the account was deleted grants nothing, is flagged account_deleted and stops FAPI.
func TestReview2I6_PaymentAfterDeletion(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	// A first payment of a checkout opened before the deletion.
	p := e.customer(t, "i6@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if err := e.s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	var cst string
	e.s.db.QueryRow(`SELECT status FROM checkouts WHERE token = ?`, st.Token).Scan(&cst)
	if cst != "expired" {
		t.Fatalf("checkout %q: a deletion expires pending checkouts", cst)
	}
	res := e.payCheckout(t, st)
	var subs int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND ended_at IS NULL`, p.UserID).Scan(&subs)
	if subs != 0 || e.payFlag(t, res.InvoiceID) != "account_deleted" {
		t.Fatalf("open subscriptions %d flag %q", subs, e.payFlag(t, res.InvoiceID))
	}
	ctx, cancel := fapiCtx()
	inv, _ := e.s.pay.fapi.Invoice(ctx, res.InvoiceID)
	cancel()
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, *inv.PeriodicInvoice); st != "suspended" {
		t.Fatalf("the new FAPI subscription is %q: stop it", st)
	}
	// A renewal charged after the deletion (before our suspend reached FAPI).
	q, _, pid := e.paidSubscription(t, "i6b@example.com")
	if err := e.s.DeleteAccount(q, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	e.clk.advance(31 * 24 * time.Hour)
	ren, err := e.fake.Renew(pid)
	if err != nil {
		t.Fatal(err)
	}
	if e.payFlag(t, ren) != "account_deleted" {
		t.Fatalf("renewal flag %q", e.payFlag(t, ren))
	}
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	n := 0
	for _, r := range rows {
		if r.Kind == "account_deleted" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("account_deleted rows %d, want 2", n)
	}
}

// I6: an upgrade invoice paid after the deletion grants nothing; the deletion queued its cancel.
func TestReview2I6_UpgradeAfterDeletion(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "i6up@example.com")
	e.clk.advance(6 * 24 * time.Hour)
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	var queued int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE kind = 'cancel_invoice'`).Scan(&queued)
	if queued != 1 {
		t.Fatalf("cancel_invoice tasks %d: the upgrade invoice is cancelled at FAPI", queued)
	}
	path := res.Checkout.PayURL[strings.LastIndex(res.Checkout.PayURL, "/")+1:]
	inv, _ := e.fake.PayPath(path)
	if e.payFlag(t, inv) != "account_deleted" {
		t.Fatalf("upgrade flag %q", e.payFlag(t, inv))
	}
}

// upgraded pays live monthly, upgrades to pro after 6 days and pays the difference; answers the upgrade invoice.
func (e *billingEnv) upgraded(t *testing.T, email string) (Principal, int64) {
	t.Helper()
	p, _, _ := e.paidSubscription(t, email)
	e.clk.advance(6 * 24 * time.Hour)
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := e.fake.PayPath(res.Checkout.PayURL[strings.LastIndex(res.Checkout.PayURL, "/")+1:])
	if err != nil {
		t.Fatal(err)
	}
	return p, inv
}

// I7: withdrawal after an upgrade is refused with withdraw_after_upgrade (staff refund).
func TestReview2I7_NoWithdrawalAfterAnUpgrade(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _ := e.upgraded(t, "i7w@example.com")
	v, err := e.s.WithdrawalQuote(p)
	if err != nil || v.Eligible || v.Reason != "upgraded" {
		t.Fatalf("quote = %+v, %v", v, err)
	}
	if _, err := e.s.Withdraw(p); !errors.Is(err, ErrWithdrawAfterUpgrade) {
		t.Fatalf("withdraw: %v, want withdraw_after_upgrade", err)
	}
}

// I7: admin cancel refunds the unused part of every payment of the current period (first + upgrade), exactly as quoted.
func TestReview2I7_AdminCancelCountsTheUpgrade(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, upInv := e.upgraded(t, "i7c@example.com")
	e.clk.advance(4 * 24 * time.Hour)
	sub := e.subRowOf(t, p.UserID)
	var upAmount, upPaid, firstID, upID int64
	e.s.db.QueryRow(`SELECT id, amount, paid_at FROM payments WHERE provider_invoice_id = ?`, upInv).Scan(&upID, &upAmount, &upPaid)
	e.s.db.QueryRow(`SELECT id FROM payments WHERE user_id = ? AND kind = 'first'`, p.UserID).Scan(&firstID)
	start, now, end := periodStartOf(sub), e.s.nowMs(), sub.end.Int64
	wantUnused := withdrawalRefund(1990, daysBetween(start, now), daysBetween(start, end)) +
		withdrawalRefund(upAmount, daysBetween(upPaid, now), daysBetween(upPaid, end))
	q, err := e.s.AdminCancelQuote(a, p.UserID)
	if err != nil || q.RefundUnused != wantUnused || q.RefundFull != 1990+upAmount || q.PaymentID != upID || q.Currency != "CZK" {
		t.Fatalf("quote = %+v, %v; want unused %d full %d", q, err, wantUnused, 1990+upAmount)
	}
	res, err := e.s.AdminCancel(a, p.UserID, AdminCancelInput{When: "now", Refund: "unused", Reason: "customer_request"})
	if err != nil || len(res.Refunds) != 2 {
		t.Fatalf("cancel = %+v, %v", res, err)
	}
	var sum int64
	for _, r := range res.Refunds {
		if r.Status != "done" {
			t.Fatalf("refund %+v", r)
		}
		sum += r.Amount
	}
	if sum != wantUnused {
		t.Fatalf("refunded %d, quoted %d", sum, wantUnused)
	}
	_ = firstID
}

// I8: a second withdrawal or cancel refund of one payment is refused, even after the first one is done.
func TestReview2I8_OneWithdrawalOrCancelRefundPerPayment(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "i8@example.com")
	pay := paymentOf(t, e, p.UserID)
	if r, err := e.s.refund(pay, 100, false, "withdrawal", "withdrawal", nil); err != nil || r.Status != "done" {
		t.Fatalf("first: %+v %v", r, err)
	}
	if _, err := e.s.refund(pay, 100, false, "withdrawal", "withdrawal", nil); !errors.Is(err, ErrAlreadyRefunded) {
		t.Fatalf("second withdrawal refund: %v, want already_refunded", err)
	}
	if _, err := e.s.refund(pay, 100, false, "unused", "cancel", nil); !errors.Is(err, ErrAlreadyRefunded) {
		t.Fatalf("cancel refund after a withdrawal: %v, want already_refunded", err)
	}
	if r, err := e.s.refund(pay, 100, false, "other", "staff", nil); err != nil || r.Status != "done" {
		t.Fatalf("a staff refund is still allowed: %+v %v", r, err)
	}
}

// Minor 8: an admin cancel with a refund needs the payments permission as well.
func TestReview2M8_CancelWithRefundNeedsPayments(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "m8@example.com")
	support := Actor{Email: "support@example.com", Role: StaffSupport}
	if _, err := e.s.AdminCancel(support, p.UserID, AdminCancelInput{When: "now", Refund: "full", Reason: "customer_request"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("refund without payments: %v", err)
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM refunds`).Scan(&n)
	if n != 0 {
		t.Fatal("refunded anyway")
	}
}

// I9: an upgrade invoice paid after the subscription renewed prices a period that is over: flagged, nothing granted.
func TestReview2I9_UpgradePaidAfterARenewal(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "i9@example.com")
	e.clk.advance(20 * 24 * time.Hour)
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil {
		t.Fatal(err)
	}
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs()) * time.Millisecond)
	if _, err := e.fake.Renew(pid); err != nil {
		t.Fatal(err)
	}
	inv, _ := e.fake.PayPath(res.Checkout.PayURL[strings.LastIndex(res.Checkout.PayURL, "/")+1:])
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "live") || e.payFlag(t, inv) != "upgrade_stale" {
		t.Fatalf("plan %d flag %q: the upgrade priced the period before the renewal", got.planID, e.payFlag(t, inv))
	}
}

// I10: an offer needs a non-empty item code, unique among the plan's offers; the purchase check never skips it.
func TestReview2I10_ItemCodeRequiredAndUnique(t *testing.T) {
	e := newBillingEnv(t)
	a := Actor{Email: "owner@example.com", Role: StaffOwner}
	pro := e.planID(t, "pro")
	for _, in := range [][]OfferInput{
		{{Kind: "monthly", FormID: 1, FormPath: "a", ItemCode: " "}},
		{{Kind: "monthly", FormID: 1, FormPath: "a", ItemCode: "X"}, {Kind: "trial", FormID: 2, FormPath: "b", ItemCode: "X"}},
	} {
		var fe *FieldError
		if _, err := e.s.SetPlanOffers(a, pro, in); !errors.As(err, &fe) || fe.Field != "item_code" {
			t.Fatalf("%+v: %v, want item_code", in, err)
		}
	}
	// An empty code already stored (older data) is not sellable and never matches.
	e.mapOffers(t)
	e.s.db.Exec(`UPDATE plan_offers SET item_code = '' WHERE kind = 'monthly' AND plan_id = (SELECT id FROM plans WHERE slug = 'live')`)
	if _, err := e.s.offerFor(e.s.db, e.planID(t, "live"), "monthly"); !errors.Is(err, ErrNotSellable) {
		t.Fatalf("empty item code: %v, want not_sellable", err)
	}
}

// Minor 4: the same FAPI alert processed twice (two deliveries at once) counts one failed attempt.
func TestReview2M4_AlertDedupIsAtomic(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, _, pid := e.paidSubscription(t, "m4@example.com")
	e.clk.advance(31 * 24 * time.Hour)
	e.fake.SetHooksOff(true)
	inv, _ := e.fake.Fail(pid, false)
	a := fapiAlert{ID: 777001, Type: "recurring-failed-to-charge", Data: map[string]any{"invoice_id": float64(inv)}}
	out1, err1 := e.s.processAlert(a)
	out2, err2 := e.s.processAlert(a)
	var retries int
	e.s.db.QueryRow(`SELECT retries FROM payments WHERE provider_invoice_id = ?`, inv).Scan(&retries)
	if err1 != nil || err2 != nil || out1 != "applied" || out2 != "duplicate" || retries != 1 {
		t.Fatalf("outcomes %q %q (%v %v) retries %d", out1, out2, err1, err2, retries)
	}
}

// Minor 5: return-page and test deliveries do not count in webhook health; a test does not reset the failures.
func TestReview2M5_HealthCountsWebhooksOnly(t *testing.T) {
	e := newBillingEnv(t)
	now := e.s.nowMs()
	for i, ev := range []struct {
		ch     string
		status int
	}{{"paid", 500}, {"alert", 500}, {"paid", 500}, {"test", 200}, {"return", 502}} {
		e.s.db.Exec(`INSERT INTO provider_events (channel, ext_id, status, outcome, at) VALUES (?, '', ?, '', ?)`, ev.ch, ev.status, now-int64(10-i)*1000)
	}
	h, err := e.s.webhookHealth(e.s.db)
	if err != nil || !h.Failing || h.Failures != 3 || h.LastChannel != "paid" {
		t.Fatalf("health = %+v, %v: 3 webhook failures, the test and the return page left out", h, err)
	}
}

// Minor 6: churn needs a snapshot at or before the range start (Decision 26), and a plan replaced by a paid plan is
// not churn.
func TestReview2M6_ChurnNeedsAStartSnapshot(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.paidSubscription(t, "m6@example.com")
	e.s.SnapshotMRR() // today: after the range start
	if m, _ := e.s.Metrics("30d"); m.Churn != nil {
		t.Fatalf("churn %v without a snapshot at the start", *m.Churn)
	}
	e.s.db.Exec(`UPDATE mrr_snapshots SET day = '2000-01-01'`)
	q, _, _ := e.paidSubscription(t, "m6b@example.com")
	e.s.db.Exec(`UPDATE subscriptions SET state = 'cancelled', ended_at = ? WHERE user_id = ?`, e.s.nowMs(), q.UserID)
	e.s.db.Exec(`INSERT INTO subscription_events (subscription_id, user_id, at, kind, detail_json)
		SELECT id, user_id, ?, 'ended', '{"reason":"Replaced by a paid plan"}' FROM subscriptions WHERE user_id = ?`, e.s.nowMs(), q.UserID)
	if m, _ := e.s.Metrics("30d"); m.Churn == nil || *m.Churn != 0 {
		t.Fatalf("churn %v: a replaced plan is not churn", m.Churn)
	}
}

// Minor 7: resolving a refund needs payments on.
func TestReview2M7_ResolveRefundNeedsPayments(t *testing.T) {
	e := newBillingEnv(t)
	e.s.SetPayments(PaymentsConfig{Provider: "off"}, nil)
	if _, err := e.s.ResolveRefund(testActor(t, e.s), 1, "check", ""); !errors.Is(err, ErrPaymentsOff) {
		t.Fatalf("resolve with payments off: %v", err)
	}
}

// Minor 12: a failed charge whose invoice we cancelled is no longer open (banner, failed_open, pay link).
func TestReview2M12_CancelledFailedInvoiceIsNotOpen(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, pid := e.paidSubscription(t, "m12@example.com")
	e.clk.advance(31 * 24 * time.Hour)
	inv, _ := e.fake.Fail(pid, false)
	if v, _ := e.s.pastDue(p.UserID); v == nil {
		t.Fatal("the failed charge is open")
	}
	if _, err := e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if _, cancelled := e.fake.InvoiceTotal(inv); !cancelled {
		t.Fatal("the stop tasks did not cancel the failed invoice")
	}
	var st string
	e.s.db.QueryRow(`SELECT status FROM payments WHERE provider_invoice_id = ?`, inv).Scan(&st)
	v, _ := e.s.pastDue(p.UserID)
	_, ferr := e.s.openFailedInvoice(e.s.db, p.UserID)
	page, _ := e.s.ListPayments(PaymentFilter{})
	if st != "cancelled" || v != nil || !errors.Is(ferr, ErrNothingPending) || page.Tiles.FailedOpen != 0 {
		t.Fatalf("status %q banner %+v pay link %v failed_open %d", st, v, ferr, page.Tiles.FailedOpen)
	}
}

// Minor 11: a coupon over its use limit at payment time still grants (the customer paid) and is flagged.
func TestReview2M11_CouponOverLimitFlagged(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	owner := testActor(t, e.s)
	one := int64(1)
	if _, err := e.s.CreateCoupon(owner, CouponInput{Code: "ONCE", Kind: "amount", Value: 100, Duration: "every", MaxUses: &one}); err != nil {
		t.Fatal(err)
	}
	var starts []CheckoutStart
	var users []Principal
	for _, email := range []string{"m11a@example.com", "m11b@example.com"} {
		p := e.customer(t, email)
		st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Coupon: "ONCE", Consent: true, Billing: testBilling})
		if err != nil {
			t.Fatal(err)
		}
		starts, users = append(starts, st), append(users, p)
	}
	e.payCheckout(t, starts[0])
	res := e.payCheckout(t, starts[1])
	if sub, _ := e.s.Subscription(users[1].UserID); sub == nil || e.payFlag(t, res.InvoiceID) != "coupon_overused" {
		t.Fatalf("second redemption: sub %+v flag %q", sub, e.payFlag(t, res.InvoiceID))
	}
}

// Minor 11: the FAPI discount code is deleted again when our insert fails.
func TestReview2M11_MirrorCleansUpOnFailure(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.s.db.Exec(`CREATE TRIGGER no_coupons BEFORE INSERT ON coupons BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	if _, err := e.s.CreateCoupon(testActor(t, e.s), CouponInput{Code: "LOST", Kind: "percent", Value: 10, Duration: "first"}); err == nil {
		t.Fatal("insert should fail")
	}
	e.s.RunTasksOnce()
	if n := e.fake.DiscountCodes(); n != 0 {
		t.Fatalf("%d FAPI discount codes left behind", n)
	}
}

// Minor 13: provider events older than 180 days are pruned by the sweep.
func TestReview2M13_ProviderEventsPruned(t *testing.T) {
	e := newBillingEnv(t)
	now := e.s.nowMs()
	e.s.db.Exec(`INSERT INTO provider_events (channel, status, at) VALUES ('paid', 200, ?), ('paid', 200, ?)`, now-181*86_400_000, now-10*86_400_000)
	e.s.ReconcileOnce()
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_events`).Scan(&n)
	if n != 1 {
		t.Fatalf("events left %d, want 1", n)
	}
}

// Minor 15: an admin change "now" drops a pending change.
func TestReview2M15_AdminChangeNowClearsPending(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "m15@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.payCheckout(t, st)
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.ChangePlanPaid(testActor(t, e.s), p.UserID, e.planID(t, "live"), "now", "goodwill"); err != nil {
		t.Fatal(err)
	}
	if got := e.subRowOf(t, p.UserID); got.pendingPlan.Valid || got.pendingPeriod.Valid || got.pendingFrom.Valid {
		t.Fatalf("pending left after a change now: %+v", got)
	}
}

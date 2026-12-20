package accounts

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// N1: more than 20 tasks waiting behind a head in backoff must not fill the runner's batch: the head itself runs
// again after its backoff, and another subscription's task runs at once.
func TestReview3N1_BlockedTasksNeverStarveTheQueue(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sv, pid := e.paidSubscription(t, "n1@example.com")
	_, sv2, pid2 := e.paidSubscription(t, "n1b@example.com")
	e.s.RunTasksOnce()
	e.s.db.Exec(`DELETE FROM provider_tasks`)
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = current_period_end WHERE id = ?`, sv.ID)
	e.s.queueTask(e.s.db, "update_template", sv.ID, map[string]any{"periodic": pid}) // head: in backoff after a failure
	e.s.db.Exec(`UPDATE provider_tasks SET status = 'queued', attempts = 1, next_attempt_at = ? WHERE kind = 'update_template'`,
		e.s.nowMs()+30_000)
	for i := 0; i < 25; i++ {
		e.s.queueTask(e.s.db, "update_template", sv.ID, map[string]any{"periodic": pid})
	}
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = current_period_end WHERE id = ?`, sv2.ID)
	e.s.queueTask(e.s.db, "suspend", sv2.ID, map[string]any{"periodic": pid2})
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid2); st != "suspended" {
		t.Fatalf("other subscription's template %q: its suspend starved behind 25 blocked tasks", st)
	}
	e.clk.advance(time.Minute)
	e.s.RunTasksOnce()
	var left int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE status <> 'done'`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d tasks left after the head's backoff: the queue never drained", left)
	}
}

// failItems makes every UpdateItem fail (FAPI refusing the edit).
type failItems struct {
	billingProvider
	fail bool
}

func (f *failItems) UpdateItem(ctx context.Context, id int64, name string, price int64, code string) error {
	if f.fail {
		return errors.New("fapi: HTTP 400 refused")
	}
	return f.billingProvider.UpdateItem(ctx, id, name, price, code)
}

func (e *billingEnv) taskStatus(t *testing.T, kind string, subID int64) string {
	t.Helper()
	var st string
	e.s.db.QueryRow(`SELECT status FROM provider_tasks WHERE kind = ? AND subscription_id = ? ORDER BY id DESC LIMIT 1`, kind, subID).Scan(&st)
	return st
}

// N2 (the reviewer's V5): FAPI refuses the plan edit for good; the customer's later cancel still suspends the template
// and cancels the issued invoice (stop and start tasks never wait behind a failed edit). The failed edit shows in
// Needs attention with the tasks waiting behind it, and staff can skip it: then the waiting edit runs.
func TestReview3N2_RefusedEditNeverBlocksTheCancel(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "n2@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	e.payCheckout(t, st)
	sub := e.subRowOf(t, p.UserID)
	pid := sub.periodicID()
	end := sub.end.Int64
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 5*24*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	f := &failItems{billingProvider: e.s.pay.fapi, fail: true}
	e.s.pay.fapi = f
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("template %q right after the cancel: the suspend waited behind the refused edit", st)
	}
	if _, cancelled := e.fake.InvoiceTotal(open); !cancelled {
		t.Fatal("the issued invoice is still open: FAPI would charge it after the cancel")
	}
	for i := 0; i < 60; i++ {
		e.clk.advance(time.Hour)
		e.s.RunTasksOnce()
	}
	if e.taskStatus(t, "update_template", sub.id) != "failed" {
		t.Fatalf("update_template %q, want failed", e.taskStatus(t, "update_template", sub.id))
	}
	if e.taskStatus(t, "update_open_invoice", sub.id) != "queued" {
		t.Fatalf("update_open_invoice %q: a template edit waits behind the failed one", e.taskStatus(t, "update_open_invoice", sub.id))
	}
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	var failed *AttentionRow
	for i := range rows {
		if rows[i].Kind == "provider_task_failed" {
			failed = &rows[i]
		}
	}
	if failed == nil || failed.Waiting != 1 || !strings.Contains(failed.Detail, "1 waiting") {
		t.Fatalf("attention row %+v: says one task waits behind it", failed)
	}
	staff := Actor{Email: "owner@example.com", Role: StaffOwner}
	f.fail = false
	if err := e.s.SkipProviderTask(staff, failed.TaskID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SkipProviderTask(staff, failed.TaskID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second skip: %v, want not found", err)
	}
	if e.taskStatus(t, "update_template", sub.id) != "skipped" {
		t.Fatal("the skipped task is not marked skipped")
	}
	e.s.RunTasksOnce()
	if e.taskStatus(t, "update_open_invoice", sub.id) != "done" {
		t.Fatalf("update_open_invoice %q after the skip", e.taskStatus(t, "update_open_invoice", sub.id))
	}
	rows, _ = e.s.moneyAttention(e.s.nowMs())
	for _, r := range rows {
		if r.Kind == "provider_task_failed" {
			t.Fatalf("still in Needs attention after the skip: %+v", r)
		}
	}
}

// N2: the order kept where it matters: create_next_invoice waits behind an earlier activate (a resume issues the new
// invoice only once the template is active again); a stop task never waits.
func TestReview3N2_OrderKeptWhereItMatters(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sv, pid := e.paidSubscription(t, "n2order@example.com")
	e.s.RunTasksOnce()
	e.s.db.Exec(`DELETE FROM provider_tasks`)
	e.s.queueTask(e.s.db, "activate", sv.ID, map[string]any{"periodic": pid})
	e.s.queueTask(e.s.db, "create_next_invoice", sv.ID, map[string]any{"periodic": pid})
	e.s.queueTask(e.s.db, "update_template", sv.ID, map[string]any{"periodic": pid})
	e.s.queueTask(e.s.db, "update_open_invoice", sv.ID, map[string]any{"periodic": pid})
	e.s.queueTask(e.s.db, "suspend", sv.ID, map[string]any{"periodic": pid})
	e.s.db.Exec(`UPDATE provider_tasks SET status = 'failed' WHERE kind IN ('activate', 'update_template')`)
	e.s.RunTasksOnce()
	for kind, want := range map[string]string{"create_next_invoice": "queued", "update_open_invoice": "queued", "suspend": "done"} {
		if got := e.taskStatus(t, kind, sv.ID); got != want {
			t.Errorf("%s %q, want %q", kind, got, want)
		}
	}
}

// N5: a paid invoice of a FAPI periodic invoice that no subscription holds stops that periodic invoice (suspend and
// cancel its issued invoice, subID 0), on an account or not; its Needs attention row says recurring.
func TestReview3N5_UnmatchedPeriodicIsStopped(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "n5known@example.com")
	pidKnown := e.fakeSubscription(t, "n5known@example.com", "live-monthly")
	pidStranger := e.fakeSubscription(t, "n5nobody@example.com", "live-monthly")
	e.s.RunTasksOnce()
	for _, pid := range []int64{pidKnown, pidStranger} {
		if st := e.periodicStatus(t, pid); st != "suspended" {
			t.Fatalf("periodic %d %q: FAPI keeps charging a subscription we do not hold", pid, st)
		}
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE subscription_id IS NULL AND kind IN ('suspend', 'cancel_open_invoice') AND status = 'done'`).Scan(&n)
	if n != 4 {
		t.Fatalf("%d stop tasks done, want suspend + cancel_open_invoice for each", n)
	}
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	var mine, theirs bool
	for _, r := range rows {
		if r.Kind == "unmatched" && r.UserID == p.UserID {
			mine = r.Recurring
		}
		if r.Kind == "unmatched" && r.Email == "n5nobody@example.com" {
			theirs = r.Recurring
		}
	}
	if !mine || !theirs {
		t.Fatalf("recurring on the account %v, stranger %v: rows %+v", mine, theirs, rows)
	}
}

// N3 (the reviewer's V2): an upgrade on the renewal invoice's charge day: the issued invoice can no longer be edited,
// so "now" is refused (quote and change) with renewal_pending instead of granting the higher plan at the old price.
func TestReview3N3_UpgradeOnChargeDayIsRefused(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "n3@example.com") // live 1 990
	end := *sv.CurrentPeriodEnd
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 6*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	if _, err := e.s.ChangeQuote(p, ChangeInput{Plan: "pro", Period: PeriodMonthly}); !errors.Is(err, ErrRenewalPending) {
		t.Fatalf("quote: %v, want renewal_pending", err)
	}
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly}); !errors.Is(err, ErrRenewalPending) {
		t.Fatalf("change: %v, want renewal_pending", err)
	}
	rec := httptest.NewRecorder()
	writeServiceError(rec, ErrRenewalPending)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"renewal_pending"`) {
		t.Fatalf("HTTP %d %s", rec.Code, rec.Body.String())
	}
	e.s.RunTasksOnce()
	e.clk.advance(6 * time.Hour)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if inv != open || got.planID != e.planID(t, "live") || got.price != 1990 || e.payFlag(t, inv) != "" {
		t.Fatalf("renewal: plan %d price %d flag %q: 1 990 Kč renews Live", got.planID, got.price, e.payFlag(t, inv))
	}
	// after the renewal the next invoice is not issued yet: the upgrade is offered again
	if q, err := e.s.ChangeQuote(p, ChangeInput{Plan: "pro", Period: PeriodMonthly}); err != nil || q.When != "now" {
		t.Fatalf("quote after the renewal: %+v %v", q, err)
	}
}

// N3: an upgrade while the issued renewal invoice can still be edited: paid, it edits that invoice to the new price, so
// the renewal charges and grants the new plan.
func TestReview3N3_UpgradeEditsTheIssuedInvoice(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "n3edit@example.com")
	end := *sv.CurrentPeriodEnd
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 5*24*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil || res.Checkout == nil {
		t.Fatalf("change: %+v %v", res, err)
	}
	if _, err := e.fake.PayPath(res.Checkout.PayURL[strings.LastIndex(res.Checkout.PayURL, "/")+1:]); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if total, _ := e.fake.InvoiceTotal(open); total != 3990 {
		t.Fatalf("issued invoice charges %d, want Pro's 3 990", total)
	}
	e.clk.advance(5 * 24 * time.Hour)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "pro") || got.price != 3990 || e.payFlag(t, inv) != "" {
		t.Fatalf("renewal: plan %d price %d flag %q", got.planID, got.price, e.payFlag(t, inv))
	}
}

// proSub pays a Pro monthly checkout (3 990) and returns it with its periodic id and period end.
func (e *billingEnv) proSub(t *testing.T, email string) (Principal, int64, int64) {
	t.Helper()
	p := e.customer(t, email)
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st)
	sub := e.subRowOf(t, p.UserID)
	e.s.RunTasksOnce()
	return p, sub.periodicID(), sub.end.Int64
}

// dropTasks deletes the queued tasks of kind (FAPI never got them in time).
func (e *billingEnv) dropTasks(kind string) {
	e.s.db.Exec(`DELETE FROM provider_tasks WHERE kind = ? AND status = 'queued'`, kind)
}

// N4 (a), the reviewer's V3: the issued invoice was edited to the change and its charge day has come: Keep plan and
// another change answer renewal_pending; the renewal grants the change it charged.
func TestReview3N4_KeepPlanOnChargeDayAfterAnEdit(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.mapLiveQuarterly(t)
	p, pid, end := e.proSub(t, "n4a@example.com")
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 5*24*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if total, _ := e.fake.InvoiceTotal(open); total != 1990 {
		t.Fatalf("issued invoice %d, want Live's 1 990", total)
	}
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - time.Minute) // the charge day
	if err := e.s.CancelPendingChange(p); !errors.Is(err, ErrRenewalPending) {
		t.Fatalf("Keep plan on the charge day: %v, want renewal_pending", err)
	}
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodQuarterly}); !errors.Is(err, ErrRenewalPending) {
		t.Fatalf("another change on the charge day: %v, want renewal_pending", err)
	}
	if _, err := e.s.ChangeQuote(p, ChangeInput{Plan: "live", Period: PeriodQuarterly}); !errors.Is(err, ErrRenewalPending) {
		t.Fatalf("its quote: %v, want renewal_pending", err)
	}
	e.clk.advance(time.Minute)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "live") || got.price != 1990 || got.pendingPlan.Valid || e.payFlag(t, inv) != "" {
		t.Fatalf("renewal: plan %d price %d pending %v flag %q: 1 990 Kč buys Live", got.planID, got.price, got.pendingPlan, e.payFlag(t, inv))
	}
	if got.openPrice.Valid {
		t.Fatal("the open invoice record outlives its renewal")
	}
}

// N4 (b)+(c): Keep plan while the edited invoice can still be edited queues the revert; when the revert does not reach
// FAPI, the renewal grants what the invoice charged (the recorded edit) and keeps the customer's choice for the next
// renewal, flagged change_not_charged. That next renewal charges and grants it.
func TestReview3N4_KeepPlanRevertTooLateGrantsWhatWasCharged(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, pid, end := e.proSub(t, "n4b@example.com")
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 5*24*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if rec := e.subRowOf(t, p.UserID); !rec.openID.Valid || rec.openID.Int64 != open || rec.openPrice.Int64 != 1990 {
		t.Fatalf("record %+v after the edit", rec)
	}
	e.clk.advance(2 * 24 * time.Hour)
	if err := e.s.CancelPendingChange(p); err != nil {
		t.Fatal(err)
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE kind = 'update_open_invoice' AND status = 'queued'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d open-invoice edits queued by Keep plan, want 1", n)
	}
	e.dropTasks("update_open_invoice")
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(end-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "live") || got.price != 1990 || e.payFlag(t, inv) != "change_not_charged" {
		t.Fatalf("renewal: plan %d price %d flag %q: 1 990 Kč was charged for Live", got.planID, got.price, e.payFlag(t, inv))
	}
	if !got.pendingPlan.Valid || got.pendingPlan.Int64 != e.planID(t, "pro") || got.pendingPrice.Int64 != 3990 {
		t.Fatalf("pending %+v: Pro (the kept plan) waits for the next renewal", got)
	}
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(got.end.Int64-e.s.nowMs()) * time.Millisecond)
	inv2, _ := e.fake.Renew(pid)
	got = e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "pro") || got.price != 3990 || got.pendingPlan.Valid || e.payFlag(t, inv2) != "" {
		t.Fatalf("2nd renewal: plan %d price %d flag %q", got.planID, got.price, e.payFlag(t, inv2))
	}
}

// N4 (c), the reviewer's V4: a first change edits the issued invoice; a second one, deferred (1 day left, the charge
// tomorrow), reverts it so the invoice charges the current plan; the renewal grants that, the second change follows.
func TestReview3N4_SecondChangeRevertsTheEditedInvoice(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.mapLiveQuarterly(t)
	p, pid, end := e.proSub(t, "n4c@example.com")
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 5*24*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 30*time.Hour)
	q, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodQuarterly})
	if err != nil || !q.Deferred {
		t.Fatalf("second change %+v %v: deferred", q.ChangeQuote, err)
	}
	e.s.RunTasksOnce()
	if total, _ := e.fake.InvoiceTotal(open); total != 3990 {
		t.Fatalf("issued invoice %d after the deferred change, want the current Pro 3 990", total)
	}
	e.clk.advance(time.Duration(end-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "pro") || got.price != 3990 || e.payFlag(t, inv) != "" ||
		!got.pendingPeriod.Valid || got.pendingPeriod.String != PeriodQuarterly {
		t.Fatalf("renewal: plan %d price %d flag %q pending %v", got.planID, got.price, e.payFlag(t, inv), got.pendingPeriod)
	}
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(got.end.Int64-e.s.nowMs()) * time.Millisecond)
	inv2, _ := e.fake.Renew(pid)
	got = e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "live") || got.period != PeriodQuarterly || got.price != 5070 || e.payFlag(t, inv2) != "" {
		t.Fatalf("2nd renewal: plan %d %s price %d flag %q", got.planID, got.period, got.price, e.payFlag(t, inv2))
	}
}

// N4 (b), V4 when the revert never reaches FAPI: the invoice still charges the first change, so that is granted; the
// deferred change stays pending; flagged.
func TestReview3N4_SecondChangeRevertLostGrantsTheFirst(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.mapLiveQuarterly(t)
	p, pid, end := e.proSub(t, "n4d@example.com")
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 5*24*time.Hour)
	e.fake.IssueNext(pid, pragueDay(end))
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 30*time.Hour)
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodQuarterly}); err != nil {
		t.Fatal(err)
	}
	e.dropTasks("update_open_invoice")
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(end-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "live") || got.period != PeriodMonthly || got.price != 1990 || e.payFlag(t, inv) != "change_not_charged" ||
		!got.pendingPeriod.Valid || got.pendingPeriod.String != PeriodQuarterly {
		t.Fatalf("renewal: plan %d %s price %d flag %q pending %v", got.planID, got.period, got.price, e.payFlag(t, inv), got.pendingPeriod)
	}
}

// N3 + N4 (b): an upgrade paid on the charge day reaches the issued invoice too late: the renewal charged Live, so it
// grants Live for the new period and keeps Pro for the next renewal (flagged), never Pro for 1 990 Kč.
func TestReview3N4_UpgradePaidTooLateGrantsWhatWasCharged(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "n4e@example.com") // live 1 990
	end := *sv.CurrentPeriodEnd
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 25*time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	res, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "pro", Period: PeriodMonthly})
	if err != nil || res.Checkout == nil {
		t.Fatalf("change %+v %v", res, err)
	}
	e.clk.advance(24 * time.Hour) // paid on the charge day
	if _, err := e.fake.PayPath(res.Checkout.PayURL[strings.LastIndex(res.Checkout.PayURL, "/")+1:]); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if total, _ := e.fake.InvoiceTotal(open); total != 1990 {
		t.Fatalf("issued invoice %d: an edit on the charge day does not count", total)
	}
	e.clk.advance(time.Hour)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "live") || got.price != 1990 || e.payFlag(t, inv) != "change_not_charged" {
		t.Fatalf("renewal: plan %d price %d flag %q: 1 990 Kč buys Live", got.planID, got.price, e.payFlag(t, inv))
	}
	if !got.pendingPlan.Valid || got.pendingPlan.Int64 != e.planID(t, "pro") || got.pendingPrice.Int64 != 3990 {
		t.Fatalf("pending %+v: Pro follows at the next renewal", got)
	}
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(got.end.Int64-e.s.nowMs()) * time.Millisecond)
	inv2, _ := e.fake.Renew(pid)
	got = e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "pro") || got.price != 3990 || e.payFlag(t, inv2) != "" {
		t.Fatalf("2nd renewal: plan %d price %d flag %q", got.planID, got.price, e.payFlag(t, inv2))
	}
}

// Minor 2: a renewal charged after a cancel that also charged the wrong amount keeps amount_mismatch (the more
// serious flag); the cancel shows in the audit detail.
func TestReview3M2_ChargedAfterCancelKeepsTheMismatch(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "m2@example.com")
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - 24*time.Hour)
	open, _ := e.fake.IssueNext(pid, "")
	ctx, cancel := fapiCtx()
	inv, _ := e.s.pay.fapi.Invoice(ctx, open)
	e.s.pay.fapi.UpdateItem(ctx, inv.Items[0].ID, inv.Items[0].Name, 990, "")
	cancel()
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = current_period_end WHERE id = ?`, sv.ID) // FAPI never got the stop
	e.clk.advance(24 * time.Hour)
	e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if e.payFlag(t, open) != "amount_mismatch" || got.cancelAt.Int64 != got.end.Int64 {
		t.Fatalf("flag %q cancel_at %d end %d", e.payFlag(t, open), got.cancelAt.Int64, got.end.Int64)
	}
	var detail string
	e.s.db.QueryRow(`SELECT detail FROM audit_log WHERE action = 'subscription.renewed' ORDER BY id DESC LIMIT 1`).Scan(&detail)
	if !strings.Contains(detail, "charged after cancel") {
		t.Fatalf("audit detail %q", detail)
	}
}

// Minor 1: staff resolve a flagged payment with a note: who and when are recorded (columns and audit), it leaves Needs
// attention, and the flag stays visible in the payments list.
func TestReview3M1_ResolveAFlaggedPayment(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "m1@example.com")
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - 24*time.Hour)
	open, _ := e.fake.IssueNext(pid, "")
	ctx, cancel := fapiCtx()
	inv, _ := e.s.pay.fapi.Invoice(ctx, open)
	e.s.pay.fapi.UpdateItem(ctx, inv.Items[0].ID, inv.Items[0].Name, 990, "")
	cancel()
	e.clk.advance(24 * time.Hour)
	e.fake.Renew(pid)
	var payID, firstID int64
	e.s.db.QueryRow(`SELECT id FROM payments WHERE provider_invoice_id = ?`, open).Scan(&payID)
	e.s.db.QueryRow(`SELECT id FROM payments WHERE user_id = ? AND flag = '' ORDER BY id LIMIT 1`, p.UserID).Scan(&firstID)
	a := testActor(t, e.s)
	if err := e.s.ResolvePaymentFlag(a, firstID, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve an unflagged payment: %v", err)
	}
	if err := e.s.ResolvePaymentFlag(a, payID, "customer agreed, FAPI price fixed"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ResolvePaymentFlag(a, payID, "again"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second resolve: %v", err)
	}
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	for _, r := range rows {
		if r.PaymentID == payID {
			t.Fatalf("still in Needs attention: %+v", r)
		}
	}
	page, err := e.s.ListPayments(PaymentFilter{Range: "all", Status: "flagged"})
	if err != nil {
		t.Fatal(err)
	}
	var row *PaymentRow
	for i := range page.Rows {
		if page.Rows[i].ID == payID {
			row = &page.Rows[i]
		}
	}
	if row == nil || row.Flag != "amount_mismatch" || row.FlagResolvedAt == nil || row.FlagNote != "customer agreed, FAPI price fixed" {
		t.Fatalf("history row %+v: the flag stays, with who resolved it", row)
	}
	var by int64
	e.s.db.QueryRow(`SELECT COALESCE(flag_resolved_by, 0) FROM payments WHERE id = ?`, payID).Scan(&by)
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'payment.flag_resolved'`).Scan(&n)
	if by != a.ID || n != 1 {
		t.Fatalf("resolved by %d (want %d), audit rows %d", by, a.ID, n)
	}
}

// Minor 3: an item code is unique across every plan's offers (it tells what was bought); the plan's own codes may be
// mapped again.
func TestReview3M3_ItemCodeUniqueAcrossPlans(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := Actor{Email: "owner@example.com", Role: StaffOwner}
	_, err := e.s.SetPlanOffers(a, e.planID(t, "live"), []OfferInput{{Kind: "monthly", FormID: 201, FormPath: "live-monthly", ItemCode: "PRO-M"}})
	var fe *FieldError
	if !errors.As(err, &fe) || fe.Field != "item_code" {
		t.Fatalf("Pro's code on Live: %v, want invalid_value item_code", err)
	}
	if _, err := e.s.SetPlanOffers(a, e.planID(t, "pro"), []OfferInput{{Kind: "monthly", FormID: 101, FormPath: "pro-monthly", ItemCode: "PRO-M"}}); err != nil {
		t.Fatalf("Pro mapped again with its own code: %v", err)
	}
}

// Minor 4: an unmatched payment stored on an account is not a purchase: it does not make the first plan "not first"
// for the withdrawal, does not burn the trial, and is not counted as collected revenue.
func TestReview3M4_UnmatchedPaymentIsNoPurchase(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.s.SetMailer(LogMailer{})
	p := e.customer(t, "m4@example.com")
	e.s.db.Exec(`UPDATE users SET email_verified_at = 1, provider_client_id = 4242 WHERE id = ?`, p.UserID)
	stray := paidInv(9401, 0, 4242, 700)
	stray.inv.PeriodicInvoice = nil
	if out, _, err := e.s.applyPaid(stray); err != nil || out != "unmatched" {
		t.Fatalf("stray: %q %v", out, err)
	}
	if ok, err := e.s.trialEligible(e.s.db, p.UserID, p.Email); err != nil || !ok {
		t.Fatalf("trial eligible %v %v after an unmatched payment", ok, err)
	}
	page, err := e.s.ListPayments(PaymentFilter{Range: "all"})
	if err != nil || page.Tiles.Collected != 0 {
		t.Fatalf("collected %d %v: an unmatched payment is not revenue", page.Tiles.Collected, err)
	}
	e.clk.advance(time.Hour)
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st)
	v, err := e.s.WithdrawalQuote(p)
	if err != nil || !v.Eligible {
		t.Fatalf("withdrawal %+v %v: the first real purchase may be withdrawn", v, err)
	}
}

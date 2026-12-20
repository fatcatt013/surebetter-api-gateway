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

package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
	"github.com/surebetter/api-gateway/internal/fapi/fake"
)

// I1 (the reviewer's probe E): a change made before FAPI issued the next invoice writes no record (FAPI issues that
// invoice from the edited template); Keep plan once it is issued records what it charges, tied to its id. When the
// revert does not reach FAPI, the renewal grants what was charged (Live at 1 990), never Pro for 1 990.
func TestReview4I1_NoRecordBeforeTheInvoiceIsIssued(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, pid, end := e.proSub(t, "r4i1@example.com")
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 10*24*time.Hour)
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	if r := e.subRowOf(t, p.UserID); r.openPrice.Valid {
		t.Fatalf("record %v (invoice %v) written while no invoice was issued", r.openPrice, r.openID)
	}
	e.clk.advance(3 * 24 * time.Hour)
	open, _ := e.fake.IssueNext(pid, pragueDay(end))
	if total, _ := e.fake.InvoiceTotal(open); total != 1990 {
		t.Fatalf("issued invoice charges %d, want the edited template's 1 990", total)
	}
	e.clk.advance(3 * 24 * time.Hour)
	if err := e.s.CancelPendingChange(p); err != nil {
		t.Fatal(err)
	}
	if r := e.subRowOf(t, p.UserID); !r.openID.Valid || r.openID.Int64 != open || r.openPrice.Int64 != 1990 || r.openPlan.Int64 != e.planID(t, "live") {
		t.Fatalf("record %+v after Keep plan, want Live 1 990 on invoice %d", r, open)
	}
	e.dropTasks("update_open_invoice")
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(end-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "live") || got.price != 1990 || e.payFlag(t, inv) != "change_not_charged" {
		t.Fatalf("renewal: plan %d price %d flag %q: 1 990 Kč buys Live", got.planID, got.price, e.payFlag(t, inv))
	}
	if !got.pendingPlan.Valid || got.pendingPlan.Int64 != e.planID(t, "pro") {
		t.Fatalf("pending %v: Pro (the kept plan) waits for the next renewal", got.pendingPlan)
	}
}

// I1: a change while nothing is issued clears a record without an invoice id (it can describe no invoice).
func TestReview4I1_NothingIssuedClearsANullRecord(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.proSub(t, "r4i1b@example.com")
	sub := e.subRowOf(t, p.UserID)
	e.s.db.Exec(`UPDATE subscriptions SET open_inv_plan_id = ?, open_inv_period = 'monthly', open_inv_price = 3990, open_inv_id = NULL WHERE id = ?`,
		e.planID(t, "pro"), sub.id)
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	if r := e.subRowOf(t, p.UserID); r.openPrice.Valid {
		t.Fatalf("record %v kept although nothing is issued", r.openPrice)
	}
}

// I1: the invoice's item code names an offer (codes are unique across plans and periods): with no record and the row
// wanting something else, the renewal grants the offer the invoice charged.
func TestReview4I1_ItemCodeProvesWhatWasCharged(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "r4i1c@example.com") // live monthly 1 990
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - 24*time.Hour)
	open, _ := e.fake.IssueNext(pid, "")
	ctx, cancel := fapiCtx()
	inv, _ := e.s.pay.fapi.Invoice(ctx, open)
	e.s.pay.fapi.UpdateItem(ctx, inv.Items[0].ID, "Pro · monthly", 3990, "PRO-M")
	cancel()
	e.clk.advance(24 * time.Hour)
	e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "pro") || got.period != PeriodMonthly || got.price != 3990 || e.payFlag(t, open) != "change_not_charged" {
		t.Fatalf("renewal: plan %d %s price %d flag %q: PRO-M at 3 990 buys Pro", got.planID, got.period, got.price, e.payFlag(t, open))
	}
}

// failSuspend makes FAPI refuse every suspend while fail is set.
type failSuspend struct {
	billingProvider
	fail bool
}

func (f *failSuspend) SetPeriodicStatus(ctx context.Context, id int64, st string) (fapi.PeriodicInvoice, error) {
	if f.fail && st == "suspended" {
		return fapi.PeriodicInvoice{}, errors.New("fapi: HTTP 500")
	}
	return f.billingProvider.SetPeriodicStatus(ctx, id, st)
}

// cancelledWithFailedSuspend cancels a live subscription whose suspend FAPI refuses until it fails for good.
func (e *billingEnv) cancelledWithFailedSuspend(t *testing.T, email string) (Principal, int64, int64, *failSuspend) {
	t.Helper()
	p, _, pid := e.paidSubscription(t, email)
	e.s.RunTasksOnce()
	f := &failSuspend{billingProvider: e.s.pay.fapi, fail: true}
	e.s.pay.fapi = f
	if _, err := e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		e.clk.advance(time.Hour)
		e.s.RunTasksOnce()
	}
	var id int64
	e.s.db.QueryRow(`SELECT id FROM provider_tasks WHERE kind = 'suspend' AND status = 'failed'`).Scan(&id)
	if id == 0 {
		t.Fatal("no failed suspend")
	}
	return p, pid, id, f
}

// I2 (the reviewer's probe A): a failed suspend of a cancelled subscription cannot be skipped while FAPI still keeps
// the template active (stop_still_needed): the customer would be charged with nothing in Needs attention. Once FAPI
// reports it suspended with no open invoice, the skip goes through.
func TestReview4I2_SkipAFailedStopIsRefusedWhileNeeded(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, pid, id, f := e.cancelledWithFailedSuspend(t, "r4i2@example.com")
	owner := Actor{Email: "owner@example.com", Role: StaffOwner}
	if err := e.s.SkipProviderTask(owner, id); !errors.Is(err, ErrStopStillNeeded) {
		t.Fatalf("skip while FAPI still charges: %v, want stop_still_needed", err)
	}
	var st string
	e.s.db.QueryRow(`SELECT status FROM provider_tasks WHERE id = ?`, id).Scan(&st)
	if st != "failed" {
		t.Fatalf("task %q after the refused skip, want failed (Needs attention)", st)
	}
	f.fail = false
	ctx, cancel := fapiCtx()
	f.SetPeriodicStatus(ctx, pid, "suspended") // staff stopped it in FAPI by hand
	cancel()
	if err := e.s.SkipProviderTask(owner, id); err != nil {
		t.Fatalf("skip once FAPI is stopped: %v", err)
	}
}

// I2: a renewal FAPI charged after a cancel queues the stop again (as account_deleted does).
func TestReview4I2_ChargedAfterCancelQueuesTheStopAgain(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "r4i2b@example.com")
	e.s.RunTasksOnce()
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = current_period_end WHERE id = ?`, sv.ID) // FAPI never got the stop
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	if e.payFlag(t, inv) != "charged_after_cancel" {
		t.Fatalf("flag %q", e.payFlag(t, inv))
	}
	for _, kind := range []string{"suspend", "cancel_open_invoice"} {
		if got := e.taskStatus(t, kind, sv.ID); got != "queued" {
			t.Fatalf("%s %q after the charged-after-cancel renewal, want queued", kind, got)
		}
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("periodic %q", st)
	}
	_ = p
}

// I2: a renewal paid into an ended subscription queues the stop again.
func TestReview4I2_PaidAfterEndQueuesTheStopAgain(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sv, pid := e.paidSubscription(t, "r4i2c@example.com")
	e.s.RunTasksOnce()
	e.s.db.Exec(`UPDATE subscriptions SET ended_at = ?, state = 'cancelled' WHERE id = ?`, e.s.nowMs(), sv.ID) // FAPI never got the stop
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs()) * time.Millisecond)
	inv, _ := e.fake.Renew(pid)
	if e.payFlag(t, inv) != "paid_after_end" {
		t.Fatalf("flag %q", e.payFlag(t, inv))
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("periodic %q after a renewal paid into an ended subscription", st)
	}
}

// I3 (a): a paid invoice of a FAPI periodic invoice that matches nothing and carries none of our offers' item codes is
// not ours to stop (the reconcile lists any paid invoice of a customer email): recorded for staff, the periodic left
// running, no "FAPI stopped" in Needs attention.
func TestReview4I3a_ForeignPeriodicIsNotStopped(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.fake.SetForm(fake.Form{ID: 901, Path: "ebook-monthly", ItemCode: "EBOOK-M", ItemName: "E-book club", Price: 290, Period: "1 months"})
	pid := e.fakeSubscription(t, "r4i3a@example.com", "ebook-monthly")
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "active" {
		t.Fatalf("periodic %q: another product's subscription was stopped", st)
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE kind IN ('suspend', 'cancel_open_invoice')`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d stop tasks queued for a periodic invoice that is not ours", n)
	}
	rows, _ := e.s.moneyAttention(e.s.nowMs())
	found := false
	for _, r := range rows {
		if r.Kind == "unmatched" && r.Email == "r4i3a@example.com" {
			found = true
			if r.Recurring {
				t.Fatalf("row %+v says FAPI stopped", r)
			}
		}
	}
	if !found {
		t.Fatalf("no unmatched row: %+v", rows)
	}
}

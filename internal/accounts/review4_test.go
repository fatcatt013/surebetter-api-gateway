package accounts

import (
	"testing"
	"time"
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

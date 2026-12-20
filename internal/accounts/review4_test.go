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

// periodicOf is the FAPI periodic invoice of paid invoice id.
func (e *billingEnv) periodicOf(t *testing.T, id int64) int64 {
	t.Helper()
	ctx, cancel := fapiCtx()
	defer cancel()
	inv, err := e.s.pay.fapi.Invoice(ctx, id)
	if err != nil || inv.PeriodicInvoice == nil {
		t.Fatalf("invoice %d: %+v %v", id, inv, err)
	}
	return *inv.PeriodicInvoice
}

// I3 (b), the reviewer's probe B: a first payment flagged (double_purchase, amount_mismatch, offer_mismatch) grants
// nothing, so FAPI's new periodic invoice is stopped as after a deletion; the subscription's own keeps running.
func TestReview4I3b_FlaggedFirstPaymentStopsItsPeriodic(t *testing.T) {
	for _, tc := range []struct{ name, flag string }{{"double", "double_purchase"}, {"amount", "amount_mismatch"}, {"offer", "offer_mismatch"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBillingEnv(t)
			e.mapOffers(t)
			email := "r4i3b-" + tc.name + "@example.com"
			p, _, own := e.paidSubscription(t, email) // live monthly
			e.s.RunTasksOnce()
			due, form := int64(3990), "pro-monthly"
			switch tc.name {
			case "amount":
				due = 5000
			case "offer":
				due, form = 1990, "live-monthly" // the checkout bought Pro monthly: LIVE-M is not its item code
			}
			if tc.name != "double" {
				e.s.db.Exec(`UPDATE subscriptions SET ended_at = ?, state = 'cancelled' WHERE user_id = ?`, e.s.nowMs(), p.UserID)
			}
			tok := newCheckoutToken()
			e.s.db.Exec(`INSERT INTO checkouts (token, user_id, kind, plan_id, period, amount_due, then_amount, status, created_at, updated_at)
				VALUES (?, ?, 'new', ?, 'monthly', ?, 3990, 'pending', 1, 1)`, tok, p.UserID, e.planID(t, "pro"), due)
			res, err := e.fake.CreateOrder(form, fakeOrder(email, tok))
			if err != nil {
				t.Fatal(err)
			}
			if got := e.payFlag(t, res.InvoiceID); got != tc.flag {
				t.Fatalf("flag %q, want %q", got, tc.flag)
			}
			e.s.RunTasksOnce()
			if st := e.periodicStatus(t, e.periodicOf(t, res.InvoiceID)); st != "suspended" {
				t.Fatalf("flagged payment's periodic %q: FAPI keeps charging what was not granted", st)
			}
			if tc.name == "double" {
				if st := e.periodicStatus(t, own); st != "active" {
					t.Fatalf("the subscription's own periodic %q", st)
				}
			}
		})
	}
}

// I3 (b): a periodic form order paid into an upgrade checkout and flagged grants nothing: its periodic is stopped.
func TestReview4I3b_FlaggedUpgradeStopsAPeriodic(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, own := e.paidSubscription(t, "r4i3c@example.com")
	e.s.RunTasksOnce()
	tok := newCheckoutToken()
	e.s.db.Exec(`INSERT INTO checkouts (token, user_id, kind, plan_id, period, amount_due, then_amount, subscription_id, period_end, status, created_at, updated_at)
		VALUES (?, ?, 'upgrade', ?, 'monthly', 9999, 3990, ?, ?, 'pending', 1, 1)`, tok, p.UserID, e.planID(t, "pro"), sv.ID, *sv.CurrentPeriodEnd)
	res, err := e.fake.CreateOrder("pro-monthly", fakeOrder("r4i3c@example.com", tok))
	if err != nil {
		t.Fatal(err)
	}
	if got := e.payFlag(t, res.InvoiceID); got != "amount_mismatch" {
		t.Fatalf("flag %q", got)
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, e.periodicOf(t, res.InvoiceID)); st != "suspended" {
		t.Fatalf("flagged upgrade's periodic %q", st)
	}
	if st := e.periodicStatus(t, own); st != "active" {
		t.Fatalf("the subscription's own periodic %q", st)
	}
}

func fakeOrder(email, token string) fake.OrderInput {
	return fake.OrderInput{Email: email, Name: "X Y", CustomFields: map[int64]string{testCheckoutField: token}}
}

// M1 (the reviewer's probe C): the row wants the current plan (Live monthly 1 990), but the invoice carries Pro
// quarterly's item code at the same price (recorded edit): the amount alone does not prove the current plan; the
// renewal grants what the code says was charged.
func TestReview4M1_EqualPriceCodeDecides(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "r4m1@example.com")
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - 24*time.Hour)
	open, _ := e.fake.IssueNext(pid, "")
	ctx, cancel := fapiCtx()
	inv, _ := e.s.pay.fapi.Invoice(ctx, open)
	e.s.pay.fapi.UpdateItem(ctx, inv.Items[0].ID, "Pro · quarterly", 1990, "PRO-Q")
	cancel()
	e.s.db.Exec(`UPDATE subscriptions SET open_inv_plan_id = ?, open_inv_period = 'quarterly', open_inv_price = 1990, open_inv_id = ? WHERE id = ?`,
		e.planID(t, "pro"), open, sv.ID)
	e.clk.advance(24 * time.Hour)
	e.fake.Renew(pid)
	got := e.subRowOf(t, p.UserID)
	if got.planID != e.planID(t, "pro") || got.period != PeriodQuarterly || got.price != 1990 || e.payFlag(t, open) != "change_not_charged" {
		t.Fatalf("renewal: plan %d %s price %d flag %q: PRO-Q was charged", got.planID, got.period, got.price, e.payFlag(t, open))
	}
}

// M2 (the reviewer's probe D): the stop tasks of a periodic invoice no subscription held (subID 0) do nothing when a
// subscription that holds it by the time they run wants it running.
func TestReview4M2_SubscriptionlessStopRechecksTheHolder(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	pid := e.fakeSubscription(t, "r4m2-nobody@example.com", "live-monthly") // queues its stop (subID 0)
	_, sv, _ := e.paidSubscription(t, "r4m2@example.com")
	e.s.db.Exec(`DELETE FROM provider_tasks WHERE subscription_id IS NOT NULL`)
	e.s.db.Exec(`UPDATE subscriptions SET provider_ref = ? WHERE id = ?`, pid, sv.ID) // a subscription holds pid now
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "active" {
		t.Fatalf("periodic %q: an old stop suspended a subscription's running periodic invoice", st)
	}
}

// M3: a runner pass ends after a provider error (taskMu is not held through every task's 20 s timeout) and after its
// time budget; the rest runs in the next pass.
func TestReview4M3_PassEndsAfterAProviderErrorOrItsBudget(t *testing.T) {
	e := newBillingEnv(t)
	var pids []int64
	for _, m := range []string{"r4m3a@example.com", "r4m3b@example.com", "r4m3c@example.com"} {
		pids = append(pids, e.fakeSubscription(t, m, "live-monthly"))
	}
	e.s.db.Exec(`DELETE FROM provider_tasks`)
	for _, pid := range pids {
		e.s.queueTask(e.s.db, "suspend", 0, map[string]any{"periodic": pid})
	}
	f := &failSuspend{billingProvider: e.s.pay.fapi, fail: true}
	e.s.pay.fapi = f
	if n := e.s.RunTasksOnce(); n != 1 {
		t.Fatalf("%d tasks ran in a pass after a provider error, want 1", n)
	}
	f.fail = false
	e.s.db.Exec(`UPDATE provider_tasks SET next_attempt_at = 0`)
	old := taskPassBudget
	taskPassBudget = -1
	defer func() { taskPassBudget = old }()
	if n := e.s.RunTasksOnce(); n != 1 {
		t.Fatalf("%d tasks ran in a pass over its budget, want 1", n)
	}
	taskPassBudget = old
	if n := e.s.RunTasksOnce(); n != 2 {
		t.Fatalf("%d tasks ran in the next pass, want the other 2", n)
	}
}

// M3: the sweep prunes settled tasks (done, skipped) older than 180 days; failed and recent ones stay. The open-task
// index exists.
func TestReview4M3_SettledTasksPrunedAndIndexed(t *testing.T) {
	e := newBillingEnv(t)
	e.s.db.Exec(`DELETE FROM provider_tasks`)
	old := e.s.nowMs() - 181*86_400_000
	for _, st := range []string{"done", "skipped", "failed"} {
		e.s.db.Exec(`INSERT INTO provider_tasks (kind, args_json, status, next_attempt_at, created_at, updated_at) VALUES ('suspend', '{}', ?, 0, ?, ?)`, st, old, old)
	}
	e.s.db.Exec(`INSERT INTO provider_tasks (kind, args_json, status, next_attempt_at, created_at, updated_at) VALUES ('suspend', '{}', 'done', 0, ?, ?)`, e.s.nowMs(), e.s.nowMs())
	e.s.ReconcileOnce()
	var left []string
	rows, _ := e.s.db.Query(`SELECT status FROM provider_tasks ORDER BY id`)
	for rows.Next() {
		var st string
		rows.Scan(&st)
		left = append(left, st)
	}
	rows.Close()
	if len(left) != 2 || left[0] != "failed" || left[1] != "done" {
		t.Fatalf("tasks left %v, want the old failed one and the recent done one", left)
	}
	var idx int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'provider_tasks_open'`).Scan(&idx)
	if idx != 1 {
		t.Fatal("no provider_tasks_open index")
	}
}

// M4: a staff change at renewal on the issued invoice's charge day, while that invoice carries the change due at the
// renewal, answers renewal_pending like the customer's change.
func TestReview4M4_StaffRenewalChangeOnChargeDay(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, pid, end := e.proSub(t, "r4m4@example.com")
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - 5*24*time.Hour)
	e.fake.IssueNext(pid, pragueDay(end))
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	e.clk.advance(time.Duration(end-e.s.nowMs())*time.Millisecond - time.Minute) // the charge day
	if _, err := e.s.ChangePlanPaid(testActor(t, e.s), p.UserID, e.planID(t, "live"), "renewal", "goodwill"); !errors.Is(err, ErrRenewalPending) {
		t.Fatalf("staff change at renewal on the charge day: %v, want renewal_pending", err)
	}
}

// M5: a resume whose activate has not reached FAPI yet leaves the template suspended there; the reconcile must not
// read that as a FAPI-side stop and cancel the subscription again.
func TestReview4M5_ReconcileStopsSkipsAPendingActivate(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sv, pid := e.paidSubscription(t, "r4m5@example.com")
	e.s.RunTasksOnce()
	ctx, cancel := fapiCtx()
	e.s.pay.fapi.SetPeriodicStatus(ctx, pid, "suspended") // the cancel reached FAPI
	cancel()
	e.s.queueTask(e.s.db, "activate", sv.ID, map[string]any{"periodic": pid}) // the resume's activate, not run yet
	e.s.db.Exec(`UPDATE provider_tasks SET status = 'failed' WHERE kind = 'activate'`)
	e.clk.advance(time.Duration(*sv.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - 24*time.Hour)
	e.s.ReconcileOnce()
	if got := e.subRowOf(t, p.UserID); got.cancelAt.Valid {
		t.Fatal("the reconcile cancelled a resumed subscription whose activate is still unsettled")
	}
}

// M6: an earlier first payment flagged offer_mismatch, amount_mismatch or account_deleted granted nothing: the first
// real purchase may still be withdrawn.
func TestReview4M6_UngrantedFirstPaymentIsNoEarlierPurchase(t *testing.T) {
	for _, flag := range []string{"offer_mismatch", "amount_mismatch", "account_deleted"} {
		t.Run(flag, func(t *testing.T) {
			e := newBillingEnv(t)
			e.mapOffers(t)
			p := e.customer(t, "r4m6-"+flag+"@example.com")
			e.s.db.Exec(`INSERT INTO payments (user_id, kind, plan_id, period, amount, status, method, provider_invoice_id, flag, created_at, paid_at, updated_at)
				VALUES (?, 'first', ?, 'monthly', 1990, 'paid', 'Card', 9601, ?, ?, ?, ?)`, p.UserID, e.planID(t, "live"), flag, e.s.nowMs(), e.s.nowMs(), e.s.nowMs())
			e.clk.advance(time.Hour)
			st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
			if err != nil {
				t.Fatal(err)
			}
			e.payCheckout(t, st)
			v, err := e.s.WithdrawalQuote(p)
			if err != nil || !v.Eligible {
				t.Fatalf("withdrawal %+v %v: a %s payment granted nothing", v, err, flag)
			}
		})
	}
}

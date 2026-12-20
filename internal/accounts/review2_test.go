package accounts

import (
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

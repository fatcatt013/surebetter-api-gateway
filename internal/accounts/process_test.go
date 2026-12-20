package accounts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
)

func TestProcess_PaidWebhookStartsTheSubscription(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "e2e@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	res := e.payCheckout(t, st)
	sub, _ := e.s.Subscription(p.UserID)
	if sub == nil || sub.State != StateActive || sub.PlanName != "Live" {
		t.Fatalf("after the paid webhook: %+v (hooks %v)", sub, e.hooksSent())
	}
	v, _ := e.s.CheckoutStatus(p, st.Token)
	if v.Status != "paid" || v.InvoiceNo == "" || v.NextChargeAt == nil {
		t.Fatalf("checkout = %+v", v)
	}
	if len(e.rec.access) == 0 || e.rec.access[len(e.rec.access)-1] != p.UserID {
		t.Fatal("AccessChanged not called after the commit")
	}
	// Replays: the same webhook again, the return page, the reconcile path — nothing changes.
	for i := 0; i < 2; i++ {
		if out, err := e.s.processInvoice(res.InvoiceID); err != nil || out != "duplicate" {
			t.Fatalf("replay %d: %q %v", i, out, err)
		}
	}
	if v, err := e.s.ReturnCheckout(p, st.Token, res.Path); err != nil || v.Status != "paid" {
		t.Fatalf("return = %+v, %v", v, err)
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM payments`).Scan(&n)
	if n != 1 {
		t.Fatalf("payments = %d after replays, want 1", n)
	}
}

func TestProcess_ReturnBeforeTheWebhook(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.fake.SetHooksOff(true) // the webhook is late: only the return page knows
	p := e.customer(t, "ret@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	res := e.payCheckout(t, st)
	if sub, _ := e.s.Subscription(p.UserID); sub != nil {
		t.Fatal("no webhook yet: no subscription yet")
	}
	v, err := e.s.ReturnCheckout(p, st.Token, res.Path)
	if err != nil || v.Status != "paid" {
		t.Fatalf("return = %+v, %v", v, err)
	}
	var ch string
	e.s.db.QueryRow(`SELECT channel FROM provider_events ORDER BY id DESC LIMIT 1`).Scan(&ch)
	if ch != "return" {
		t.Fatalf("last provider event channel %q", ch)
	}
}

func TestProcess_MatchByEmailWhenTheTokenIsMissing(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "notoken@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	st.PayPath = strings.Replace(st.PayPath, "fapi-form-customField-20="+st.Token, "fapi-form-customField-20=", 1)
	e.payCheckout(t, st)
	if sub, _ := e.s.Subscription(p.UserID); sub == nil || sub.PlanName != "Live" {
		t.Fatalf("fallback match by email + item code failed: %+v", sub)
	}
}

func TestProcess_UnknownAndUnpaid(t *testing.T) {
	e := newBillingEnv(t)
	if out, err := e.s.processInvoice(424242); err != nil || out != "unknown_invoice" {
		t.Fatalf("unknown invoice: %q %v", out, err)
	}
	ctx := context.Background()
	inv, _ := e.s.pay.fapi.CreateInvoice(ctx, fapi.NewInvoice{Client: 1, ItemName: "x", Amount: 100})
	if out, _ := e.s.processInvoice(inv.ID); out != "not_paid" {
		t.Fatalf("unpaid invoice: %q", out)
	}
	_ = time.Second
}

func TestProcess_CancelledInvoiceFailsThePendingCheckout(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "cancel@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	ctx := context.Background()
	inv, _ := e.s.pay.fapi.CreateInvoice(ctx, fapi.NewInvoice{Client: 1, ItemName: "x", Amount: 1990})
	e.s.db.Exec(`UPDATE checkouts SET provider_invoice_id = ? WHERE token = ?`, inv.ID, st.Token)
	e.s.pay.fapi.CancelInvoice(ctx, inv.ID, "test") // the fake sends the cancelled webhook
	if v, _ := e.s.CheckoutStatus(p, st.Token); v.Status != "failed" || v.Failure != "Payment not completed" {
		t.Fatalf("checkout after cancelled = %+v", v)
	}
}

// C2: a paid proforma and its tax document are one payment; a second order carrying a used token grants nothing.
func TestProcess_ProformaAndChildApplyOnce(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "proforma@example.com")
	st, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	code := "LIVE-M"
	items := []fapi.Item{{Name: "m", Code: &code, Price: 1990, Count: 1, Type: "service"}}
	field := []fapi.CustomField{{ID: testCheckoutField, Value: st.Token}}
	proforma := paidInvoice{inv: fapi.Invoice{ID: 9001, Number: "P1", Type: "proforma", Paid: true, Client: 5, Total: 1990,
		PeriodicInvoice: i64p(950), Items: items, CustomFields: field}, docID: 9002, docNo: "20260009"}
	if out, _, err := e.s.applyPaid(proforma); err != nil || out != "applied" {
		t.Fatalf("proforma: %q %v", out, err)
	}
	child := paidInvoice{inv: fapi.Invoice{ID: 9002, Number: "20260009", Type: "invoice", Paid: true, Client: 5, Total: 1990,
		Parent: i64p(9001), PeriodicInvoice: i64p(950), Items: items, CustomFields: field}, docID: 9002, docNo: "20260009"}
	if out, _, err := e.s.applyPaid(child); err != nil || out != "duplicate" {
		t.Fatalf("its tax document: %q %v (must not apply again)", out, err)
	}
	// The child arriving without the token and without a periodic invoice must not become a renewal either.
	bare := paidInvoice{inv: fapi.Invoice{ID: 9003, Number: "20260010", Type: "invoice", Paid: true, Total: 1990, Parent: i64p(9001)}}
	if out, _, err := e.s.applyPaid(bare); err != nil || out != "duplicate" {
		t.Fatalf("child by parent: %q %v", out, err)
	}
	// Another paid order with the same (already paid) token: nothing granted, recorded flagged unmatched on the account
	// of FAPI's client (review 2, I5).
	again := paidInvoice{inv: fapi.Invoice{ID: 9100, Number: "P2", Type: "invoice", Paid: true, Client: 5, Total: 1990,
		PeriodicInvoice: i64p(951), Items: items, CustomFields: field}, docID: 9100, docNo: "P2"}
	if out, _, err := e.s.applyPaid(again); err != nil || out != "unmatched" {
		t.Fatalf("replayed token: %q %v", out, err)
	}
	var pays, subs int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM payments WHERE flag = ''`).Scan(&pays)
	e.s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ?`, p.UserID).Scan(&subs)
	if pays != 1 || subs != 1 || e.payFlag(t, 9100) != "unmatched" {
		t.Fatalf("payments %d subscriptions %d, want 1 and 1 (+ the replay flagged unmatched)", pays, subs)
	}
}

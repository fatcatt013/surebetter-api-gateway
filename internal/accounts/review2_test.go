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

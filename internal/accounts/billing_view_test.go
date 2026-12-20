package accounts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func withPrincipal(r *http.Request, p Principal) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
}

func TestBillingView_PaidAndPastDue(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.paidSubscription(t, "view@example.com")
	v, err := e.s.MyBilling(p)
	if err != nil || v.Subscription == nil || v.Method != "Card" || len(v.Invoices) != 1 || v.Invoices[0].Kind != "invoice" ||
		v.Billing.Name != testBilling.Name || v.PastDue != nil || v.Payments != "on" {
		t.Fatalf("billing view = %+v, %v", v, err)
	}
	e.fake.Fail(pid, false)
	v, _ = e.s.MyBilling(p)
	grace := e.s.graceFor("") // the effective grace: at least 7 days while payments are on
	if v.PastDue == nil || v.PastDue.Attempt != 1 || v.PastDue.Of != maxRetries || v.PastDue.Amount != 1990 ||
		v.PastDue.AccessUntil != *sub.CurrentPeriodEnd+grace.Milliseconds() {
		t.Fatalf("past due = %+v (grace %v)", v.PastDue, grace)
	}
	me, _ := e.s.Me(p)
	if me.Plan == nil || !me.Plan.PastDue || me.Plan.AccessUntil == nil || *me.Plan.AccessUntil != v.PastDue.AccessUntil {
		t.Fatalf("/me must carry the past-due hint and the same access-until as the billing view: %+v", me.Plan)
	}
}

func TestBillingView_PendingChangeAndHint(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "pend@example.com")
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st)
	if _, err := e.s.ChangeSubscription(p, ChangeInput{Plan: "live", Period: PeriodMonthly}); err != nil {
		t.Fatal(err)
	}
	v, _ := e.s.MyBilling(p)
	if v.Pending == nil || v.Pending.Plan != "Live" {
		t.Fatalf("pending = %+v", v.Pending)
	}
	if me, _ := e.s.Me(p); me.Plan == nil || !me.Plan.PendingChange {
		t.Fatalf("/me pending_change hint missing: %+v", me.Plan)
	}
}

func TestBillingView_InvoicePDFOnlyOwn(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "pdf@example.com")
	q, _, _ := e.paidSubscription(t, "other@example.com")
	v, _ := e.s.MyBilling(p)
	pdf, err := e.s.InvoicePDF(p, "invoice", v.Invoices[0].ID)
	if err != nil || !strings.HasPrefix(string(pdf), "%PDF") {
		t.Fatalf("own PDF: %d bytes, %v", len(pdf), err)
	}
	if _, err := e.s.InvoicePDF(q, "invoice", v.Invoices[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("someone else's PDF: %v", err)
	}
	if _, err := e.s.InvoicePDF(p, "bogus", v.Invoices[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown kind: %v", err)
	}
}

func TestBillingView_CreditNoteListedWithPDF(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "cn@example.com")
	if _, err := e.s.RefundPayment(owner, paymentOf(t, e, p.UserID), RefundInput{Amount: 100, Reason: "other"}); err != nil {
		t.Fatal(err)
	}
	e.s.RunTasksOnce()
	v, _ := e.s.MyBilling(p)
	var cn *InvoiceRow
	for i := range v.Invoices {
		if v.Invoices[i].Kind == "credit_note" {
			cn = &v.Invoices[i]
		}
	}
	if cn == nil || cn.Amount != -100 {
		t.Fatalf("invoices = %+v", v.Invoices)
	}
	if pdf, err := e.s.InvoicePDF(p, "credit_note", cn.ID); err != nil || !strings.HasPrefix(string(pdf), "%PDF") {
		t.Fatalf("credit note PDF: %v", err)
	}
}

func TestBillingView_ReadableWhilePaymentsOff(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "off@example.com")
	e.s.SetPayments(PaymentsConfig{Provider: "off"}, nil)
	v, err := e.s.MyBilling(p)
	if err != nil || v.Payments != "off" || len(v.Invoices) != 1 {
		t.Fatalf("history must stay readable: %+v, %v", v, err)
	}
	if _, err := e.s.InvoicePDF(p, "invoice", v.Invoices[0].ID); !errors.Is(err, ErrPaymentsOff) {
		t.Fatalf("pdf while off: %v", err)
	}
}

func TestBillingDetails_SaveValidates(t *testing.T) {
	e := newBillingEnv(t)
	p := e.customer(t, "details@example.com")
	b := *testBilling
	b.ICO = "123"
	var fe *FieldError
	if err := e.s.SaveBillingDetails(p, b); !errors.As(err, &fe) || fe.Field != "ico" {
		t.Fatalf("bad IČO: %v", err)
	}
	if err := e.s.SaveBillingDetails(p, *testBilling); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	e.s.handleMyBilling(rr, withPrincipal(httptest.NewRequest(http.MethodGet, "/api/me/billing", nil), p))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"name":"`+testBilling.Name) {
		t.Fatalf("GET billing: %d %s", rr.Code, rr.Body.String())
	}
}

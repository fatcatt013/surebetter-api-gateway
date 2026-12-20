package accounts

import (
	"context"
	"errors"
	"testing"

	"github.com/surebetter/api-gateway/internal/fapi"
)

func paymentOf(t *testing.T, e *billingEnv, userID int64) int64 {
	t.Helper()
	var id int64
	if err := e.s.db.QueryRow(`SELECT id FROM payments WHERE user_id = ? ORDER BY id DESC LIMIT 1`, userID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// refundHook wraps the provider so a test controls what the refund call answers.
type refundHook struct {
	billingProvider
	refund func(ctx context.Context, inner billingProvider, id, amount int64, reason string) (fapi.Payment, error)
	calls  int
}

func (h *refundHook) Refund(ctx context.Context, id, amount int64, reason string) (fapi.Payment, error) {
	h.calls++
	return h.refund(ctx, h.billingProvider, id, amount, reason)
}

func (e *billingEnv) hookRefund(f func(ctx context.Context, inner billingProvider, id, amount int64, reason string) (fapi.Payment, error)) *refundHook {
	h := &refundHook{billingProvider: e.s.pay.fapi, refund: f}
	e.s.pay.fapi = h
	return h
}

// fapiRefunded is what FAPI says is refunded of the payment of invoice invID.
func (e *billingEnv) fapiRefunded(t *testing.T, invID int64) int64 {
	t.Helper()
	ctx := context.Background()
	inv, err := e.s.pay.fapi.Invoice(ctx, invID)
	if err != nil {
		t.Fatal(err)
	}
	pays, err := e.s.pay.fapi.PaymentsForInvoice(ctx, inv.ID, inv.Number)
	if err != nil || len(pays) != 1 {
		t.Fatalf("payments %v, %v", pays, err)
	}
	return pays[0].RefundedAmount.Kc()
}

func invoiceOfPayment(t *testing.T, e *billingEnv, payID int64) int64 {
	t.Helper()
	var inv int64
	e.s.db.QueryRow(`SELECT provider_invoice_id FROM payments WHERE id = ?`, payID).Scan(&inv)
	return inv
}

func TestRefund_PartialThenFullWithCreditNotes(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, _ := e.paidSubscription(t, "refund@example.com")
	pay := paymentOf(t, e, p.UserID)
	r, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 500, Reason: "service_issue"})
	if err != nil || r.Status != "done" || r.Amount != 500 {
		t.Fatalf("partial refund = %+v, %v", r, err)
	}
	r, _ = e.s.refundView(r.ID)
	if r.CreditNoteNo == "" {
		t.Fatalf("credit note not made: %+v", r)
	}
	var status string
	var refunded int64
	e.s.db.QueryRow(`SELECT status, refunded FROM payments WHERE id = ?`, pay).Scan(&status, &refunded)
	if status != "partially_refunded" || refunded != 500 {
		t.Fatalf("payment %q refunded %d", status, refunded)
	}
	if _, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 2000, Reason: "other"}); !errors.Is(err, ErrRefundTooLarge) {
		t.Fatalf("over the rest: %v", err)
	}
	r, err = e.s.RefundPayment(a, pay, RefundInput{Full: true, Reason: "customer_request", EndSubscription: true})
	if err != nil || r.Amount != 1490 {
		t.Fatalf("full rest = %+v, %v", r, err)
	}
	e.s.db.QueryRow(`SELECT status FROM payments WHERE id = ?`, pay).Scan(&status)
	if sub, _ := e.s.Subscription(p.UserID); status != "refunded" || sub != nil {
		t.Fatalf("after the full refund: payment %q, subscription %+v (End subscription now)", status, sub)
	}
	if got := e.fapiRefunded(t, invoiceOfPayment(t, e, pay)); got != 1990 {
		t.Fatalf("FAPI refunded %d", got)
	}
	var audits int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'payment.refunded'`).Scan(&audits)
	if audits != 2 {
		t.Fatalf("audit rows %d", audits)
	}
}

func TestRefund_GatewayRefusalIsFailedAndRetryRefundsOnce(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, _ := e.paidSubscription(t, "refusal@example.com")
	pay := paymentOf(t, e, p.UserID)
	e.fake.FailNextRefund("Gateway refused")
	if _, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 100, Reason: "other"}); !errors.Is(err, ErrProvider) {
		t.Fatalf("refusal: %v", err)
	}
	var st string
	e.s.db.QueryRow(`SELECT status FROM refunds ORDER BY id DESC LIMIT 1`).Scan(&st)
	if st != "failed" {
		t.Fatalf("refused refund row %q", st)
	}
	if _, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 100, Reason: "other"}); err != nil {
		t.Fatal(err)
	}
	if got := e.fapiRefunded(t, invoiceOfPayment(t, e, pay)); got != 100 {
		t.Fatalf("FAPI refunded %d, want exactly 100", got)
	}
}

// The answer is lost after FAPI refunded: the refunded amount before and after proves it, nothing is refunded twice.
func TestRefund_LostAnswerIsResolvedFromRefundedAmount(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, _ := e.paidSubscription(t, "lost@example.com")
	pay := paymentOf(t, e, p.UserID)
	h := e.hookRefund(func(ctx context.Context, in billingProvider, id, amount int64, reason string) (fapi.Payment, error) {
		in.Refund(ctx, id, amount, reason)
		return fapi.Payment{}, context.DeadlineExceeded
	})
	r, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 100, Reason: "other"})
	if err != nil || r.Status != "done" {
		t.Fatalf("lost answer = %+v, %v", r, err)
	}
	var refunded int64
	e.s.db.QueryRow(`SELECT refunded FROM payments WHERE id = ?`, pay).Scan(&refunded)
	if refunded != 100 || h.calls != 1 || e.fapiRefunded(t, invoiceOfPayment(t, e, pay)) != 100 {
		t.Fatalf("refunded %d, calls %d", refunded, h.calls)
	}
}

// The call never reached FAPI and we cannot tell: unknown, blocks another refund of the payment, resolves by check.
func TestRefund_UnknownBlocksAndChecksAgainstFAPI(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, _ := e.paidSubscription(t, "unknown@example.com")
	pay := paymentOf(t, e, p.UserID)
	e.hookRefund(func(ctx context.Context, in billingProvider, id, amount int64, reason string) (fapi.Payment, error) {
		return fapi.Payment{}, fapi.ErrRefundUnknown // an error_info shape we do not know: never "failed"
	})
	r, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 100, Reason: "other"})
	if err != nil || r.Status != "unknown" {
		t.Fatalf("unknown = %+v, %v", r, err)
	}
	if _, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 100, Reason: "other"}); !errors.Is(err, ErrRefundInFlight) {
		t.Fatalf("a second refund while one is unknown: %v", err)
	}
	r, err = e.s.ResolveRefund(a, r.ID, "check", "")
	if err != nil || r.Status != "failed" {
		t.Fatalf("FAPI refunded nothing: check = %+v, %v", r, err)
	}
	e.s.pay.fapi = e.s.pay.fapi.(*refundHook).billingProvider
	if _, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 100, Reason: "other"}); err != nil {
		t.Fatal(err)
	}
	if got := e.fapiRefunded(t, invoiceOfPayment(t, e, pay)); got != 100 {
		t.Fatalf("FAPI refunded %d", got)
	}
}

func TestRefund_RefusesWhenFAPIShowsMoreRefundedThanWeKnow(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := testActor(t, e.s)
	p, _, _ := e.paidSubscription(t, "differs@example.com")
	pay := paymentOf(t, e, p.UserID)
	ctx := context.Background()
	inv, _ := e.s.pay.fapi.Invoice(ctx, invoiceOfPayment(t, e, pay))
	pays, _ := e.s.pay.fapi.PaymentsForInvoice(ctx, inv.ID, inv.Number)
	e.s.pay.fapi.Refund(ctx, pays[0].ID, 300, "in FAPI's own admin") // we were not told
	if _, err := e.s.RefundPayment(a, pay, RefundInput{Amount: 100, Reason: "other"}); !errors.Is(err, ErrProvider) {
		t.Fatalf("differing refunded amount: %v", err)
	}
	if got := e.fapiRefunded(t, inv.ID); got != 300 {
		t.Fatalf("nothing more may be refunded: %d", got)
	}
}

func TestRefund_CreditNoteMadeInFAPIIsRecordedOnce(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "fapicn@example.com")
	var inv int64
	e.s.db.QueryRow(`SELECT provider_document_id FROM payments WHERE user_id = ?`, p.UserID).Scan(&inv)
	cn, err := e.fake.StaffCreditNote(inv, 300) // the form action credit_note → processInvoice
	if err != nil {
		t.Fatal(err)
	}
	var kind string
	var amount int64
	e.s.db.QueryRow(`SELECT kind, amount FROM refunds`).Scan(&kind, &amount)
	if kind != "fapi" || amount != 300 {
		t.Fatalf("refund from a FAPI credit note: %q %d", kind, amount)
	}
	if out, err := e.s.processInvoice(cn); err != nil || out != "duplicate" {
		t.Fatalf("same credit note again: %q, %v", out, err)
	}
	var n int
	var refunded int64
	e.s.db.QueryRow(`SELECT COUNT(*) FROM refunds`).Scan(&n)
	e.s.db.QueryRow(`SELECT refunded FROM payments WHERE user_id = ?`, p.UserID).Scan(&refunded)
	if n != 1 || refunded != 300 {
		t.Fatalf("refunds %d, refunded %d", n, refunded)
	}
}

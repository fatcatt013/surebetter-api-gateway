package accounts

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminPayments_ListTilesFilters(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, pid := e.paidSubscription(t, "a1@example.com")
	q, _, _ := e.paidSubscription(t, "a2@example.com")
	e.fake.Fail(pid, false)
	if _, err := e.s.RefundPayment(owner, paymentOf(t, e, q.UserID), RefundInput{Amount: 100, Reason: "other"}); err != nil {
		t.Fatal(err)
	}
	page, err := e.s.ListPayments(PaymentFilter{Range: "30d"})
	if err != nil || len(page.Rows) != 3 || page.Tiles.Collected != 3980 || page.Tiles.Refunded != 100 ||
		page.Tiles.FailedOpen != 1 || page.Tiles.PastDue != 1 {
		t.Fatalf("page = %+v, %v", page.Tiles, err)
	}
	failed, _ := e.s.ListPayments(PaymentFilter{Range: "30d", Status: "failed"})
	if len(failed.Rows) != 1 || failed.Rows[0].Email != "a1@example.com" || failed.Rows[0].Attempts != 1 || failed.Rows[0].Refundable != 0 {
		t.Fatalf("failed chip = %+v", failed.Rows)
	}
	refunded, _ := e.s.ListPayments(PaymentFilter{Range: "30d", Status: "refunded"})
	if len(refunded.Rows) != 1 || refunded.Rows[0].Refundable != 1890 || refunded.Rows[0].Refunded != 100 {
		t.Fatalf("refunded chip = %+v", refunded.Rows)
	}
	mine, _ := e.s.ListPayments(PaymentFilter{Range: "all", UserID: p.UserID})
	if len(mine.Rows) != 2 {
		t.Fatalf("customer filter rows %d", len(mine.Rows))
	}
	var fe *FieldError
	if _, err := e.s.ListPayments(PaymentFilter{Status: "bogus"}); !errors.As(err, &fe) {
		t.Fatalf("bad status: %v", err)
	}
}

func TestAdminPayments_RefundableExcludesInFlight(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "inflight@example.com")
	pay := paymentOf(t, e, p.UserID)
	e.s.db.Exec(`INSERT INTO refunds (payment_id, user_id, kind, amount, reason, status, created_at, updated_at)
		VALUES (?, ?, 'staff', 500, 'other', 'unknown', 1, 1)`, pay, p.UserID)
	page, _ := e.s.ListPayments(PaymentFilter{Range: "all", UserID: p.UserID})
	if len(page.Rows) != 1 || page.Rows[0].Refundable != 1490 {
		t.Fatalf("an unknown refund must not be offered again: %+v", page.Rows)
	}
}

func TestAdminPayments_LinkAndSend(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.fake.SetRenewalPaths(true)
	p, _, pid := e.paidSubscription(t, "link3@example.com")
	e.fake.Fail(pid, false)
	var failedPay int64
	e.s.db.QueryRow(`SELECT id FROM payments WHERE user_id = ? AND status = 'failed'`, p.UserID).Scan(&failedPay)
	if _, err := e.s.PaymentLink(999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown payment: %v", err)
	}
	link, err := e.s.PaymentLink(failedPay)
	if err != nil || link == "" {
		t.Fatalf("link %q, %v", link, err)
	}
	var paidPay int64
	e.s.db.QueryRow(`SELECT id FROM payments WHERE user_id = ? AND status = 'paid'`, p.UserID).Scan(&paidPay)
	if _, err := e.s.PaymentLink(paidPay); !errors.Is(err, ErrNothingPending) {
		t.Fatalf("a paid payment has no link: %v", err)
	}
	e.s.SetMailer(OffMailer{})
	if err := e.s.SendPaymentLink(owner, failedPay); !errors.Is(err, ErrEmailOff) {
		t.Fatalf("send while email is off: %v", err)
	}
	e.s.SetMailer(LogMailer{})
	if err := e.s.SendPaymentLink(owner, failedPay); err != nil {
		t.Fatal(err)
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM email_log WHERE kind = 'payment_link' AND user_id = ?`, p.UserID).Scan(&n)
	if n != 1 {
		t.Fatalf("payment_link mails %d", n)
	}
	var audits int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'payment.link_sent'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("audit rows %d", audits)
	}
}

func TestCustomerDetail_MoneyParts(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "money@example.com")
	if _, err := e.s.RefundPayment(owner, paymentOf(t, e, p.UserID), RefundInput{Amount: 90, Reason: "other"}); err != nil {
		t.Fatal(err)
	}
	d, err := e.s.Customer(p.UserID)
	if err != nil || d.Money == nil || d.Money.LifetimePaid != 1900 || len(d.Money.Payments) != 1 || len(d.Money.Refunds) != 1 {
		t.Fatalf("money = %+v, %v", d.Money, err)
	}
	rows, _ := e.s.ListCustomers(CustomerFilter{})
	found := false
	for _, r := range rows.Rows {
		if r.ID == p.UserID {
			found = true
			if r.LifetimePaid != 1900 {
				t.Fatalf("list lifetime paid %d", r.LifetimePaid)
			}
		}
	}
	if !found {
		t.Fatal("customer missing from the list")
	}
}

func TestAdminPayments_HandlerList(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.paidSubscription(t, "h@example.com")
	rr := httptest.NewRecorder()
	e.s.handleListPayments(rr, httptest.NewRequest(http.MethodGet, "/api/admin/payments?range=30d&status=paid", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"collected":1990`) {
		t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
	}
}

package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
)

func TestWithdrawal_QuoteAndWithdraw(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.paidSubscription(t, "withdraw@example.com")
	total := daysBetween(e.s.nowMs(), *sub.CurrentPeriodEnd)
	q, err := e.s.WithdrawalQuote(p)
	if err != nil || !q.Eligible || q.Paid != 1990 || q.UsedDays != 0 || q.TotalDays != total || q.Refund != 1990 {
		t.Fatalf("day-one quote = %+v, %v", q, err)
	}
	e.clk.advance(10 * 24 * time.Hour)
	q, _ = e.s.WithdrawalQuote(p)
	if q.UsedDays != 10 || q.Refund != withdrawalRefund(1990, 10, total) || q.RefundBy != e.s.nowMs()+14*86_400_000 {
		t.Fatalf("day-ten quote = %+v", q)
	}
	res, err := e.s.Withdraw(p)
	if err != nil || res.RefundResult.Status != "done" {
		t.Fatalf("withdraw = %+v, %v", res, err)
	}
	if got, _ := e.s.Subscription(p.UserID); got != nil {
		t.Fatal("access must end now")
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("template %q", st)
	}
	var mails int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM email_log WHERE kind = 'withdrawal_confirmed'`).Scan(&mails)
	if mails != 1 {
		t.Fatalf("withdrawal_confirmed mails %d", mails)
	}
	if _, err := e.s.Withdraw(p); err == nil {
		t.Fatal("a second withdrawal must find nothing to withdraw from")
	}
	var refunds int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM refunds`).Scan(&refunds)
	if refunds != 1 {
		t.Fatalf("refunds %d", refunds)
	}
}

func TestWithdrawal_Refusals(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "late@example.com")
	e.clk.advance(15 * 24 * time.Hour)
	if q, _ := e.s.WithdrawalQuote(p); q.Eligible || q.Reason != "window_over" {
		t.Fatalf("after 14 days: %+v", q)
	}
	if _, err := e.s.Withdraw(p); !errors.Is(err, ErrNotWithdrawable) {
		t.Fatalf("withdraw after 14 days: %v", err)
	}
	q2, _, pid2 := e.paidSubscription(t, "renewed@example.com")
	e.clk.advance(31 * 24 * time.Hour)
	e.fake.Renew(pid2)
	if q, _ := e.s.WithdrawalQuote(q2); q.Eligible || q.Reason != "renewed" {
		t.Fatalf("after a renewal: %+v", q)
	}
}

func TestWithdrawal_OnlyTheFirstPaidSubscriptionEver(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, _ := e.paidSubscription(t, "again@example.com")
	// An older paid subscription of the same account: this one is not the first.
	e.s.db.Exec(`UPDATE payments SET created_at = created_at + 1000 WHERE user_id = ?`, p.UserID)
	e.s.db.Exec(`INSERT INTO payments (user_id, kind, amount, status, provider_invoice_id, created_at, updated_at)
		VALUES (?, 'first', 1990, 'paid', 999999, 1, 1)`, p.UserID)
	if q, _ := e.s.WithdrawalQuote(p); q.Eligible || q.Reason != "not_first" {
		t.Fatalf("second purchase ever: %+v (sub %d)", q, sub.ID)
	}
}

// A refund that failed leaves the subscription untouched; one that is unknown still ends access once.
func TestWithdrawal_RefundFailsOrIsUnknown(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "wfail@example.com")
	e.fake.FailNextRefund("Gateway refused")
	if _, err := e.s.Withdraw(p); !errors.Is(err, ErrProvider) {
		t.Fatalf("refused refund: %v", err)
	}
	if got, _ := e.s.Subscription(p.UserID); got == nil {
		t.Fatal("a failed refund must not end access")
	}
	e.hookRefund(func(ctx context.Context, in billingProvider, id, amount int64, reason string) (fapi.Payment, error) {
		return fapi.Payment{}, fapi.ErrRefundUnknown
	})
	res, err := e.s.Withdraw(p)
	if err != nil || res.RefundResult.Status != "unknown" {
		t.Fatalf("unknown refund: %+v, %v", res, err)
	}
	if got, _ := e.s.Subscription(p.UserID); got != nil {
		t.Fatal("access ends even when the refund outcome is unknown")
	}
}

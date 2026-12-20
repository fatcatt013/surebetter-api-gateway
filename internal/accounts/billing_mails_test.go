package accounts

import (
	"testing"
	"time"
)

func remindCount(e *billingEnv, kind string) (n int) {
	e.s.db.QueryRow(`SELECT COUNT(*) FROM email_log WHERE kind = ?`, kind).Scan(&n)
	return
}

func TestReminders_TrialAndPlanEndOnce(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.s.SetMailer(LogMailer{})
	p := e.customer(t, "remind@example.com")
	e.s.db.Exec(`UPDATE users SET email_verified_at = 1 WHERE id = ?`, p.UserID)
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	e.payCheckout(t, st)
	sub, _ := e.s.Subscription(p.UserID)
	toward := func(target int64) { e.clk.advance(time.Duration(target-e.s.nowMs()) * time.Millisecond) }

	toward(*sub.TrialEnd - 3*86_400_000)
	e.s.SendReminders()
	if n := remindCount(e, "trial_ends"); n != 0 {
		t.Fatalf("3 days before: %d trial_ends", n)
	}
	toward(*sub.TrialEnd - 47*3_600_000)
	e.s.SendReminders()
	e.s.SendReminders()
	if n := remindCount(e, "trial_ends"); n != 1 {
		t.Fatalf("2 days before, twice: %d trial_ends, want 1", n)
	}

	q, qsub, _ := e.paidSubscription(t, "planend@example.com")
	if _, err := e.s.CancelSubscription(q, CancelInput{Reason: "taking_break"}); err != nil {
		t.Fatal(err)
	}
	toward(*qsub.CurrentPeriodEnd - 4*86_400_000)
	e.s.SendReminders()
	if n := remindCount(e, "plan_ends"); n != 0 {
		t.Fatalf("4 days before: %d plan_ends", n)
	}
	toward(*qsub.CurrentPeriodEnd - 70*3_600_000)
	e.s.SendReminders()
	e.s.SendReminders()
	if n := remindCount(e, "plan_ends"); n != 1 {
		t.Fatalf("3 days before, twice: %d plan_ends, want 1", n)
	}
}

func TestReminders_NothingWhileEmailOffAndNoStaleMailLater(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	e.s.SetMailer(OffMailer{})
	q, qsub, _ := e.paidSubscription(t, "off@example.com")
	e.s.CancelSubscription(q, CancelInput{Reason: "taking_break"})
	e.clk.advance(time.Duration(*qsub.CurrentPeriodEnd-e.s.nowMs())*time.Millisecond - 50*time.Hour)
	e.s.SendReminders()
	e.s.SetMailer(LogMailer{})
	e.s.SendReminders()
	if n := remindCount(e, "plan_ends"); n != 0 {
		t.Fatalf("a reminder due while email was off must not be mailed later: %d", n)
	}
}

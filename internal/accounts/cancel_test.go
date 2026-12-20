package accounts

import (
	"errors"
	"testing"
	"time"
)

func TestCancel_AtPeriodEndAndResume(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.paidSubscription(t, "cancel1@example.com")
	got, err := e.s.CancelSubscription(p, CancelInput{Reason: "too_expensive", Comment: "later maybe"})
	if err != nil || got.State != StateCancels || *got.CancelAt != *sub.CurrentPeriodEnd {
		t.Fatalf("cancel = %+v, %v", got, err)
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("FAPI template %q, want suspended", st)
	}
	if _, err := e.s.CancelSubscription(p, CancelInput{Reason: "other"}); !errors.Is(err, ErrAlreadyCancelled) {
		t.Fatalf("second cancel: %v", err)
	}
	got, err = e.s.ResumeSubscription(p)
	if err != nil || got.State != StateActive || got.CancelAt != nil {
		t.Fatalf("resume = %+v, %v", got, err)
	}
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid); st != "active" {
		t.Fatalf("FAPI template %q, want active", st)
	}
	var reason string
	e.s.db.QueryRow(`SELECT cancel_reason FROM subscriptions WHERE id = ?`, sub.ID).Scan(&reason)
	if reason != "" {
		t.Fatalf("a resumed subscription keeps no cancel reason: %q", reason)
	}
	var audited string
	e.s.db.QueryRow(`SELECT detail FROM audit_log WHERE action = 'subscription.cancel_scheduled'`).Scan(&audited)
	if audited == "" {
		t.Fatal("the cancel is audited")
	}
}

func TestCancel_ReasonAndPastEnd(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, _ := e.paidSubscription(t, "cancel2@example.com")
	var fe *FieldError
	if _, err := e.s.CancelSubscription(p, CancelInput{Reason: "bored"}); !errors.As(err, &fe) {
		t.Fatalf("unknown reason: %v", err)
	}
	e.s.CancelSubscription(p, CancelInput{Reason: "taking_break"})
	e.clk.advance(32 * 24 * time.Hour)
	if _, err := e.s.ResumeSubscription(p); !errors.Is(err, ErrNothingPending) {
		t.Fatalf("resume after the end: %v", err)
	}
}

func TestCancel_FAPISideStop(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, sub, pid := e.paidSubscription(t, "fapistop@example.com")
	if err := e.fake.CustomerStop(pid); err != nil { // form action "stopped"
		t.Fatal(err)
	}
	got, _ := e.s.Subscription(p.UserID)
	if got.State != StateCancels || *got.CancelAt != *sub.CurrentPeriodEnd {
		t.Fatalf("after FAPI stop: %+v", got)
	}
	var actor string
	e.s.db.QueryRow(`SELECT actor_kind FROM audit_log WHERE action = 'subscription.cancel_scheduled' ORDER BY id DESC LIMIT 1`).Scan(&actor)
	if actor != ActorWebhook {
		t.Fatalf("audit actor %q", actor)
	}
	// Lost form action: the reconcile sees the suspended template.
	q, sub2, pid2 := e.paidSubscription(t, "fapistop2@example.com")
	e.fake.SetHooksOff(true)
	e.fake.CustomerStop(pid2)
	e.clk.advance(time.Duration(daysBetween(e.s.nowMs(), *sub2.CurrentPeriodEnd)-1) * 24 * time.Hour)
	e.s.ReconcileOnce()
	if got, _ := e.s.Subscription(q.UserID); got.CancelAt == nil {
		t.Fatal("reconcile missed the FAPI-side stop")
	}
}

// A form action is only a hint: a stop for a template FAPI still reports active changes nothing.
func TestCancel_FormActionIsVerifiedAtFAPI(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p, _, pid := e.paidSubscription(t, "fapiforged@example.com")
	out, err := e.s.processFormAction("stopped", pid)
	if err != nil || out != "ignored" {
		t.Fatalf("stopped hint on an active template: %q, %v", out, err)
	}
	if got, _ := e.s.Subscription(p.UserID); got.CancelAt != nil {
		t.Fatal("an unverified stop must not cancel")
	}
}

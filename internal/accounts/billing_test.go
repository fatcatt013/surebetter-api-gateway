package accounts

import (
	"errors"
	"testing"
)

func TestPayments_OffByDefault(t *testing.T) {
	s, _, _ := newTestService(t)
	if err := s.requirePayments(true); !errors.Is(err, ErrPaymentsOff) {
		t.Fatalf("no provider: %v, want ErrPaymentsOff", err)
	}
	pp, err := s.PublicPlans()
	if err != nil || pp.Payments != "off" {
		t.Fatalf("public plans payments = %q (err %v), want off", pp.Payments, err)
	}
}

func TestPayments_OnAndPaused(t *testing.T) {
	e := newBillingEnv(t)
	if err := e.s.requirePayments(true); err != nil {
		t.Fatalf("provider fake: %v", err)
	}
	if pp, _ := e.s.PublicPlans(); pp.Payments != "on" {
		t.Fatalf("payments = %q, want on", pp.Payments)
	}
	if _, err := e.s.db.Exec(`UPDATE settings SET value = 'true' WHERE key = 'payments_paused'`); err != nil {
		t.Fatal(err)
	}
	e.s.clearPublicPlans()
	if err := e.s.requirePayments(true); !errors.Is(err, ErrPaymentsPaused) {
		t.Fatalf("paused sale: %v", err)
	}
	if err := e.s.requirePayments(false); err != nil {
		t.Fatalf("paused, money event: %v (must keep working)", err)
	}
	if pp, _ := e.s.PublicPlans(); pp.Payments != "paused" {
		t.Fatalf("payments = %q, want paused", pp.Payments)
	}
}

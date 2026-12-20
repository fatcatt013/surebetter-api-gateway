package accounts

import (
	"errors"
	"strings"
	"testing"
)

func TestBillingSettings_IssuerSeriesPause(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	got, err := e.s.Settings()
	if err != nil || got.Billing == nil || got.Billing.Issuer.ICO != "00000000" || got.Billing.InvoiceSeries != "SB-RRRR-" ||
		got.Billing.Provider != "fake" || got.Billing.Payments != "on" || got.Billing.Currency != "CZK" || !got.Billing.TestMode {
		t.Fatalf("settings billing = %+v, %v", got.Billing, err)
	}
	if got.Billing.WebhookURL != "" && !strings.Contains(got.Billing.WebhookURL, "token=••••") {
		t.Fatalf("the webhook URL must not show the token: %q", got.Billing.WebhookURL)
	}
	iss := got.Billing.Issuer
	iss.Name, iss.ICO = "SureBetter s.r.o.", "12345678"
	if _, err := e.s.UpdateBillingSettings(owner, BillingSettingsInput{Issuer: &iss}); err != nil {
		t.Fatal(err)
	}
	pub, _ := e.s.PublicPlans()
	if pub.Issuer.ICO != "12345678" {
		t.Fatalf("public issuer %+v", pub.Issuer)
	}
	bad := iss
	bad.ICO = "1"
	var fe *FieldError
	if _, err := e.s.UpdateBillingSettings(owner, BillingSettingsInput{Issuer: &bad}); !errors.As(err, &fe) || fe.Field != "issuer.ico" {
		t.Fatalf("bad IČO: %v", err)
	}
	empty := ""
	if _, err := e.s.UpdateBillingSettings(owner, BillingSettingsInput{InvoiceSeries: &empty}); !errors.As(err, &fe) {
		t.Fatalf("empty series: %v", err)
	}
	series := "SB-X-"
	if b, err := e.s.UpdateBillingSettings(owner, BillingSettingsInput{InvoiceSeries: &series}); err != nil || b.InvoiceSeries != series {
		t.Fatalf("series: %+v %v", b, err)
	}
	paused := true
	if b, err := e.s.UpdateBillingSettings(owner, BillingSettingsInput{PaymentsPaused: &paused}); err != nil || b.Payments != "paused" {
		t.Fatalf("pause: %+v %v", b, err)
	}
	if pub, _ := e.s.PublicPlans(); pub.Payments != "paused" {
		t.Fatalf("public plans must say paused: %q", pub.Payments)
	}
	p := e.customer(t, "paused@example.com")
	if _, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling}); !errors.Is(err, ErrPaymentsPaused) {
		t.Fatalf("checkout while paused: %v", err)
	}
	var audits int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'settings.billing_changed'`).Scan(&audits)
	if audits != 3 {
		t.Fatalf("audit rows %d, want 3 (issuer, series, pause)", audits)
	}
	back := false
	if b, _ := e.s.UpdateBillingSettings(owner, BillingSettingsInput{PaymentsPaused: &back}); b.Payments != "on" {
		t.Fatalf("reconnect: %+v", b)
	}
}

func TestBillingSettings_TestWebhookRoundTrip(t *testing.T) {
	e := newBillingEnv(t)
	if err := e.s.SendTestWebhook(owner); err != nil {
		t.Fatal(err)
	}
	h, err := e.s.webhookHealth(e.s.db)
	if err != nil || h.LastAt == nil || h.LastChannel != "test" || h.Failing {
		t.Fatalf("the test webhook was not received: %+v %v", h, err)
	}
	e.s.SetPayments(PaymentsConfig{Provider: "off"}, nil)
	if err := e.s.SendTestWebhook(owner); !errors.Is(err, ErrPaymentsOff) {
		t.Fatalf("test webhook while off: %v", err)
	}
}

package accounts

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestQuote_MonthlyTrialCoupon(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "q@example.com")
	q, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly})
	if err != nil || q.DueToday != 1990 || q.Then != 1990 || q.ThenFrom != periodEnd(e.s.nowMs(), PeriodMonthly) || q.Trial {
		t.Fatalf("live monthly = %+v, %v", q, err)
	}
	q, err = e.s.QuoteCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true})
	if err != nil || !q.Trial || q.TrialDays != 8 || q.DueToday != 99 || q.Then != 3990 || q.ThenFrom != trialEnd(e.s.nowMs(), 8) {
		t.Fatalf("pro trial = %+v, %v", q, err)
	}
	e.s.CreateCoupon(owner, CouponInput{Code: "VANOCE26", Kind: "percent", Value: 20, Duration: "first"})
	q, err = e.s.QuoteCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Coupon: "vanoce26"})
	if err != nil || q.Discount != 398 || q.DueToday != 1592 || q.Then != 1990 || q.Coupon == nil || q.Coupon.Label != "−20 % · first payment" {
		t.Fatalf("coupon = %+v, %v", q, err)
	}
	var ce *CouponError
	if _, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true, Coupon: "VANOCE26"}); !errors.As(err, &ce) || ce.Reason != "not_for_trial" {
		t.Fatalf("coupon on a trial: %v", err)
	}
}

func TestQuote_Refusals(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "r@example.com")
	if _, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "live", Period: PeriodQuarterly}); !errors.Is(err, ErrNotSellable) {
		t.Fatalf("unmapped offer: %v", err)
	}
	if _, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Trial: true}); !errors.Is(err, ErrTrialNotAvailable) {
		t.Fatalf("plan without a trial: %v", err)
	}
	if _, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "nope", Period: PeriodMonthly}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown plan: %v", err)
	}
	e.s.SetMailer(OffMailer{})
	if _, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Trial: true}); !errors.Is(err, ErrTrialNotAvailable) {
		t.Fatalf("trial while email is off: %v (Decision 29)", err)
	}
	if q, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly}); err != nil || q.TrialEligible {
		t.Fatalf("full price while email is off: %+v, %v", q, err)
	}
	e.s.db.Exec(`UPDATE settings SET value = 'true' WHERE key = 'payments_paused'`)
	if _, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly}); !errors.Is(err, ErrPaymentsPaused) {
		t.Fatalf("paused: %v", err)
	}
	e.s.SetPayments(PaymentsConfig{Provider: "off"}, nil)
	if _, err := e.s.QuoteCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly}); !errors.Is(err, ErrPaymentsOff) {
		t.Fatalf("off: %v", err)
	}
}

func TestCheckout_CreateBuildsTheFormHandoff(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	p := e.customer(t, "buyer@example.com")
	if _, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Billing: testBilling}); !errors.Is(err, ErrConsentRequired) {
		t.Fatalf("no consent: %v", err)
	}
	var fe *FieldError
	if _, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true,
		Billing: &BillingDetails{Name: "X", Street: "a", City: "b", Postcode: "1", Country: "CZ", ICO: "12"}}); !errors.As(err, &fe) || fe.Field != "ico" {
		t.Fatalf("bad IČO: %v", err)
	}
	st, err := e.s.CreateCheckout(p, CheckoutInput{Plan: "live", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(st.PayPath)
	q := u.Query()
	if u.Path != "/checkout/pay" || q.Get("token") != st.Token || q.Get("form") != "live-monthly" ||
		q.Get("fapi-form-email") != "buyer@example.com" || q.Get("fapi-form-name") != "Filip" || q.Get("fapi-form-surname") != "Urban" ||
		q.Get("fapi-form-customField-20") != st.Token || q.Get("fapi-form-city") != "Praha" {
		t.Fatalf("pay path = %s", st.PayPath)
	}
	if !strings.HasSuffix(st.ScriptURL, "/script.php?id=live-monthly") {
		t.Fatalf("script url %s", st.ScriptURL)
	}
	var billing string
	e.s.db.QueryRow(`SELECT billing_json FROM users WHERE id = ?`, p.UserID).Scan(&billing)
	if !strings.Contains(billing, `"city":"Praha"`) {
		t.Fatalf("billing details not stored: %s", billing)
	}
	v, err := e.s.CheckoutStatus(p, st.Token)
	if err != nil || v.Status != "pending" || v.AmountDue != 1990 || v.PlanName != "Live" {
		t.Fatalf("status = %+v, %v", v, err)
	}
	again, _ := e.s.CreateCheckout(p, CheckoutInput{Plan: "pro", Period: PeriodMonthly, Consent: true, Billing: testBilling})
	if v, _ := e.s.CheckoutStatus(p, st.Token); v.Status != "expired" {
		t.Fatalf("a new checkout must expire the older pending one: %q", v.Status)
	}
	other := e.customer(t, "other@example.com")
	if _, err := e.s.CheckoutStatus(other, again.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account's checkout: %v", err)
	}
	_ = time.Second
}

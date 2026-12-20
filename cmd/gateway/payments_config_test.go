package main

import "testing"

func TestPaymentsFrom(t *testing.T) {
	full := Config{PaymentsProvider: "fapi", FAPIUsername: "u", FAPIAPIKey: "k", FAPIWebhookSecret: "s", FAPICheckoutFieldID: 20,
		FAPIAPIURL: "https://api.fapi.cz", FAPIPublicURL: "https://web.fapi.cz", FAPIFormURL: "https://form.fapi.cz"}
	if pc, c := paymentsFrom(full); pc.Provider != "fapi" || c == nil || c.APIURL != "https://api.fapi.cz" || pc.CheckoutFieldID != 20 {
		t.Fatalf("full fapi config = %+v, %v", pc, c)
	}
	missing := full
	missing.FAPIWebhookSecret = ""
	if pc, c := paymentsFrom(missing); pc.Provider != "off" || c != nil {
		t.Fatalf("fapi without a webhook secret must fall back to off: %+v", pc)
	}
	if pc, _ := paymentsFrom(Config{PaymentsProvider: ""}); pc.Provider != "off" {
		t.Fatalf("empty = %q, want off", pc.Provider)
	}
	if pc, _ := paymentsFrom(Config{PaymentsProvider: "stripe"}); pc.Provider != "off" {
		t.Fatalf("unknown = %q, want off", pc.Provider)
	}
}

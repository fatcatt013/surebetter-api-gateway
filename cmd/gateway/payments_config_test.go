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
	fake := Config{PaymentsProvider: "fake", FAPIUsername: "u", FAPIAPIKey: "k", FAPIWebhookSecret: "s", FAPICheckoutFieldID: 20,
		FAPIAPIURL: "http://fake-fapi:8090", FAPIPublicURL: "http://fake-fapi:8090", FAPIFormURL: "http://localhost:8090"}
	for _, ok := range []string{"http://localhost:3000", "http://127.0.0.1:8080"} {
		fake.AppPublicURL = ok
		if pc, c := paymentsFrom(fake); pc.Provider != "fake" || c == nil {
			t.Fatalf("fake on %s must work: %+v", ok, pc)
		}
	}
	for _, bad := range []string{"https://localhost", "https://sb.example", "http://sb.example", "", "http://localhost.evil.example"} {
		fake.AppPublicURL = bad
		if pc, c := paymentsFrom(fake); pc.Provider != "off" || c != nil {
			t.Fatalf("fake with APP_PUBLIC_URL %q must be refused: %+v", bad, pc)
		}
	}
	for _, f := range []func(*Config){
		func(c *Config) { c.FAPIAPIURL = "http://api.fapi.cz" },
		func(c *Config) { c.FAPIPublicURL = "https://web.fapi.cz.evil.example" },
		func(c *Config) { c.FAPIFormURL = "https://evil.example" },
		func(c *Config) { c.FAPIAPIURL = "https://notfapi.cz" },
	} {
		bad := full
		f(&bad)
		if pc, c := paymentsFrom(bad); pc.Provider != "off" || c != nil {
			t.Fatalf("fapi with a non-fapi.cz URL must be refused: %+v", pc)
		}
	}
}

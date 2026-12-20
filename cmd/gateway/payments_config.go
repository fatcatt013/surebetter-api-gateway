package main

import (
	"net/http"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
	"github.com/surebetter/api-gateway/internal/fapi"
)

// paymentsFrom picks the payment provider: off (default; billing answers 503 payments_off), fake (the dev fake FAPI)
// or fapi. fake and fapi need FAPI_USERNAME, FAPI_API_KEY, FAPI_WEBHOOK_SECRET and FAPI_CHECKOUT_FIELD_ID; a missing
// one logs an error and leaves payments off (a half-configured provider must never sell).
func paymentsFrom(cfg Config) (accounts.PaymentsConfig, *fapi.Client) {
	off := accounts.PaymentsConfig{Provider: "off"}
	switch cfg.PaymentsProvider {
	case "", "off":
		return off, nil
	case "fake", "fapi":
	default:
		log.Error().Str("PAYMENTS_PROVIDER", cfg.PaymentsProvider).Msg("payments: unknown provider, payments off")
		return off, nil
	}
	var missing []string
	for name, ok := range map[string]bool{"FAPI_USERNAME": cfg.FAPIUsername != "", "FAPI_API_KEY": cfg.FAPIAPIKey != "",
		"FAPI_WEBHOOK_SECRET": cfg.FAPIWebhookSecret != "", "FAPI_CHECKOUT_FIELD_ID": cfg.FAPICheckoutFieldID > 0} {
		if !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		log.Error().Strs("missing", missing).Str("provider", cfg.PaymentsProvider).Msg("payments: settings missing, payments off")
		return off, nil
	}
	client := &fapi.Client{APIURL: cfg.FAPIAPIURL, PublicURL: cfg.FAPIPublicURL, Username: cfg.FAPIUsername,
		APIKey: cfg.FAPIAPIKey, HTTP: &http.Client{Timeout: 20 * time.Second}}
	return accounts.PaymentsConfig{Provider: cfg.PaymentsProvider, FormURL: cfg.FAPIFormURL,
		CheckoutFieldID: cfg.FAPICheckoutFieldID, TestMode: cfg.FAPITestMode, RetryByDate: cfg.FAPIRetryByDate,
		WebhookSecret: cfg.FAPIWebhookSecret}, client
}

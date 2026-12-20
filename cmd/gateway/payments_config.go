package main

import (
	"net/http"
	"net/url"
	"strings"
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
	if cfg.PaymentsProvider == "fake" && !localAppURL(cfg.AppPublicURL) {
		log.Warn().Str("APP_PUBLIC_URL", cfg.AppPublicURL).Msg("payments: the fake FAPI is for local development only (APP_PUBLIC_URL must be http on localhost); payments off")
		return off, nil
	}
	if cfg.PaymentsProvider == "fapi" {
		for name, u := range map[string]string{"FAPI_API_URL": cfg.FAPIAPIURL, "FAPI_PUBLIC_URL": cfg.FAPIPublicURL, "FAPI_FORM_URL": cfg.FAPIFormURL} {
			if !fapiHost(u) {
				log.Warn().Str(name, u).Msg("payments: the real FAPI is only used over https on a *.fapi.cz host; payments off")
				return off, nil
			}
		}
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

// localAppURL is true for an http URL on localhost or 127.0.0.1 (the only place the fake FAPI may sell).
func localAppURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1"
}

// fapiHost is true for an https URL on fapi.cz or one of its subdomains.
func fapiHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "fapi.cz" || strings.HasSuffix(h, ".fapi.cz")
}

package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Issuer is the company on the documents and in the legal texts (placeholders until P0-4, Decision 20).
type Issuer struct {
	Name     string `json:"name"`
	ICO      string `json:"ico"`
	DIC      string `json:"dic"`
	VATPayer bool   `json:"vat_payer"`
	Address  string `json:"address"`
}

// BillingSettings is the payment part of GET /api/admin/settings.
type BillingSettings struct {
	Issuer           Issuer        `json:"issuer"`
	InvoiceSeries    string        `json:"invoice_series"`
	CreditNoteSeries string        `json:"credit_note_series"`
	CardGateway      string        `json:"card_gateway"`
	Provider         string        `json:"provider"` // off, fake, fapi
	TestMode         bool          `json:"test_mode"`
	Payments         string        `json:"payments"` // off, paused, on
	Webhooks         WebhookHealth `json:"webhooks"`
	WebhookURL       string        `json:"webhook_url"` // the paid receiver with its token masked
	Retries          string        `json:"retries"`     // "Daily · up to 5" (FAPI form setting, display only)
	Currency         string        `json:"currency"`    // "CZK"
}

// BillingSettingsInput is PUT /api/admin/settings/billing (each field optional).
type BillingSettingsInput struct {
	Issuer           *Issuer `json:"issuer"`
	InvoiceSeries    *string `json:"invoice_series"`
	CreditNoteSeries *string `json:"credit_note_series"`
	CardGateway      *string `json:"card_gateway"`
	PaymentsPaused   *bool   `json:"payments_paused"` // Disconnect… / Reconnect
}

// settingJSON reads setting key (a JSON value) into out.
func settingJSON(q querier, key string, out any) error {
	var v string
	if err := q.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v); err != nil {
		return err
	}
	return json.Unmarshal([]byte(v), out)
}

func (s *Service) billingSettings(q querier) (*BillingSettings, error) {
	b := &BillingSettings{Provider: "off"}
	for key, out := range map[string]any{"issuer": &b.Issuer, "invoice_series": &b.InvoiceSeries,
		"credit_note_series": &b.CreditNoteSeries, "card_gateway": &b.CardGateway} {
		if err := settingJSON(q, key, out); err != nil {
			return nil, fmt.Errorf("setting %s: %w", key, err)
		}
	}
	var err error
	if b.Payments, err = s.paymentsMode(q); err != nil {
		return nil, err
	}
	if s.pay != nil {
		b.Provider, b.TestMode = s.pay.cfg.Provider, s.pay.cfg.TestMode
		b.WebhookURL = s.appURL + "/api/hooks/fapi/paid?token=••••"
	}
	if b.Webhooks, err = s.webhookHealth(q); err != nil {
		return nil, err
	}
	b.Retries, b.Currency = fmt.Sprintf("Daily · up to %d", maxRetries), "CZK"
	return b, nil
}

func (i *Issuer) check() error {
	i.Name, i.ICO, i.DIC, i.Address = strings.TrimSpace(i.Name), strings.ReplaceAll(i.ICO, " ", ""),
		strings.ToUpper(strings.ReplaceAll(i.DIC, " ", "")), strings.TrimSpace(i.Address)
	switch {
	case i.Name == "" || len(i.Name) > 150:
		return &FieldError{Field: "issuer.name"}
	case !icoRe.MatchString(i.ICO):
		return &FieldError{Field: "issuer.ico"}
	case i.DIC != "" && !dicRe.MatchString(i.DIC):
		return &FieldError{Field: "issuer.dic"}
	case i.Address == "" || len(i.Address) > 300:
		return &FieldError{Field: "issuer.address"}
	}
	return nil
}

// UpdateBillingSettings writes the card's fields (Owner only: PermTeam, like the other settings), one audit row.
func (s *Service) UpdateBillingSettings(a Actor, in BillingSettingsInput) (*BillingSettings, error) {
	defer s.clearPublicPlans()
	writes := map[string]any{}
	var changed []string
	if in.Issuer != nil {
		if err := in.Issuer.check(); err != nil {
			return nil, err
		}
		writes["issuer"], changed = *in.Issuer, append(changed, "issuer "+in.Issuer.Name+" · "+in.Issuer.ICO)
	}
	for _, f := range []struct {
		key string
		v   *string
	}{{"invoice_series", in.InvoiceSeries}, {"credit_note_series", in.CreditNoteSeries}, {"card_gateway", in.CardGateway}} {
		if f.v == nil {
			continue
		}
		t := strings.TrimSpace(*f.v)
		if t == "" || len(t) > 40 {
			return nil, &FieldError{Field: f.key}
		}
		writes[f.key], changed = t, append(changed, f.key+" "+t)
	}
	if in.PaymentsPaused != nil {
		writes["payments_paused"] = *in.PaymentsPaused
		if *in.PaymentsPaused {
			changed = append(changed, "payments disconnected")
		} else {
			changed = append(changed, "payments reconnected")
		}
	}
	if len(writes) == 0 {
		return s.billingSettings(s.db)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for key, v := range writes {
		raw, _ := json.Marshal(v)
		if _, err := tx.Exec(`INSERT INTO settings (key, value, updated_at, updated_by) VALUES (?, ?, ?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			key, string(raw), s.nowMs(), a.ID); err != nil {
			return nil, err
		}
	}
	if err := s.writeAudit(tx, a.entry("settings.billing_changed", "settings", 0, "Billing", strings.Join(changed, " · "))); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.billingSettings(s.db)
}

// SendTestWebhook posts a test form action to our own FAPI receiver through its public path, so the Settings card
// proves the receiver and its token answer (FAPI has no test button of its own; FAPI question 10). It changes nothing.
func (s *Service) SendTestWebhook(a Actor) error {
	if s.pay == nil {
		return ErrPaymentsOff
	}
	body := url.Values{"id": {"0"}, "time": {fmt.Sprint(s.nowMs() / 1000)}}
	req, err := http.NewRequest(http.MethodPost, "/api/hooks/fapi/test?token="+url.QueryEscape(s.pay.cfg.WebhookSecret), strings.NewReader(body.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := &statusRecorder{header: http.Header{}, status: http.StatusOK}
	s.HooksHandler().ServeHTTP(rr, req)
	if rr.status != http.StatusOK {
		return providerErr("test webhook", errors.New(http.StatusText(rr.status)))
	}
	s.logAudit(a.entry("payments.test_webhook", "settings", 0, "Billing", "ok"))
	return nil
}

// statusRecorder is a minimal ResponseWriter for SendTestWebhook (no httptest in production code); an unwritten
// status is net/http's implicit 200.
type statusRecorder struct {
	header http.Header
	status int
}

func (r *statusRecorder) Header() http.Header         { return r.header }
func (r *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *statusRecorder) WriteHeader(code int)        { r.status = code }

func (s *Service) handleUpdateBillingSettings(w http.ResponseWriter, r *http.Request) {
	var in BillingSettingsInput
	if !decodeJSON(w, r, &in, 4<<10) {
		return
	}
	v, err := s.UpdateBillingSettings(ActorOf(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) handleTestWebhook(w http.ResponseWriter, r *http.Request) {
	if err := s.SendTestWebhook(ActorOf(r)); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

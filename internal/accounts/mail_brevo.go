package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const brevoEndpoint = "https://api.brevo.com/v3/smtp/email"

// BrevoMailer sends through Brevo's transactional email API (POST /v3/smtp/email, header api-key; the answer's
// messageId is what the delivery webhook names as message-id). A 400 is permanent; anything else (401/403 for a bad
// key, 429, 5xx, network) is retried by the outbox. Errors never carry the key.
type BrevoMailer struct {
	APIKey    string
	FromEmail string
	FromName  string
	Endpoint  string       // "" = brevoEndpoint (tests set a local server)
	Client    *http.Client // nil = a client with a 15 s timeout
}

func (b *BrevoMailer) Name() string { return "brevo" }

type brevoAddr struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

func (b *BrevoMailer) Send(ctx context.Context, m Message) (string, error) {
	body, err := json.Marshal(struct {
		Sender  brevoAddr   `json:"sender"`
		To      []brevoAddr `json:"to"`
		Subject string      `json:"subject"`
		Text    string      `json:"textContent"`
		HTML    string      `json:"htmlContent"`
		Tags    []string    `json:"tags,omitempty"`
	}{brevoAddr{b.FromEmail, b.FromName}, []brevoAddr{{Email: m.To}}, m.Subject, m.Text, m.HTML, []string{m.Kind}})
	if err != nil {
		return "", &PermanentError{Err: err}
	}
	endpoint := b.Endpoint
	if endpoint == "" {
		endpoint = brevoEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", &PermanentError{Err: err}
	}
	req.Header.Set("api-key", b.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := b.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("brevo: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var out struct {
			MessageID string `json:"messageId"`
		}
		_ = json.Unmarshal(raw, &out)
		return out.MessageID, nil
	}
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &e)
	err = fmt.Errorf("brevo %d %s: %s", resp.StatusCode, e.Code, clip(e.Message, 200))
	if resp.StatusCode == http.StatusBadRequest {
		return "", &PermanentError{Err: err}
	}
	return "", err
}

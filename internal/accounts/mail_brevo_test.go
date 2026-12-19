package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBrevoMailer_SendsAndClassifiesErrors(t *testing.T) {
	var key string
	var body map[string]any
	status, reply := http.StatusCreated, `{"messageId":"<202612191200.123@smtp-relay.mailin.fr>"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("api-key")
		body = nil
		json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	defer srv.Close()
	b := &BrevoMailer{APIKey: "xkeysib-test", FromEmail: "noreply@surebetter.example", FromName: "SureBetter", Endpoint: srv.URL}
	m := Message{ID: 7, Kind: MailTest, To: "u@example.com", Subject: "S", Text: "T", HTML: "<p>T</p>"}
	ctx := context.Background()

	id, err := b.Send(ctx, m)
	if err != nil || id != "<202612191200.123@smtp-relay.mailin.fr>" {
		t.Fatalf("send: %q %v", id, err)
	}
	sender, _ := body["sender"].(map[string]any)
	to, _ := body["to"].([]any)
	if key != "xkeysib-test" || sender["email"] != "noreply@surebetter.example" || sender["name"] != "SureBetter" || len(to) != 1 ||
		body["subject"] != "S" || body["textContent"] != "T" || body["htmlContent"] != "<p>T</p>" {
		t.Fatalf("request: key %q body %v", key, body)
	}

	status, reply = http.StatusBadRequest, `{"code":"invalid_parameter","message":"email is not valid"}`
	var perm *PermanentError
	if _, err := b.Send(ctx, m); !errors.As(err, &perm) || !strings.Contains(err.Error(), "invalid_parameter") {
		t.Fatalf("400: %v", err)
	}
	for _, st := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		status, reply = st, `{"code":"x","message":"y"}`
		_, err := b.Send(ctx, m)
		if err == nil || errors.As(err, &perm) || strings.Contains(err.Error(), "xkeysib") {
			t.Fatalf("%d: %v (must retry, never show the key)", st, err)
		}
	}
}

package main

import (
	"net/http"
	"strings"
	"testing"
)

// The Brevo webhook is mounted without the CSRF/Origin check: Brevo is not a browser (no Origin, any content type).
func TestMux_BrevoHookIsOutsideCSRF(t *testing.T) {
	srv, svc := newAuthServer(t, true)
	svc.SetBrevoWebhookSecret("s3cret")
	post := func(path, auth string) int {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(`{"event":"delivered","message-id":"unknown@x"}`))
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "text/plain")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/api/hooks/brevo?token=s3cret", ""); code != http.StatusNoContent {
		t.Fatalf("token with a foreign Origin: %d", code)
	}
	if code := post("/api/hooks/brevo", "Bearer s3cret"); code != http.StatusNoContent {
		t.Fatalf("bearer with a foreign Origin: %d", code)
	}
	if code := post("/api/hooks/brevo?token=nope", ""); code != http.StatusUnauthorized {
		t.Fatalf("wrong token must be 401 (not a CSRF 403): %d", code)
	}
}

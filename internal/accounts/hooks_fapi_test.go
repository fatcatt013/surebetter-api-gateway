package accounts

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestHooks_TokenAndAnswers(t *testing.T) {
	e := newBillingEnv(t)
	post := func(path string, form url.Values) int {
		resp, err := http.PostForm(e.hooks.URL+path, form)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := post("/api/hooks/fapi/paid?token=wrong", url.Values{"id": {"1"}}); c != http.StatusNotFound {
		t.Fatalf("wrong token: %d, want 404", c)
	}
	if c := post("/api/hooks/fapi/paid?token=hooksecret", url.Values{"id": {"abc"}}); c != http.StatusBadRequest {
		t.Fatalf("bad id: %d", c)
	}
	if c := post("/api/hooks/fapi/paid?token=hooksecret", url.Values{"id": {"999999"}}); c != http.StatusOK {
		t.Fatalf("unknown invoice: %d, want 200 (nothing to do)", c)
	}
	if c := post("/api/hooks/fapi/nope?token=hooksecret", url.Values{"id": {"1"}}); c != http.StatusNotFound {
		t.Fatalf("unknown channel: %d", c)
	}
	e.api.Close() // FAPI unreachable: the fetch-back fails → 500 so FAPI retries
	if c := post("/api/hooks/fapi/paid?token=hooksecret", url.Values{"id": {"5"}}); c != http.StatusInternalServerError {
		t.Fatalf("fetch failure: %d, want 500", c)
	}
	h, err := e.s.webhookHealth(e.s.db)
	if err != nil || h.LastStatus != 500 || !h.Failing || h.LastChannel != "paid" {
		t.Fatalf("health = %+v, %v", h, err)
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_events`).Scan(&n)
	if n != 2 { // the unknown invoice and the failed fetch; the bad id and the unknown channel are not deliveries we act on
		t.Fatalf("provider_events rows = %d, want 2", n)
	}
	_ = strings.TrimSpace
}

func TestHooks_OffWhenPaymentsOff(t *testing.T) {
	s, _, _ := newTestService(t)
	srv := http.Handler(s.HooksHandler())
	rr := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/hooks/fapi/paid?token=x", strings.NewReader("id=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("payments off: %d, want 404", rr.Code)
	}
}

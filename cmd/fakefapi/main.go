// Command fakefapi runs the fake FAPI (internal/fapi/fake) for the local stack: PAYMENTS_PROVIDER=fake points the
// gateway's FAPI URLs here. Never deployed to production.
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi/fake"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// defaultForms are Full access (slug pro) offers; match them to the plan editor's prices with FAKE_FAPI_FORMS (JSON
// array of fake.Form) or POST /_fake/forms.
var defaultForms = []fake.Form{
	{ID: 101, Path: "pro-monthly", ItemCode: "PRO-M", ItemName: "Full access · monthly", Price: 3990, Period: "1 months"},
	{ID: 102, Path: "pro-quarterly", ItemCode: "PRO-Q", ItemName: "Full access · quarterly", Price: 10170, Period: "3 months"},
	{ID: 103, Path: "pro-trial", ItemCode: "PRO-T", ItemName: "Full access · trial", Price: 99, Period: "1 months",
		TrialDays: 8, FullItemCode: "PRO-M", FullItemName: "Full access · monthly", FullPrice: 3990},
}

func main() {
	forms := defaultForms
	if raw := os.Getenv("FAKE_FAPI_FORMS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &forms); err != nil {
			log.Fatalf("FAKE_FAPI_FORMS: %v", err)
		}
	}
	hooks := env("FAKE_FAPI_HOOKS_URL", "http://api-gateway:8080/api/hooks/fapi")
	token := env("FAPI_WEBHOOK_SECRET", "dev-fapi-secret")
	srv := fake.New(fake.Config{
		Username: env("FAPI_USERNAME", "dev@example.com"), APIKey: env("FAPI_API_KEY", "dev-key"),
		Forms: forms, CheckoutFieldID: 20,
		PaidURL: hooks + "/paid?token=" + token, CancelledURL: hooks + "/cancelled?token=" + token,
		AlertURL: hooks + "/alert?token=" + token, FormActionURL: hooks + "/form?token=" + token,
		ThankYouURL: env("FAKE_FAPI_THANKYOU_URL", "http://localhost/app/checkout/return"),
		Delay:       2 * time.Second,
	})
	srv.SetBaseURL(env("FAKE_FAPI_PUBLIC_URL", "http://localhost:8091"))
	addr := ":" + env("PORT", "8091")
	log.Printf("fake FAPI on %s (control page /_fake/)", addr)
	log.Fatal(http.ListenAndServe(addr, srv.Handler()))
}

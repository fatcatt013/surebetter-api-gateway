package accounts

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/surebetter/api-gateway/internal/fapi"
	"github.com/surebetter/api-gateway/internal/fapi/fake"
)

const testCheckoutField = 20

// billingEnv is a service with payments on (provider fake) wired to an in-process fake FAPI.
type billingEnv struct {
	s     *Service
	clk   *fakeClock
	rec   *recConns
	fake  *fake.Server
	api   *httptest.Server // the fake FAPI
	hooks *httptest.Server // the service's /api/hooks/
	mu    sync.Mutex
	sent  []string // webhooks the fake sent: "channel id"
}

// testForms are the offers of plans pro (Full access) and live, as the fake FAPI's forms.
var testForms = []fake.Form{
	{ID: 101, Path: "pro-monthly", ItemCode: "PRO-M", ItemName: "Pro · monthly", Price: 3990, Period: "1 months"},
	{ID: 102, Path: "pro-quarterly", ItemCode: "PRO-Q", ItemName: "Pro · quarterly", Price: 10170, Period: "3 months"},
	{ID: 103, Path: "pro-trial", ItemCode: "PRO-T", ItemName: "Pro · trial", Price: 99, Period: "1 months",
		TrialDays: 8, FullItemCode: "PRO-M", FullItemName: "Pro · monthly", FullPrice: 3990},
	{ID: 201, Path: "live-monthly", ItemCode: "LIVE-M", ItemName: "Live · monthly", Price: 1990, Period: "1 months"},
}

func newBillingEnv(t *testing.T) *billingEnv {
	t.Helper()
	s, clk, rec := newTestService(t)
	e := &billingEnv{s: s, clk: clk, rec: rec}
	e.hooks = httptest.NewServer(s.HooksHandler())
	t.Cleanup(e.hooks.Close)
	base := e.hooks.URL + "/api/hooks/fapi"
	e.fake = fake.New(fake.Config{Username: "u", APIKey: "k", Forms: testForms, CheckoutFieldID: testCheckoutField, Sync: true,
		PaidURL: base + "/paid?token=hooksecret", CancelledURL: base + "/cancelled?token=hooksecret",
		AlertURL: base + "/alert?token=hooksecret", FormActionURL: base + "/form?token=hooksecret",
		ThankYouURL: "https://app.example/app/checkout/return",
		Notify:      func(ch string, v url.Values) { e.mu.Lock(); e.sent = append(e.sent, ch+" "+v.Get("id")); e.mu.Unlock() }})
	e.api = httptest.NewServer(e.fake.Handler())
	t.Cleanup(e.api.Close)
	e.fake.SetBaseURL(e.api.URL)
	client := &fapi.Client{APIURL: e.api.URL, PublicURL: e.api.URL, Username: "u", APIKey: "k", HTTP: e.api.Client()}
	s.SetPayments(PaymentsConfig{Provider: "fake", FormURL: e.api.URL, CheckoutFieldID: testCheckoutField,
		WebhookSecret: "hooksecret", TestMode: true}, client)
	// Plans: pro gets an 8-day trial for 99 Kč; live stays as migration 28 seeded it (1 990 / 5 070).
	if _, err := s.db.Exec(`UPDATE plans SET trial_days = 8, trial_price = 99 WHERE slug = 'pro'`); err != nil {
		t.Fatal(err)
	}
	return e
}

// planID is the id of plan slug.
func (e *billingEnv) planID(t *testing.T, slug string) int64 {
	t.Helper()
	id, err := planIDBySlug(e.s.db, slug)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// customer is a signed-in account without any subscription and with a proven mailbox (a self sign-up after its code):
// mustUser registers through an invite, which starts a Free subscription; it is removed here.
func (e *billingEnv) customer(t *testing.T, email string) Principal {
	t.Helper()
	p, _ := mustUser(t, e.s, email, RoleUser)
	if _, err := e.s.db.Exec(`DELETE FROM subscription_events WHERE user_id = ?`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.Exec(`DELETE FROM subscriptions WHERE user_id = ?`, p.UserID); err != nil {
		t.Fatal(err)
	}
	return p
}

// hooksSent is a copy of the webhooks the fake sent so far.
func (e *billingEnv) hooksSent() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.sent...)
}

// mapOffers maps pro's monthly, quarterly and trial offers and live's monthly offer to testForms.
func (e *billingEnv) mapOffers(t *testing.T) {
	t.Helper()
	a := Actor{ID: 0, Email: "owner@example.com", Role: StaffOwner}
	if _, err := e.s.SetPlanOffers(a, e.planID(t, "pro"), []OfferInput{
		{Kind: "monthly", FormID: 101, FormPath: "pro-monthly", ItemCode: "PRO-M"},
		{Kind: "quarterly", FormID: 102, FormPath: "pro-quarterly", ItemCode: "PRO-Q"},
		{Kind: "trial", FormID: 103, FormPath: "pro-trial", ItemCode: "PRO-T"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SetPlanOffers(a, e.planID(t, "live"), []OfferInput{
		{Kind: "monthly", FormID: 201, FormPath: "live-monthly", ItemCode: "LIVE-M"},
	}); err != nil {
		t.Fatal(err)
	}
}

// payCheckout pays a started checkout on the fake FAPI form exactly as the browser would: the form path and the
// fapi-form-* parameters come from start.PayPath. The fake sends the paid webhook synchronously.
func (e *billingEnv) payCheckout(t *testing.T, start CheckoutStart) fake.OrderResult {
	t.Helper()
	u, err := url.Parse(start.PayPath)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	name := strings.TrimSpace(q.Get("fapi-form-name") + " " + q.Get("fapi-form-surname"))
	res, err := e.fake.CreateOrder(q.Get("form"), fake.OrderInput{Email: q.Get("fapi-form-email"), Name: name,
		Company: q.Get("fapi-form-company"), IC: q.Get("fapi-form-ic"), DIC: q.Get("fapi-form-dic"),
		DiscountCode: q.Get("fapi-form-discountCode"),
		CustomFields: map[int64]string{testCheckoutField: q.Get(fmt.Sprintf("fapi-form-customField-%d", testCheckoutField))}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

var testBilling = &BillingDetails{Name: "Filip Urban", Street: "Dlouhá 1", City: "Praha", Postcode: "11000", Country: "CZ"}

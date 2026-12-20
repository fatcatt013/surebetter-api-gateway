package fake

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/surebetter/api-gateway/internal/fapi"
)

type hookLog struct {
	mu  sync.Mutex
	got []string // "channel id"
}

func (h *hookLog) add(s string) { h.mu.Lock(); h.got = append(h.got, s); h.mu.Unlock() }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func newFake(t *testing.T) (*Server, *fapi.Client, *hookLog, string) {
	t.Helper()
	hl := &hookLog{}
	f := New(Config{Username: "u", APIKey: "k", CheckoutFieldID: 20, Sync: true,
		Forms: []Form{
			{ID: 101, Path: "pro-monthly", ItemCode: "PRO-M", ItemName: "Full access · monthly", Price: 3990, Period: "1 months"},
			{ID: 103, Path: "pro-trial", ItemCode: "PRO-T", ItemName: "Full access · trial", Price: 99, Period: "1 months",
				TrialDays: 8, FullItemCode: "PRO-M", FullItemName: "Full access · monthly", FullPrice: 3990},
		},
		Notify: func(channel string, v url.Values) { hl.add(channel + " " + v.Get("id")) },
	})
	srv := httptest.NewServer(f.Handler())
	t.Cleanup(srv.Close)
	f.SetBaseURL(srv.URL)
	return f, &fapi.Client{APIURL: srv.URL, PublicURL: srv.URL, Username: "u", APIKey: "k", HTTP: srv.Client()}, hl, srv.URL
}

func TestFake_OrderCreatesPaidInvoiceAndTemplate(t *testing.T) {
	f, c, hooks, _ := newFake(t)
	res, err := f.CreateOrder("pro-monthly", OrderInput{Email: "a@example.com", Name: "Ann", CustomFields: map[int64]string{20: "tok1"}})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := c.Invoice(context.Background(), res.InvoiceID)
	if err != nil || !inv.Paid || inv.Total.Kc() != 3990 || inv.CustomField(20) != "tok1" || inv.PeriodicInvoice == nil || inv.Path == nil {
		t.Fatalf("invoice = %+v, %v", inv, err)
	}
	p, err := c.PeriodicInvoice(context.Background(), *inv.PeriodicInvoice)
	if err != nil || p.Status != "active" || p.Period != "1 months" || p.Invoice == inv.ID {
		t.Fatalf("periodic = %+v, %v", p, err)
	}
	if len(hooks.got) != 1 || hooks.got[0] != "paid "+itoa(inv.ID) {
		t.Fatalf("hooks = %v", hooks.got)
	}
	o, err := c.OrderByPath(context.Background(), *inv.Path)
	if err != nil || !o.Paid || o.Number.String() != inv.Number {
		t.Fatalf("order = %+v, %v", o, err)
	}
	list, err := c.ListInvoices(context.Background(), fapi.InvoiceQuery{Number: inv.Number})
	if err != nil || len(list) != 1 || list[0].ID != inv.ID {
		t.Fatalf("by number = %+v, %v", list, err)
	}
}

func TestFake_TrialTemplateCarriesTheFullItem(t *testing.T) {
	f, c, _, _ := newFake(t)
	res, _ := f.CreateOrder("pro-trial", OrderInput{Email: "b@example.com", CustomFields: map[int64]string{20: "tok2"}})
	inv, _ := c.Invoice(context.Background(), res.InvoiceID)
	if inv.Total.Kc() != 99 {
		t.Fatalf("trial invoice total %d", inv.Total.Kc())
	}
	renewal, err := f.Renew(*inv.PeriodicInvoice)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := c.Invoice(context.Background(), renewal)
	if !r.Paid || r.Total.Kc() != 3990 || r.Path != nil || *r.PeriodicInvoice != *inv.PeriodicInvoice {
		t.Fatalf("renewal = %+v", r)
	}
}

func TestFake_SuspendedTemplateDoesNotRenew(t *testing.T) {
	f, c, _, _ := newFake(t)
	res, _ := f.CreateOrder("pro-monthly", OrderInput{Email: "c@example.com"})
	inv, _ := c.Invoice(context.Background(), res.InvoiceID)
	if _, err := c.SetPeriodicStatus(context.Background(), *inv.PeriodicInvoice, "suspended"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Renew(*inv.PeriodicInvoice); !errors.Is(err, ErrSuspended) {
		t.Fatalf("renew of a suspended template: %v, want ErrSuspended", err)
	}
}

func TestFake_RefundAndCreditNote(t *testing.T) {
	f, c, _, _ := newFake(t)
	res, _ := f.CreateOrder("pro-monthly", OrderInput{Email: "d@example.com"})
	inv, _ := c.Invoice(context.Background(), res.InvoiceID)
	pays, err := c.PaymentsForInvoice(context.Background(), inv.ID, inv.Number)
	if err != nil || len(pays) != 1 {
		t.Fatalf("payments = %+v, %v", pays, err)
	}
	p, err := c.Refund(context.Background(), pays[0].ID, 1000, "test")
	if err != nil || p.RefundedAmount.Kc() != 1000 {
		t.Fatalf("refund = %+v, %v", p, err)
	}
	if _, err := c.Refund(context.Background(), pays[0].ID, 5000, "too much"); err == nil {
		t.Fatal("refund above the payment accepted")
	}
	f.FailNextRefund("Gateway refused")
	var re *fapi.RefundError
	if _, err := c.Refund(context.Background(), pays[0].ID, 10, "x"); !errors.As(err, &re) {
		t.Fatalf("forced refusal: %v", err)
	}
	cn, err := c.CreateCreditNote(context.Background(), fapi.NewCreditNote{Client: inv.Client, Parent: inv.ID, Reason: "r", ItemName: "Refund", Amount: 1000})
	if err != nil || !cn.CreditNote || cn.Total.Kc() != -1000 {
		t.Fatalf("credit note = %+v, %v", cn, err)
	}
}

func TestFake_FailSendsAlertThenStopped(t *testing.T) {
	f, c, hooks, _ := newFake(t)
	res, _ := f.CreateOrder("pro-monthly", OrderInput{Email: "f@example.com"})
	inv, _ := c.Invoice(context.Background(), res.InvoiceID)
	pid := *inv.PeriodicInvoice
	first, _ := f.Fail(pid, false)
	second, _ := f.Fail(pid, true)
	if first != second {
		t.Fatalf("two failures of one charge hit different invoices: %d, %d", first, second)
	}
	if len(hooks.got) != 3 || hooks.got[1][:6] != "alert " || hooks.got[2][:6] != "alert " {
		t.Fatalf("hooks = %v", hooks.got)
	}
	paid, err := f.Renew(pid) // the customer pays the open invoice later
	if err != nil || paid != first {
		t.Fatalf("renew after failures paid %d (err %v), want the open invoice %d", paid, err, first)
	}
}

func TestFake_RejectsWrongAuth(t *testing.T) {
	_, c, _, _ := newFake(t)
	c.APIKey = "wrong"
	var he *fapi.HTTPError
	if _, err := c.Invoice(context.Background(), 1); !errors.As(err, &he) || he.Status != 401 {
		t.Fatalf("wrong key: %v", err)
	}
}

func TestFake_ControlEndpoints(t *testing.T) {
	_, c, hooks, base := newFake(t)
	resp, err := http.Get(base + "/script.php?id=pro-monthly")
	if err != nil || resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("form script: %v %v", resp, err)
	}
	body := strings.NewReader(`{"email":"e@example.com","name":"Eva","custom_fields":{"20":"tokE"}}`)
	resp, err = http.Post(base+"/create-order?id=pro-monthly", "application/json", body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create-order: %v %v", resp, err)
	}
	var res OrderResult
	json.NewDecoder(resp.Body).Decode(&res)
	inv, _ := c.Invoice(context.Background(), res.InvoiceID)
	if inv.CustomField(20) != "tokE" {
		t.Fatalf("custom field lost: %+v", inv)
	}
	pid := itoa(*inv.PeriodicInvoice)
	for _, path := range []string{"/_fake/renew/" + pid, "/_fake/fail/" + pid, "/_fake/stop/" + pid} {
		resp, err := http.Post(base+path, "", nil)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v %v", path, resp, err)
		}
	}
	want := []string{"paid", "paid", "alert", "form:stopped"}
	if len(hooks.got) != len(want) {
		t.Fatalf("hooks = %v", hooks.got)
	}
	for i, w := range want {
		if !strings.HasPrefix(hooks.got[i], w+" ") {
			t.Fatalf("hook %d = %q, want %s", i, hooks.got[i], w)
		}
	}
	resp, _ = http.Get(base + "/_fake/state")
	var st map[string]any
	if json.NewDecoder(resp.Body).Decode(&st) != nil || st["periodic_invoices"] == nil {
		t.Fatalf("state = %v", st)
	}
	if resp, _ := http.Post(base+"/_fake/reset", "", nil); resp.StatusCode != 200 {
		t.Fatalf("reset: %d", resp.StatusCode)
	}
	if _, err := c.Invoice(context.Background(), res.InvoiceID); err == nil {
		t.Fatal("invoice survived the reset")
	}
}

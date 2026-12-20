package fapi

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

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{APIURL: srv.URL, PublicURL: srv.URL, Username: "u@example.com", APIKey: "k", HTTP: srv.Client()}
}

func TestInvoice_BasicAuthAndShape(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		user, key, ok := r.BasicAuth()
		if !ok || user != "u@example.com" || key != "k" || r.URL.Path != "/invoices/42" || r.Header.Get("Accept") != "application/json" {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"id":42,"number":"20260001","type":"invoice","client":7,"paid":true,"cancelled":false,
			"path":"abc","periodic_invoice":900,"total":1592.0,"currency":"CZK","payment_type":"credit card",
			"customer":{"email":"filip@example.com","name":"Filip Urban"},
			"items":[{"id":71,"name":"Live","code":"LIVE-M","price":1990,"count":1},{"id":72,"name":"VANOCE26","price":-398,"count":1,"type":"discount"}],
			"custom_fields":[{"custom_field_id":20,"value":"tok123","name":"sb_checkout"}]}`)
	})
	inv, err := c.Invoice(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if inv.ID != 42 || !inv.Paid || inv.Total.Kc() != 1592 || *inv.PeriodicInvoice != 900 || inv.Client != 7 ||
		inv.Customer.Email != "filip@example.com" || len(inv.Items) != 2 || inv.CustomField(20) != "tok123" || *inv.Path != "abc" {
		t.Fatalf("invoice = %+v", inv)
	}
}

func TestInvoice_NotFoundAndServerError(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/1") {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		http.Error(w, "boom", http.StatusBadGateway)
	})
	if _, err := c.Invoice(context.Background(), 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("404 → %v, want ErrNotFound", err)
	}
	var he *HTTPError
	if _, err := c.Invoice(context.Background(), 2); !errors.As(err, &he) || he.Status != http.StatusBadGateway {
		t.Fatalf("502 → %v", err)
	}
}

func TestRefund_ErrorInfoOn200(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.Method != http.MethodPut || r.URL.Path != "/payments/5" || body["amount_to_refund"] != float64(500) || body["refund_reason"] != "Customer request" {
			http.Error(w, "bad", 400)
			return
		}
		io.WriteString(w, `{"id":5,"total":1990,"refunded_amount":0,"error_info":"Gateway refused"}`)
	})
	_, err := c.Refund(context.Background(), 5, 500, "Customer request")
	var re *RefundError
	if !errors.As(err, &re) || re.Info != "Gateway refused" {
		t.Fatalf("refund with error_info → %v, want *RefundError", err)
	}
}

func TestListInvoices_Query(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/invoices/" || r.URL.Query().Get("periodic_invoice") != "900" || r.URL.Query().Get("status") != "issued" {
			http.Error(w, "bad "+r.URL.String(), 400)
			return
		}
		io.WriteString(w, `{"invoices":[{"id":43,"number":"20260002","paid":false}]}`)
	})
	list, err := c.ListInvoices(context.Background(), InvoiceQuery{PeriodicInvoice: 900, Status: "issued"})
	if err != nil || len(list) != 1 || list[0].ID != 43 {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func TestOrderByPath_Public(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); ok || r.URL.Path != "/api/v1/public/order-conversion/p1" {
			http.Error(w, "bad", 400)
			return
		}
		io.WriteString(w, `{"number":202640117,"paid":true,"cancelled":false,"qr_code_path":"p1"}`)
	})
	o, err := c.OrderByPath(context.Background(), "p1")
	if err != nil || !o.Paid || o.Number.String() != "202640117" {
		t.Fatalf("order = %+v, %v", o, err)
	}
}

func TestCreateCreditNote_Body(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		items, _ := body["items"].([]any)
		if body["credit_note"] != true || body["parent"] != float64(42) || body["client"] != float64(7) || len(items) != 1 ||
			items[0].(map[string]any)["price"] != float64(-500) || body["notify"] != false {
			http.Error(w, "bad", 400)
			return
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":43,"number":"20269001","credit_note":true,"parent":42}`)
	})
	cn, err := c.CreateCreditNote(context.Background(), NewCreditNote{Client: 7, Parent: 42, Reason: "Customer request", ItemName: "Refund of 20260001", Amount: 500})
	if err != nil || cn.ID != 43 || cn.Number != "20269001" {
		t.Fatalf("credit note = %+v, %v", cn, err)
	}
}

func TestRefund_OnlyAStringErrorInfoIsARefusal(t *testing.T) {
	for body, wantUnknown := range map[string]bool{
		`{"id":1,"error_info":{"code":5}}`: true, `{"id":1,"error_info":["x"]}`: true, `{"id":1,"error_info":7}`: true,
		`{"id":1,"error_info":null}`: false, `{"id":1}`: false, `{"id":1,"error_info":""}`: false,
	} {
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) })
		_, err := c.Refund(context.Background(), 1, 10, "x")
		if wantUnknown != errors.Is(err, ErrRefundUnknown) {
			t.Fatalf("%s: err %v, unknown want %v", body, err, wantUnknown)
		}
		var re *RefundError
		if errors.As(err, &re) {
			t.Fatalf("%s: a non-string error_info must never be a refusal", body)
		}
	}
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"id":1,"error_info":"declined"}`)) })
	var re *RefundError
	if _, err := c.Refund(context.Background(), 1, 10, "x"); !errors.As(err, &re) || re.Info != "declined" {
		t.Fatalf("string error_info: %v", err)
	}
}

func TestPaymentsForInvoice_OnlyThatInvoice(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"payments":[{"id":1,"invoice":7},{"id":2,"invoice":70},{"id":3,"invoice":null}]}`))
	})
	got, err := c.PaymentsForInvoice(context.Background(), 7, "2026007")
	if err != nil || len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("payments = %+v, %v", got, err)
	}
}

func TestErrors_NeverCarryTheQuery(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`not json`)) })
	_, err := c.ListInvoices(context.Background(), InvoiceQuery{ClientEmail: "secret@example.com"})
	if err == nil || strings.Contains(err.Error(), "secret@example.com") {
		t.Fatalf("decode error leaks the email: %v", err)
	}
	c.APIURL = "http://127.0.0.1:1" // refused connection: a *url.Error with the URL
	_, err = c.ListInvoices(context.Background(), InvoiceQuery{ClientEmail: "secret@example.com"})
	if err == nil || strings.Contains(err.Error(), "secret@example.com") {
		t.Fatalf("transport error leaks the email: %v", err)
	}
}

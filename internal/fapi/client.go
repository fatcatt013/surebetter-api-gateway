// Package fapi is a small client for FAPI's REST API (https://web.fapi.cz/api-doc/): the calls SureBetter's billing
// makes. It knows nothing about our database. The same client talks to the real FAPI or to the fake one
// (internal/fapi/fake); only the base URLs differ.
package fapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client calls FAPI. APIURL = https://api.fapi.cz (Basic auth), PublicURL = https://web.fapi.cz (the public order API).
type Client struct {
	APIURL    string
	PublicURL string
	Username  string
	APIKey    string
	HTTP      *http.Client // nil = a client with a 20 s timeout
}

// ErrNotFound is FAPI's 404.
var ErrNotFound = errors.New("fapi: not found")

// HTTPError is any other non-2xx answer.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("fapi: HTTP %d: %s", e.Status, e.Body) }

// RefundError is a refund FAPI answered with HTTP 200 and error_info (the gateway refused it; nothing was refunded).
type RefundError struct{ Info string }

func (e *RefundError) Error() string { return "fapi: refund refused: " + e.Info }

// Amount is a FAPI decimal amount.
type Amount float64

// Kc is the amount in whole Kč, rounded half away from zero.
func (a Amount) Kc() int64 { return int64(math.Round(float64(a))) }

// Item is one invoice line.
type Item struct {
	ID    int64   `json:"id"`
	Name  string  `json:"name"`
	Code  *string `json:"code"`
	Price Amount  `json:"price"`
	Count float64 `json:"count"`
	Type  string  `json:"type"`
}

// CustomField is one custom form field value on an invoice.
type CustomField struct {
	ID    int64  `json:"custom_field_id"`
	Value string `json:"value"`
	Name  string `json:"name"`
}

// Customer is the invoice's customer block.
type Customer struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	IC    string `json:"ic"`
	DIC   string `json:"dic"`
}

// Invoice is GET /invoices/{id} (the fields we read).
type Invoice struct {
	ID                  int64         `json:"id"`
	Number              string        `json:"number"`
	Type                string        `json:"type"` // proforma, invoice, simplified_invoice, credit_note, …
	Client              int64         `json:"client"`
	Paid                bool          `json:"paid"`
	Cancelled           bool          `json:"cancelled"`
	CreditNote          bool          `json:"credit_note"`
	Parent              *int64        `json:"parent"`
	Path                *string       `json:"path"` // null on renewal invoices (tennis-brothers)
	PeriodicInvoice     *int64        `json:"periodic_invoice"`
	PaidOn              *string       `json:"paid_on"`
	AutomaticChargeDate *string       `json:"automatic_charge_date"`
	Total               Amount        `json:"total"`
	Currency            string        `json:"currency"`
	PaymentType         string        `json:"payment_type"`
	IsTest              bool          `json:"is_test"`
	Customer            Customer      `json:"customer"`
	Items               []Item        `json:"items"`
	CustomFields        []CustomField `json:"custom_fields"`
}

// CustomField is the value of custom field id ("" = none).
func (i Invoice) CustomField(id int64) string {
	for _, f := range i.CustomFields {
		if f.ID == id {
			return f.Value
		}
	}
	return ""
}

// HasItemCode reports whether a line carries code.
func (i Invoice) HasItemCode(code string) bool {
	for _, it := range i.Items {
		if it.Code != nil && *it.Code == code && code != "" {
			return true
		}
	}
	return false
}

// PeriodicInvoice is GET /periodic-invoices/{id}. Invoice = the current template invoice id.
type PeriodicInvoice struct {
	ID                  int64   `json:"id"`
	Invoice             int64   `json:"invoice"`
	Status              string  `json:"status"` // active, suspended, …
	Period              string  `json:"period"` // "1 months", "3 months"
	SubscriptionEndDate *string `json:"subscription_end_date"`
}

// Payment is one FAPI payment record.
type Payment struct {
	ID             int64           `json:"id"`
	Total          Amount          `json:"total"`
	RefundedAmount Amount          `json:"refunded_amount"`
	Refundable     bool            `json:"refundable"`
	Invoice        *int64          `json:"invoice"`
	ErrorInfo      json.RawMessage `json:"error_info"`
}

// Order is the public order-conversion answer (by the thank-you path).
type Order struct {
	Number    json.Number `json:"number"`
	Paid      bool        `json:"paid"`
	Cancelled bool        `json:"cancelled"`
	Path      string      `json:"qr_code_path"`
}

// DiscountCode is a created FAPI discount code.
type DiscountCode struct {
	ID   int64  `json:"id"`
	Code string `json:"code"`
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

// do sends method path (relative to base) with body (nil = none) and decodes a 2xx answer into out (nil = drop it).
func (c *Client) do(ctx context.Context, base, method, path string, body, out any, auth bool, accept string) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.SetBasicAuth(c.Username, c.APIKey)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			ue.URL = stripQuery(ue.URL) // the query may carry a customer's email: never in an error string
		}
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, &HTTPError{Status: resp.StatusCode, Body: string(raw[:min(len(raw), 300)])}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("fapi: decode %s %s: %w", method, stripQuery(path), err)
		}
	}
	return raw, nil
}

// stripQuery drops everything from the first "?" (queries may carry a customer's email).
func stripQuery(s string) string {
	if i := strings.IndexByte(s, '?'); i >= 0 {
		return s[:i]
	}
	return s
}

func (c *Client) api(ctx context.Context, method, path string, body, out any) error {
	_, err := c.do(ctx, c.APIURL, method, path, body, out, true, "")
	return err
}

// Invoice is GET /invoices/{id}.
func (c *Client) Invoice(ctx context.Context, id int64) (Invoice, error) {
	var inv Invoice
	err := c.api(ctx, http.MethodGet, "/invoices/"+strconv.FormatInt(id, 10), nil, &inv)
	return inv, err
}

// InvoicePDF is GET /invoices/{id} with Accept: application/pdf.
func (c *Client) InvoicePDF(ctx context.Context, id int64) ([]byte, error) {
	return c.do(ctx, c.APIURL, http.MethodGet, "/invoices/"+strconv.FormatInt(id, 10), nil, nil, true, "application/pdf")
}

// InvoiceQuery filters GET /invoices/ (zero values are left out).
type InvoiceQuery struct {
	Number          string
	PeriodicInvoice int64
	Parent          int64
	Status          string // paid, issued, cancelled
	ClientEmail     string
	ModifiedAfter   time.Time
	Limit           int
}

// ListInvoices is GET /invoices/.
func (c *Client) ListInvoices(ctx context.Context, q InvoiceQuery) ([]Invoice, error) {
	v := url.Values{}
	if q.Number != "" {
		v.Set("number", q.Number)
	}
	if q.PeriodicInvoice != 0 {
		v.Set("periodic_invoice", strconv.FormatInt(q.PeriodicInvoice, 10))
	}
	if q.Parent != 0 {
		v.Set("parent", strconv.FormatInt(q.Parent, 10))
	}
	if q.Status != "" {
		v.Set("status", q.Status)
	}
	if q.ClientEmail != "" {
		v.Set("client_email", q.ClientEmail)
	}
	if !q.ModifiedAfter.IsZero() {
		v.Set("last_modified_after", q.ModifiedAfter.UTC().Format("2006-01-02 15:04:05"))
	}
	limit := q.Limit
	if limit <= 0 || limit > 150 {
		limit = 50
	}
	v.Set("limit", strconv.Itoa(limit))
	v.Set("order", "id desc")
	var out struct {
		Invoices []Invoice `json:"invoices"`
	}
	err := c.api(ctx, http.MethodGet, "/invoices/?"+v.Encode(), nil, &out)
	return out.Invoices, err
}

// NewInvoice is a one-off invoice we create (an upgrade difference), unpaid, payable by card on its order page.
type NewInvoice struct {
	Client   int64
	ItemName string
	Amount   int64
}

// CreateInvoice is POST /invoices/.
func (c *Client) CreateInvoice(ctx context.Context, in NewInvoice) (Invoice, error) {
	var inv Invoice
	err := c.api(ctx, http.MethodPost, "/invoices/", map[string]any{
		"client": in.Client, "type": "invoice", "payment_type": "credit card", "notify": false, "execute_triggers": false,
		"items": []map[string]any{{"name": in.ItemName, "price": in.Amount, "count": 1, "type": "service"}},
	}, &inv)
	return inv, err
}

// NewCreditNote is a credit note for Amount (positive Kč) against the tax document Parent.
type NewCreditNote struct {
	Client   int64
	Parent   int64
	Reason   string
	ItemName string
	Amount   int64
}

// CreateCreditNote is POST /invoices/ with credit_note: true and a negative line.
func (c *Client) CreateCreditNote(ctx context.Context, in NewCreditNote) (Invoice, error) {
	var inv Invoice
	err := c.api(ctx, http.MethodPost, "/invoices/", map[string]any{
		"client": in.Client, "credit_note": true, "parent": in.Parent, "credit_note_correction_reason": in.Reason,
		"paid": true, "notify": false, "execute_triggers": false,
		"items": []map[string]any{{"name": in.ItemName, "price": -in.Amount, "count": 1}},
	}, &inv)
	return inv, err
}

// CancelInvoice marks an invoice cancelled (PUT /invoices/{id}); no customer notification, no triggers.
func (c *Client) CancelInvoice(ctx context.Context, id int64, reason string) error {
	return c.api(ctx, http.MethodPut, "/invoices/"+strconv.FormatInt(id, 10), map[string]any{
		"cancelled": true, "cancellation_reason": reason, "notify": false, "do_trigger_actions": false,
	}, nil)
}

// SetChargeDate sets an invoice's automatic_charge_date (YYYY-MM-DD).
func (c *Client) SetChargeDate(ctx context.Context, id int64, day string) error {
	return c.api(ctx, http.MethodPut, "/invoices/"+strconv.FormatInt(id, 10), map[string]any{"automatic_charge_date": day}, nil)
}

// PeriodicInvoice is GET /periodic-invoices/{id}.
func (c *Client) PeriodicInvoice(ctx context.Context, id int64) (PeriodicInvoice, error) {
	var p PeriodicInvoice
	err := c.api(ctx, http.MethodGet, "/periodic-invoices/"+strconv.FormatInt(id, 10), nil, &p)
	return p, err
}

// SetPeriodicStatus suspends ("suspended") or activates ("active") a periodic invoice.
func (c *Client) SetPeriodicStatus(ctx context.Context, id int64, status string) (PeriodicInvoice, error) {
	var p PeriodicInvoice
	err := c.api(ctx, http.MethodPut, "/periodic-invoices/"+strconv.FormatInt(id, 10), map[string]any{"status": status}, &p)
	return p, err
}

// SetPeriodicPeriod changes a periodic invoice's period ("1 months", "3 months").
func (c *Client) SetPeriodicPeriod(ctx context.Context, id int64, period string) error {
	return c.api(ctx, http.MethodPut, "/periodic-invoices/"+strconv.FormatInt(id, 10), map[string]any{"period": period}, nil)
}

// UpdateItem sets an invoice line's name and price, and its code when code is not "" (PUT /items/{id}).
func (c *Client) UpdateItem(ctx context.Context, id int64, name string, price int64, code string) error {
	body := map[string]any{"name": name, "price": price}
	if code != "" {
		body["code"] = code
	}
	return c.api(ctx, http.MethodPut, "/items/"+strconv.FormatInt(id, 10), body, nil)
}

// CreateNextInvoice issues periodic invoice id's next invoice now (POST /periodic-invoices/create-next-invoice/{id});
// FAPI moves its charge date by the same number of days.
func (c *Client) CreateNextInvoice(ctx context.Context, id int64) (Invoice, error) {
	var inv Invoice
	err := c.api(ctx, http.MethodPost, "/periodic-invoices/create-next-invoice/"+strconv.FormatInt(id, 10), map[string]any{}, &inv)
	return inv, err
}

// DeleteItem removes an invoice line (DELETE /items/{id}).
func (c *Client) DeleteItem(ctx context.Context, id int64) error {
	return c.api(ctx, http.MethodDelete, "/items/"+strconv.FormatInt(id, 10), nil, nil)
}

// PaymentsForInvoice lists the payments of invoice id (GET /payments/?searchInvoice=number): only those whose
// Invoice is exactly id, never a payment that merely matches the number text.
func (c *Client) PaymentsForInvoice(ctx context.Context, id int64, number string) ([]Payment, error) {
	var out struct {
		Payments []Payment `json:"payments"`
	}
	if err := c.api(ctx, http.MethodGet, "/payments/?searchInvoice="+url.QueryEscape(number)+"&limit=20", nil, &out); err != nil {
		return nil, err
	}
	var mine []Payment
	for _, p := range out.Payments {
		if p.Invoice != nil && *p.Invoice == id {
			mine = append(mine, p)
		}
	}
	return mine, nil
}

// ErrRefundUnknown: FAPI's answer to a refund had an error_info of a shape we do not know. The refund may have
// happened: the caller treats the outcome as unknown (never as failed) and checks refunded_amount.
var ErrRefundUnknown = errors.New("fapi: refund answer not understood")

// Refund refunds amount Kč of payment id (PUT /payments/{id}). Not idempotent: FAPI refunds again on a repeat. A
// gateway refusal comes back as HTTP 200 with a non-empty JSON string in error_info: *RefundError. Any other
// error_info shape is ErrRefundUnknown. The returned Payment carries refunded_amount: compare it with the value
// read before the call to know what happened.
func (c *Client) Refund(ctx context.Context, id, amount int64, reason string) (Payment, error) {
	var p Payment
	if err := c.api(ctx, http.MethodPut, "/payments/"+strconv.FormatInt(id, 10), map[string]any{
		"amount_to_refund": amount, "refund_reason": reason,
	}, &p); err != nil {
		return p, err
	}
	info := strings.TrimSpace(string(p.ErrorInfo))
	if info == "" || info == "null" || info == `""` {
		return p, nil
	}
	var s string
	if json.Unmarshal(p.ErrorInfo, &s) == nil && strings.TrimSpace(s) != "" {
		return p, &RefundError{Info: s}
	}
	return p, ErrRefundUnknown
}

// NewDiscountCode is a coupon mirrored to FAPI.
type NewDiscountCode struct {
	Code     string
	Percent  int64 // percent coupons
	AmountKc int64 // amount coupons
	MaxUses  *int64
	EndDate  string // YYYY-MM-DD, "" = none
	FormIDs  []int64
}

// CreateDiscountCode is POST /discount-codes/.
func (c *Client) CreateDiscountCode(ctx context.Context, in NewDiscountCode) (DiscountCode, error) {
	body := map[string]any{"name": in.Code, "code": in.Code, "including_vat": true, "assign_form_ids": in.FormIDs}
	if in.Percent > 0 {
		body["type"], body["percent_discount"] = "percent", in.Percent
	} else {
		body["type"], body["discount_amounts"] = "cash", map[string]int64{"CZK": in.AmountKc}
	}
	switch {
	case in.MaxUses != nil && in.EndDate != "":
		body["validity_type"], body["maximum_use"], body["end_date"] = "range_and_maximum_use", *in.MaxUses, in.EndDate
	case in.MaxUses != nil:
		body["validity_type"], body["maximum_use"] = "maximum_use", *in.MaxUses
	case in.EndDate != "":
		body["validity_type"], body["end_date"] = "range", in.EndDate
	default:
		body["validity_type"] = "always"
	}
	var dc DiscountCode
	err := c.api(ctx, http.MethodPost, "/discount-codes/", body, &dc)
	return dc, err
}

// DeleteDiscountCode is DELETE /discount-codes/{id}.
func (c *Client) DeleteDiscountCode(ctx context.Context, id int64) error {
	err := c.api(ctx, http.MethodDelete, "/discount-codes/"+strconv.FormatInt(id, 10), nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// OrderByPath is the public GET /api/v1/public/order-conversion/{path} (no auth).
func (c *Client) OrderByPath(ctx context.Context, path string) (Order, error) {
	var o Order
	_, err := c.do(ctx, c.PublicURL, http.MethodGet, "/api/v1/public/order-conversion/"+url.PathEscape(path), nil, &o, false, "")
	return o, err
}

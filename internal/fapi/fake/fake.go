// Package fake is an in-memory FAPI for tests and the local stack (cmd/fakefapi). It serves the REST endpoints the
// gateway's client calls (internal/fapi), FAPI's hosted form script and order page (control.go), and sends the
// webhooks FAPI would send. It is not a mock: the gateway talks to it over HTTP with its real client.
package fake

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Form is one fake FAPI sales form: one item; recurring when Period is set; a trial form replaces its item with the
// Full* item from the 2nd invoice (FAPI help 67).
type Form struct {
	ID           int64  `json:"id"`
	Path         string `json:"path"`
	ItemCode     string `json:"item_code"`
	ItemName     string `json:"item_name"`
	Price        int64  `json:"price"`
	Period       string `json:"period"` // "1 months", "3 months"; "" = one-off
	TrialDays    int    `json:"trial_days"`
	FullItemCode string `json:"full_item_code"`
	FullItemName string `json:"full_item_name"`
	FullPrice    int64  `json:"full_price"`
	// Proforma: the form issues a proforma; when it is paid FAPI issues its tax document (type invoice, parent = the
	// proforma) and the "paid" webhook comes for the tax document first, then for the proforma (the worst order).
	Proforma bool `json:"proforma"`
}

// Config sets up the fake. The *URL fields are where it sends webhooks ("" = not sent; Notify sees them anyway).
type Config struct {
	Username, APIKey string
	Forms            []Form
	CheckoutFieldID  int64
	RenewalPaths     bool   // renewal invoices get a public path (FAPI question 6)
	PaidURL          string // global webhook "paid"
	CancelledURL     string // global webhook "cancelled"
	AlertURL         string // alert webhook (JSON)
	FormActionURL    string // form action "run script at URL"; the event is added as &event=
	ThankYouURL      string // the forms' thank-you page; ?path=… is added
	Delay            time.Duration
	Sync             bool                                  // send webhooks before returning (tests)
	Notify           func(channel string, body url.Values) // tests: told of every webhook, sent or not
}

// ErrSuspended: a renewal of a suspended periodic invoice.
var ErrSuspended = errors.New("fake fapi: periodic invoice suspended")

type item struct {
	ID    int64   `json:"id"`
	Name  string  `json:"name"`
	Code  *string `json:"code"`
	Price float64 `json:"price"`
	Count float64 `json:"count"`
	Type  string  `json:"type"`
}

type invoice struct {
	ID                  int64            `json:"id"`
	Number              string           `json:"number"`
	Type                string           `json:"type"`
	Client              int64            `json:"client"`
	Paid                bool             `json:"paid"`
	Cancelled           bool             `json:"cancelled"`
	CreditNote          bool             `json:"credit_note"`
	Parent              *int64           `json:"parent"`
	Path                *string          `json:"path"`
	PeriodicInvoice     *int64           `json:"periodic_invoice"`
	PaidOn              *string          `json:"paid_on"`
	AutomaticChargeDate *string          `json:"automatic_charge_date"`
	Total               float64          `json:"total"`
	Currency            string           `json:"currency"`
	PaymentType         string           `json:"payment_type"`
	IsTest              bool             `json:"is_test"`
	Customer            map[string]any   `json:"customer"`
	Items               []*item          `json:"items"`
	CustomFields        []map[string]any `json:"custom_fields"`
	template            bool             // a periodic invoice's template (never paid, never listed)
}

type periodic struct {
	ID       int64  `json:"id"`
	Invoice  int64  `json:"invoice"` // current template
	Status   string `json:"status"`
	Period   string `json:"period"`
	attempts map[int64]int
}

type payment struct {
	ID             int64   `json:"id"`
	Total          float64 `json:"total"`
	RefundedAmount float64 `json:"refunded_amount"`
	Refundable     bool    `json:"refundable"`
	Invoice        int64   `json:"invoice"`
}

// Server is the fake FAPI.
type Server struct {
	cfg        Config
	mu         sync.Mutex
	base       string
	seq        int64
	number     int64
	clients    map[string]int64 // email → client id
	emails     map[int64]string
	invoices   map[int64]*invoice
	periodics  map[int64]*periodic
	payments   map[int64]*payment
	discounts  map[int64]map[string]any
	forms      map[string]Form
	failRefund string
	hooksOff   bool
	sent       []string // "channel id status" of every delivered webhook
	created    []int64  // invoices issued by create-next-invoice
}

// New makes a fake FAPI.
func New(cfg Config) *Server {
	s := &Server{cfg: cfg}
	s.reset()
	return s
}

// reset empties the state (lock held or not yet shared).
func (s *Server) reset() {
	s.seq, s.number = 1000, 20260000
	s.clients, s.emails = map[string]int64{}, map[int64]string{}
	s.invoices, s.periodics, s.payments = map[int64]*invoice{}, map[int64]*periodic{}, map[int64]*payment{}
	s.discounts, s.forms, s.sent, s.failRefund, s.created = map[int64]map[string]any{}, map[string]Form{}, nil, "", nil
	for _, f := range s.cfg.Forms {
		s.forms[f.Path] = f
	}
}

// SetBaseURL sets the address browsers use to reach the fake (form script, order pages).
func (s *Server) SetBaseURL(u string) { s.mu.Lock(); s.base = strings.TrimRight(u, "/"); s.mu.Unlock() }

// FailNextRefund makes the next refund answer HTTP 200 with error_info info.
func (s *Server) FailNextRefund(info string) { s.mu.Lock(); s.failRefund = info; s.mu.Unlock() }

// SetForm adds or replaces a form (the control page and /_fake/forms use it).
func (s *Server) SetForm(f Form) { s.mu.Lock(); s.forms[f.Path] = f; s.mu.Unlock() }

func (s *Server) nextID() int64 { s.seq++; return s.seq }

func token() string {
	b := make([]byte, 20)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func strp(v string) *string { return &v }
func i64p(v int64) *int64   { return &v }
func i64s(n int64) string   { return strconv.FormatInt(n, 10) }

func (s *Server) newInvoice(client int64, items []*item, tmpl bool) *invoice {
	inv := &invoice{ID: s.nextID(), Type: "invoice", Client: client, Currency: "CZK", PaymentType: "credit card",
		IsTest: true, Items: items, Customer: map[string]any{"email": s.emails[client], "name": ""}, template: tmpl}
	if !tmpl {
		s.number++
		inv.Number = strconv.FormatInt(s.number, 10)
	}
	for _, it := range items {
		inv.Total += it.Price * it.Count
	}
	s.invoices[inv.ID] = inv
	return inv
}

func (s *Server) copyItems(src []*item) []*item {
	out := make([]*item, 0, len(src))
	for _, it := range src {
		c := *it
		c.ID = s.nextID()
		out = append(out, &c)
	}
	return out
}

// markPaid marks inv paid with a payment row (lock held).
func (s *Server) markPaid(inv *invoice) {
	inv.Paid = true
	inv.PaidOn = strp(time.Now().Format("2006-01-02"))
	p := &payment{ID: s.nextID(), Total: inv.Total, Refundable: true, Invoice: inv.ID}
	s.payments[p.ID] = p
}

// Handler serves the REST API, the hosted pages and the control endpoints.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if u, k, ok := r.BasicAuth(); !ok || u != s.cfg.Username || k != s.cfg.APIKey {
				http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			h(w, r)
		})
	}
	api("GET /invoices/{id}", s.getInvoice)
	api("GET /invoices/", s.listInvoices)
	api("POST /invoices/", s.createInvoice)
	api("PUT /invoices/{id}", s.updateInvoice)
	api("GET /periodic-invoices/{id}", s.getPeriodic)
	api("PUT /periodic-invoices/{id}", s.updatePeriodic)
	api("POST /periodic-invoices/create-next-invoice/{id}", s.createNext)
	api("PUT /items/{id}", s.updateItem)
	api("DELETE /items/{id}", s.deleteItem)
	api("GET /payments/", s.listPayments)
	api("PUT /payments/{id}", s.refund)
	api("POST /discount-codes/", s.createDiscount)
	api("DELETE /discount-codes/{id}", s.deleteDiscount)
	mux.HandleFunc("GET /api/v1/public/order-conversion/{path}", s.orderByPath)
	s.controlRoutes(mux) // control.go
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
}

func idOf(r *http.Request) int64 { n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64); return n }

func (s *Server) getInvoice(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	inv, ok := s.invoices[idOf(r)]
	var cp invoice
	if ok {
		cp = *inv
		cp.Items = snapshotItems(inv.Items) // marshalled after the lock is released
	}
	s.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "application/pdf") {
		w.Header().Set("Content-Type", "application/pdf")
		fmt.Fprintf(w, "%%PDF-1.4\n%% fake FAPI invoice %s\n", cp.Number)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Server) listInvoices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	out := []invoice{}
	for _, inv := range s.invoices {
		if inv.template {
			continue
		}
		if v := q.Get("number"); v != "" && inv.Number != v {
			continue
		}
		if v := q.Get("periodic_invoice"); v != "" && (inv.PeriodicInvoice == nil || i64s(*inv.PeriodicInvoice) != v) {
			continue
		}
		if v := q.Get("parent"); v != "" && (inv.Parent == nil || i64s(*inv.Parent) != v) {
			continue
		}
		if v := q.Get("client_email"); v != "" && s.emails[inv.Client] != strings.ToLower(v) {
			continue
		}
		switch q.Get("status") {
		case "paid":
			if !inv.Paid {
				continue
			}
		case "issued":
			if inv.Paid || inv.Cancelled {
				continue
			}
		case "cancelled":
			if !inv.Cancelled {
				continue
			}
		}
		cp := *inv
		cp.Items = snapshotItems(inv.Items)
		out = append(out, cp)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	writeJSON(w, http.StatusOK, map[string]any{"invoices": out})
}

func (s *Server) createInvoice(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Client     int64   `json:"client"`
		CreditNote bool    `json:"credit_note"`
		Parent     *int64  `json:"parent"`
		Items      []*item `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Items) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad request"})
		return
	}
	s.mu.Lock()
	if in.CreditNote && (in.Parent == nil || s.invoices[*in.Parent] == nil) {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "parent required"})
		return
	}
	for _, it := range in.Items {
		it.ID = s.nextID()
		if it.Count == 0 {
			it.Count = 1
		}
	}
	inv := s.newInvoice(in.Client, in.Items, false)
	if in.CreditNote {
		inv.CreditNote, inv.Type, inv.Parent, inv.Paid = true, "credit_note", in.Parent, true
	} else {
		inv.Path = strp(token())
	}
	cp := *inv
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, cp)
}

func (s *Server) updateInvoice(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	inv, ok := s.invoices[idOf(r)]
	if !ok {
		s.mu.Unlock()
		notFound(w)
		return
	}
	cancelled := false
	if v, ok := in["cancelled"].(bool); ok && v && !inv.Cancelled {
		inv.Cancelled, cancelled = true, true
	}
	if v, ok := in["automatic_charge_date"].(string); ok {
		inv.AutomaticChargeDate = strp(v)
	}
	cp := *inv
	s.mu.Unlock()
	if cancelled {
		s.send("cancelled", s.cfg.CancelledURL, url.Values{"id": {i64s(cp.ID)}})
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Server) getPeriodic(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	p, ok := s.periodics[idOf(r)]
	var cp periodic
	if ok {
		cp = *p
	}
	s.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

// createNext issues the periodic invoice's next invoice now (charge date: 7 days later).
func (s *Server) createNext(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	inv, err := s.issueNext(idOf(r))
	var cp invoice
	if err == nil {
		inv.AutomaticChargeDate = strp(time.Now().AddDate(0, 0, 7).Format("2006-01-02"))
		s.created = append(s.created, inv.ID)
		cp = *inv
		cp.Items = snapshotItems(inv.Items)
	}
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Server) updatePeriodic(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Status string `json:"status"`
		Period string `json:"period"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	p, ok := s.periodics[idOf(r)]
	var cp periodic
	if ok {
		if in.Status == "active" || in.Status == "suspended" {
			p.Status = in.Status
		}
		if in.Period != "" {
			p.Period = in.Period
		}
		cp = *p
	}
	s.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

// findItem is the line with id and its invoice (lock held).
func (s *Server) findItem(id int64) (*invoice, int) {
	for _, inv := range s.invoices {
		for i, it := range inv.Items {
			if it.ID == id {
				return inv, i
			}
		}
	}
	return nil, -1
}

func (s *Server) updateItem(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  *string  `json:"name"`
		Price *float64 `json:"price"`
		Code  *string  `json:"code"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, i := s.findItem(idOf(r))
	if inv == nil {
		notFound(w)
		return
	}
	if inv.Paid || inv.Cancelled {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invoice is closed"})
		return
	}
	if in.Name != nil {
		inv.Items[i].Name = *in.Name
	}
	if in.Code != nil {
		inv.Items[i].Code = strp(*in.Code)
	}
	if in.Price != nil {
		inv.Total += (*in.Price - inv.Items[i].Price) * inv.Items[i].Count
		inv.Items[i].Price = *in.Price
	}
	writeJSON(w, http.StatusOK, inv.Items[i])
}

func (s *Server) deleteItem(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, i := s.findItem(idOf(r))
	if inv == nil {
		notFound(w)
		return
	}
	inv.Total -= inv.Items[i].Price * inv.Items[i].Count
	inv.Items = append(inv.Items[:i], inv.Items[i+1:]...)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listPayments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("searchInvoice")
	s.mu.Lock()
	out := []payment{}
	for _, p := range s.payments {
		if inv := s.invoices[p.Invoice]; inv != nil && (q == "" || strings.Contains(inv.Number, q)) {
			out = append(out, *p)
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"payments": out})
}

func (s *Server) refund(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Amount *float64 `json:"amount_to_refund"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.payments[idOf(r)]
	if !ok {
		notFound(w)
		return
	}
	if in.Amount == nil {
		writeJSON(w, http.StatusOK, p)
		return
	}
	if s.failRefund != "" {
		info := s.failRefund
		s.failRefund = ""
		writeJSON(w, http.StatusOK, map[string]any{"id": p.ID, "total": p.Total, "refunded_amount": p.RefundedAmount, "error_info": info})
		return
	}
	if *in.Amount <= 0 || p.RefundedAmount+*in.Amount > p.Total {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid refund amount"})
		return
	}
	p.RefundedAmount += *in.Amount
	p.Refundable = p.RefundedAmount < p.Total
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) createDiscount(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	id := s.nextID()
	in["id"] = id
	in["code"] = strings.ToUpper(fmt.Sprint(in["code"]))
	s.discounts[id] = in
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, in)
}

func (s *Server) deleteDiscount(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	_, ok := s.discounts[idOf(r)]
	delete(s.discounts, idOf(r))
	s.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) orderByPath(w http.ResponseWriter, r *http.Request) {
	path := r.PathValue("path")
	s.mu.Lock()
	var out map[string]any
	for _, inv := range s.invoices {
		if inv.Path != nil && *inv.Path == path {
			n, _ := strconv.ParseInt(inv.Number, 10, 64)
			out = map[string]any{"number": n, "paid": inv.Paid, "cancelled": inv.Cancelled, "qr_code_path": path}
		}
	}
	s.mu.Unlock()
	if out == nil {
		notFound(w)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// send posts a webhook (never with the lock held). Global and form-action webhooks are form-encoded id, time,
// security; the alert channel posts JSON (body["json"]).
func (s *Server) send(channel, target string, body url.Values) {
	if body.Get("time") == "" && channel != "alert" {
		now := strconv.FormatInt(time.Now().Unix(), 10)
		sum := sha1.Sum([]byte(now + body.Get("id")))
		body.Set("time", now)
		body.Set("security", hex.EncodeToString(sum[:]))
	}
	if s.cfg.Notify != nil {
		s.cfg.Notify(channel, body)
	}
	s.mu.Lock()
	off := s.hooksOff
	s.mu.Unlock()
	if target == "" || off {
		return
	}
	deliver := func() {
		var resp *http.Response
		var err error
		if channel == "alert" {
			resp, err = http.Post(target, "application/json", strings.NewReader(body.Get("json")))
		} else {
			resp, err = http.PostForm(target, body)
		}
		status := "error"
		if err == nil {
			status = strconv.Itoa(resp.StatusCode)
			resp.Body.Close()
		}
		s.mu.Lock()
		s.sent = append(s.sent, channel+" "+body.Get("id")+" "+status)
		s.mu.Unlock()
	}
	if s.cfg.Sync {
		deliver()
		return
	}
	go func() { time.Sleep(s.cfg.Delay); deliver() }()
}

// SetHooksOff stops (true) or resumes webhook deliveries; Notify still sees them.
func (s *Server) SetHooksOff(off bool) { s.mu.Lock(); s.hooksOff = off; s.mu.Unlock() }

// SetRenewalPaths turns the public path of renewal invoices on or off (FAPI question 6).
func (s *Server) SetRenewalPaths(on bool) { s.mu.Lock(); s.cfg.RenewalPaths = on; s.mu.Unlock() }

// snapshotItems copies items (same ids) so a handler can marshal them after releasing the lock.
func snapshotItems(src []*item) []*item {
	out := make([]*item, 0, len(src))
	for _, it := range src {
		c := *it
		out = append(out, &c)
	}
	return out
}

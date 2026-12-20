package fake

import (
	"encoding/json"
	"errors"
	"html"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// OrderInput is what the hosted form sends: the customer and the prefilled fields.
type OrderInput struct {
	Email        string           `json:"email"`
	Name         string           `json:"name"`
	Company      string           `json:"company"`
	IC           string           `json:"ic"`
	DIC          string           `json:"dic"`
	DiscountCode string           `json:"discount_code"`
	CustomFields map[int64]string `json:"-"`
}

// OrderResult is the created, paid first invoice and where the browser goes next.
type OrderResult struct {
	InvoiceID  int64  `json:"invoice_id"`
	DocumentID int64  `json:"document_id,omitempty"` // a proforma's tax document
	Path       string `json:"path"`
	Redirect   string `json:"redirect"`
}

// CreateOrder is a customer paying form formPath: client by email, a paid invoice with the form's item (minus a
// discount code), a periodic invoice and its template (the full item for a trial form; a discount line is kept, i.e.
// FAPI's "every payment" default), a payment, the "paid" webhook.
func (s *Server) CreateOrder(formPath string, in OrderInput) (OrderResult, error) {
	s.mu.Lock()
	f, ok := s.forms[formPath]
	if !ok {
		s.mu.Unlock()
		return OrderResult{}, errors.New("fake fapi: unknown form " + formPath)
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	client, ok := s.clients[email]
	if !ok {
		client = s.nextID()
		s.clients[email], s.emails[client] = client, email
	}
	items := []*item{{ID: s.nextID(), Name: f.ItemName, Code: strp(f.ItemCode), Price: float64(f.Price), Count: 1, Type: "service"}}
	if code := strings.ToUpper(strings.TrimSpace(in.DiscountCode)); code != "" {
		for _, d := range s.discounts {
			if d["code"] != code {
				continue
			}
			off := 0.0
			if pct, ok := d["percent_discount"].(float64); ok {
				off = math.Floor(float64(f.Price)*pct/100 + 0.5) // whole Kč, half up: as the gateway's couponDiscount
			} else if am, ok := d["discount_amounts"].(map[string]any); ok {
				off, _ = am["CZK"].(float64)
			}
			if left := float64(f.Price) - off; left < 15 { // the gateway's minCharge: no 0 Kč card orders
				off = math.Max(float64(f.Price)-15, 0)
			}
			items = append(items, &item{ID: s.nextID(), Name: code, Price: -off, Count: 1, Type: "discount"})
		}
	}
	inv := s.newInvoice(client, items, false)
	inv.Path = strp(token())
	inv.Customer = map[string]any{"email": email, "name": in.Name, "ic": in.IC, "dic": in.DIC}
	for id, v := range in.CustomFields {
		inv.CustomFields = append(inv.CustomFields, map[string]any{"custom_field_id": id, "value": v, "name": "sb_checkout"})
	}
	if f.Period != "" {
		tItems := s.copyItems(items)
		if f.TrialDays > 0 {
			tItems[0].Name, tItems[0].Code, tItems[0].Price = f.FullItemName, strp(f.FullItemCode), float64(f.FullPrice)
		}
		tmpl := s.newInvoice(client, tItems, true)
		p := &periodic{ID: s.nextID(), Invoice: tmpl.ID, Status: "active", Period: f.Period, attempts: map[int64]int{}}
		s.periodics[p.ID] = p
		inv.PeriodicInvoice, tmpl.PeriodicInvoice = i64p(p.ID), i64p(p.ID)
	}
	var child *invoice
	if f.Proforma {
		inv.Type = "proforma"
	}
	s.markPaid(inv)
	if f.Proforma {
		child = s.newInvoice(client, s.copyItems(items), false)
		child.Parent, child.Paid, child.PaidOn = i64p(inv.ID), true, inv.PaidOn
		child.Customer, child.CustomFields, child.PeriodicInvoice = inv.Customer, inv.CustomFields, inv.PeriodicInvoice
	}
	res := OrderResult{InvoiceID: inv.ID, Path: *inv.Path}
	if child != nil {
		res.DocumentID = child.ID
	}
	if s.cfg.ThankYouURL != "" {
		res.Redirect = s.cfg.ThankYouURL + "?path=" + url.QueryEscape(*inv.Path)
	}
	s.mu.Unlock()
	if child != nil {
		s.send("paid", s.cfg.PaidURL, url.Values{"id": {i64s(child.ID)}})
	}
	s.send("paid", s.cfg.PaidURL, url.Values{"id": {i64s(inv.ID)}})
	return res, nil
}

// issueNext issues the next invoice of periodic id from its template (lock held): path null and no item codes, as
// FAPI's renewal invoices come (tennis-brothers FAPI_WEBHOOK.md).
func (s *Server) issueNext(id int64) (*invoice, error) {
	p, ok := s.periodics[id]
	if !ok {
		return nil, errors.New("fake fapi: unknown periodic invoice")
	}
	if p.Status != "active" {
		return nil, ErrSuspended
	}
	items := s.copyItems(s.invoices[p.Invoice].Items)
	for _, it := range items {
		it.Code = nil
	}
	inv := s.newInvoice(s.invoices[p.Invoice].Client, items, false)
	inv.PeriodicInvoice = i64p(id)
	if s.cfg.RenewalPaths {
		inv.Path = strp(token())
	}
	return inv, nil
}

// openInvoice is periodic id's newest issued, unpaid invoice, or a newly issued one (lock held).
func (s *Server) openInvoice(id int64) (*invoice, error) {
	var open *invoice
	for _, inv := range s.invoices {
		if !inv.template && inv.PeriodicInvoice != nil && *inv.PeriodicInvoice == id && !inv.Paid && !inv.Cancelled {
			if open == nil || inv.ID > open.ID {
				open = inv
			}
		}
	}
	if open != nil {
		return open, nil
	}
	return s.issueNext(id)
}

// IssueNext issues periodic id's next invoice now, as FAPI does 7 days before the period ends, with automatic charge
// date chargeDay (YYYY-MM-DD; "" = none). An open invoice already issued is answered instead.
func (s *Server) IssueNext(id int64, chargeDay string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, err := s.openInvoice(id)
	if err != nil {
		return 0, err
	}
	if chargeDay != "" {
		inv.AutomaticChargeDate = strp(chargeDay)
	}
	return inv.ID, nil
}

// CreatedNext lists the invoices issued through create-next-invoice.
func (s *Server) CreatedNext() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.created...)
}

// InvoiceTotal is invoice id's total (0 = unknown) and whether it is cancelled.
func (s *Server) InvoiceTotal(id int64) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invoices[id]
	if !ok {
		return 0, false
	}
	return int64(inv.Total), inv.Cancelled
}

// Renew charges periodic id's next invoice successfully (the open one if a charge failed before) and sends "paid".
func (s *Server) Renew(id int64) (int64, error) {
	s.mu.Lock()
	inv, err := s.openInvoice(id)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	s.markPaid(inv)
	s.mu.Unlock()
	s.send("paid", s.cfg.PaidURL, url.Values{"id": {i64s(inv.ID)}})
	return inv.ID, nil
}

// Fail makes the charge of periodic id's open invoice fail and sends the alert; final (or the 5th attempt) sends the
// "stopped in gateway" type. The data shape is our guess (FAPI documents no data for these alert types): the
// receiver parses it defensively (Decision 11).
func (s *Server) Fail(id int64, final bool) (int64, error) {
	s.mu.Lock()
	inv, err := s.openInvoice(id)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	p := s.periodics[id]
	p.attempts[inv.ID]++
	attempt := p.attempts[inv.ID]
	typ := "recurring-failed-to-charge"
	if final || attempt >= 5 {
		typ = "recurring-failed-to-charge-stopped-in-gateway"
	}
	alertID := s.nextID()
	s.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"id": alertID, "type": typ, "occurred_at": time.Now().Format("2006-01-02 15:04:05"),
		"priority": "high", "seen": false,
		"data": map[string]any{"invoice_id": inv.ID, "periodic_invoice_id": id, "attempt": attempt, "reason": "Card declined"}})
	s.send("alert", s.cfg.AlertURL, url.Values{"id": {i64s(alertID)}, "json": {string(body)}})
	return inv.ID, nil
}

// CustomerStop is the customer stopping the subscription on FAPI's order page: suspended + the form action.
func (s *Server) CustomerStop(id int64) error {
	s.mu.Lock()
	p, ok := s.periodics[id]
	if ok {
		p.Status = "suspended"
	}
	s.mu.Unlock()
	if !ok {
		return errors.New("fake fapi: unknown periodic invoice")
	}
	s.formAction("stopped", id)
	return nil
}

// CardRemoved is the customer removing the card on FAPI's order page.
func (s *Server) CardRemoved(id int64) { s.formAction("card_removed", id) }

// StaffCreditNote is a credit note made in FAPI's admin (not by us) against invoice id.
func (s *Server) StaffCreditNote(id, amount int64) (int64, error) {
	s.mu.Lock()
	parent, ok := s.invoices[id]
	if !ok {
		s.mu.Unlock()
		return 0, errors.New("fake fapi: unknown invoice")
	}
	cn := s.newInvoice(parent.Client, []*item{{ID: s.nextID(), Name: "Refund of " + parent.Number, Price: -float64(amount), Count: 1}}, false)
	cn.CreditNote, cn.Type, cn.Parent, cn.Paid = true, "credit_note", i64p(id), true
	s.mu.Unlock()
	s.formAction("credit_note", cn.ID)
	return cn.ID, nil
}

// PayPath pays the unpaid invoice with public path (the order page's Pay button) and sends "paid".
func (s *Server) PayPath(path string) (int64, error) {
	s.mu.Lock()
	var inv *invoice
	for _, x := range s.invoices {
		if x.Path != nil && *x.Path == path {
			inv = x
		}
	}
	if inv == nil || inv.Paid || inv.Cancelled {
		s.mu.Unlock()
		return 0, errors.New("fake fapi: nothing to pay")
	}
	s.markPaid(inv)
	s.mu.Unlock()
	s.send("paid", s.cfg.PaidURL, url.Values{"id": {i64s(inv.ID)}})
	return inv.ID, nil
}

func (s *Server) formAction(event string, id int64) {
	target := s.cfg.FormActionURL
	if target != "" {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + "event=" + event
	}
	s.send("form:"+event, target, url.Values{"id": {i64s(id)}})
}

// controlRoutes serves FAPI's hosted parts (form script, create-order, order page) and the rehearsal controls.
func (s *Server) controlRoutes(mux *http.ServeMux) {
	cors := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			if r.Method == http.MethodOptions || h == nil {
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /script.php", s.formScript)
	mux.HandleFunc("OPTIONS /create-order", cors(nil))
	mux.HandleFunc("POST /create-order", cors(func(w http.ResponseWriter, r *http.Request) {
		var raw struct {
			OrderInput
			Fields map[string]string `json:"custom_fields"`
		}
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad json"})
			return
		}
		in := raw.OrderInput
		in.CustomFields = map[int64]string{}
		for k, v := range raw.Fields {
			if id, err := strconv.ParseInt(k, 10, 64); err == nil {
				in.CustomFields[id] = v
			}
		}
		res, err := s.CreateOrder(r.URL.Query().Get("id"), in)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	}))
	mux.HandleFunc("GET /order-status-page/{path}", s.orderPage)
	mux.HandleFunc("POST /_fake/pay/{path}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.PayPath(r.PathValue("path")); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Redirect(w, r, "/order-status-page/"+r.PathValue("path"), http.StatusSeeOther)
	})
	ctl := func(pattern string, f func(id int64, r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			out, err := f(idOf(r), r)
			if err != nil {
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
		})
	}
	ok := map[string]bool{"ok": true}
	ctl("POST /_fake/renew/{id}", func(id int64, _ *http.Request) (any, error) {
		inv, err := s.Renew(id)
		return map[string]int64{"invoice_id": inv}, err
	})
	ctl("POST /_fake/issue/{id}", func(id int64, r *http.Request) (any, error) {
		inv, err := s.IssueNext(id, r.URL.Query().Get("charge"))
		return map[string]int64{"invoice_id": inv}, err
	})
	ctl("POST /_fake/fail/{id}", func(id int64, r *http.Request) (any, error) {
		inv, err := s.Fail(id, r.URL.Query().Get("final") == "1")
		return map[string]int64{"invoice_id": inv}, err
	})
	ctl("POST /_fake/stop/{id}", func(id int64, _ *http.Request) (any, error) { return ok, s.CustomerStop(id) })
	ctl("POST /_fake/card-removed/{id}", func(id int64, _ *http.Request) (any, error) { s.CardRemoved(id); return ok, nil })
	ctl("POST /_fake/credit-note/{id}", func(id int64, r *http.Request) (any, error) {
		amount, _ := strconv.ParseInt(r.URL.Query().Get("amount"), 10, 64)
		cn, err := s.StaffCreditNote(id, amount)
		return map[string]int64{"credit_note_id": cn}, err
	})
	ctl("POST /_fake/fail-next-refund", func(_ int64, r *http.Request) (any, error) {
		s.FailNextRefund(r.URL.Query().Get("info"))
		return ok, nil
	})
	ctl("POST /_fake/reset", func(int64, *http.Request) (any, error) {
		s.mu.Lock()
		s.reset()
		s.mu.Unlock()
		return ok, nil
	})
	mux.HandleFunc("POST /_fake/forms", func(w http.ResponseWriter, r *http.Request) {
		var f Form
		if json.NewDecoder(r.Body).Decode(&f) != nil || f.Path == "" || f.ID == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id and path required"})
			return
		}
		s.SetForm(f)
		writeJSON(w, http.StatusOK, f)
	})
	mux.HandleFunc("GET /_fake/state", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"forms": s.forms, "invoices": s.invoices, "periodic_invoices": s.periodics,
			"payments": s.payments, "discount_codes": s.discounts, "webhooks_sent": s.sent})
	})
	mux.HandleFunc("GET /_fake/", s.adminPage)
}

// formScript is FAPI's embed script: it renders a minimal form where the script tag sits, prefilled from the page's
// fapi-form-* parameters (FAPI help 46), and posts to /create-order. Decline shows the message the bank would.
func (s *Server) formScript(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	f, ok := s.forms[r.URL.Query().Get("id")]
	base := s.base
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	if !ok {
		w.Write([]byte(`document.currentScript.insertAdjacentHTML('afterend','<p>Fake FAPI: unknown form</p>');`))
		return
	}
	cfg, _ := json.Marshal(map[string]any{"base": base, "form": f, "field": s.cfg.CheckoutFieldID})
	w.Write([]byte(`(function(){var c=` + string(cfg) + `;var q=new URLSearchParams(location.search);
var el=document.createElement('div');el.className='fake-fapi-form';el.style.cssText='border:2px dashed #888;padding:16px;font:14px sans-serif';
var esc=function(v){return String(v).replace(/[&<>"']/g,function(ch){return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[ch]})};
el.innerHTML='<strong>Fake FAPI</strong><p>'+esc(c.form.item_name)+' · '+esc(c.form.price)+' Kč</p><p>'+esc(q.get('fapi-form-email')||'')+'</p>'
+'<button type="button" data-a="pay">Pay</button> <button type="button" data-a="decline">Decline</button><p class="msg"></p>';
document.currentScript.after(el);
el.querySelector('[data-a=decline]').onclick=function(){el.querySelector('.msg').textContent='Card declined by the bank'};
el.querySelector('[data-a=pay]').onclick=function(){var cf={};cf[c.field]=q.get('fapi-form-customField-'+c.field)||'';
fetch(c.base+'/create-order?id='+encodeURIComponent(c.form.path),{method:'POST',headers:{'Content-Type':'application/json'},
body:JSON.stringify({email:q.get('fapi-form-email'),name:((q.get('fapi-form-name')||'')+' '+(q.get('fapi-form-surname')||'')).trim(),
company:q.get('fapi-form-company')||'',ic:q.get('fapi-form-ic')||'',dic:q.get('fapi-form-dic')||'',
discount_code:q.get('fapi-form-discountCode')||'',custom_fields:cf})}).then(function(r){return r.json()})
.then(function(j){if(j.redirect){location.href=j.redirect}else{el.querySelector('.msg').textContent='Paid · '+j.path}})};})();`))
}

// orderPage is FAPI's order status page: the invoice and, while unpaid, a Pay button.
func (s *Server) orderPage(w http.ResponseWriter, r *http.Request) {
	path := r.PathValue("path")
	s.mu.Lock()
	var number, state string
	var total float64
	found := false
	for _, x := range s.invoices {
		if x.Path != nil && *x.Path == path {
			found, number, total = true, x.Number, x.Total
			switch {
			case x.Paid:
				state = "Paid"
			case x.Cancelled:
				state = "Cancelled"
			default:
				state = "Unpaid"
			}
		}
	}
	s.mu.Unlock()
	if !found {
		http.Error(w, "unknown order", http.StatusNotFound)
		return
	}
	btn := ""
	if state == "Unpaid" {
		btn = `<form method="post" action="/_fake/pay/` + html.EscapeString(url.PathEscape(path)) + `"><button>Pay</button></form>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(`<!doctype html><title>Fake FAPI order</title><body style="font:14px sans-serif;padding:24px"><h1>Order ` +
		html.EscapeString(number) + `</h1><p>` + strconv.FormatFloat(total, 'f', 0, 64) + ` Kč · ` + state + `</p>` + btn + `</body>`))
}

// adminPage lists periodic invoices with renew / fail / stop buttons (local CP-4 rehearsal). Each button answers
// JSON; press Back to return.
func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	var rows strings.Builder
	for _, p := range s.periodics {
		id := i64s(p.ID)
		rows.WriteString(`<tr><td>` + id + `</td><td>` + html.EscapeString(s.emails[s.invoices[p.Invoice].Client]) + `</td><td>` + html.EscapeString(p.Status) +
			`</td><td>` + html.EscapeString(p.Period) + `</td><td>`)
		for _, a := range []string{"issue", "renew", "fail", "stop", "card-removed"} {
			rows.WriteString(`<form method="post" action="/_fake/` + a + `/` + id + `" style="display:inline"><button>` + a + `</button></form> `)
		}
		rows.WriteString(`<form method="post" action="/_fake/fail/` + id + `?final=1" style="display:inline"><button>fail final</button></form></td></tr>`)
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(`<!doctype html><title>Fake FAPI</title><body style="font:14px sans-serif;padding:24px"><h1>Fake FAPI</h1>
<table border="1" cellpadding="6"><tr><th>Periodic</th><th>Customer</th><th>Status</th><th>Period</th><th></th></tr>` +
		rows.String() + `</table><p><a href="/_fake/state">state (JSON)</a></p></body>`))
}

// DiscountCodes is how many discount codes exist.
func (s *Server) DiscountCodes() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.discounts) }

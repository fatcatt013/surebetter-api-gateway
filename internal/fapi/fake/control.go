package fake

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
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
	InvoiceID int64  `json:"invoice_id"`
	Path      string `json:"path"`
	Redirect  string `json:"redirect"`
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
				off = float64(f.Price) * pct / 100
			} else if am, ok := d["discount_amounts"].(map[string]any); ok {
				off, _ = am["CZK"].(float64)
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
	s.markPaid(inv)
	res := OrderResult{InvoiceID: inv.ID, Path: *inv.Path}
	if s.cfg.ThankYouURL != "" {
		res.Redirect = s.cfg.ThankYouURL + "?path=" + url.QueryEscape(*inv.Path)
	}
	s.mu.Unlock()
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

// controlRoutes serves the hosted form, the order page and /_fake/* (Task 5 fills it in).
func (s *Server) controlRoutes(mux *http.ServeMux) {}

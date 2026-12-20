package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// taxDocument is inv's tax document: inv itself unless it is a proforma, then its paid child (Decision 9). 0, "" when
// FAPI has not issued it yet (the reconcile fills it in).
func (s *Service) taxDocument(ctx context.Context, inv fapi.Invoice) (int64, string, error) {
	if inv.Type != "proforma" {
		return inv.ID, inv.Number, nil
	}
	kids, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{Parent: inv.ID})
	if err != nil {
		return 0, "", err
	}
	for _, k := range kids {
		if (k.Type == "invoice" || k.Type == "simplified_invoice") && !k.CreditNote {
			return k.ID, k.Number, nil
		}
	}
	return 0, "", nil
}

// processInvoice fetches FAPI invoice id and applies it, idempotently (Decision 6). Every webhook, the return page and
// the reconcile end here. Outcomes: applied, flagged, duplicate, updated (tax document filled in), not_paid, cancelled,
// unknown_invoice, unmatched, credit_note. An error = FAPI could not be read or the database failed (the receiver
// answers 500, FAPI retries).
func (s *Service) processInvoice(id int64) (string, error) {
	ctx, cancel := fapiCtx()
	defer cancel()
	inv, err := s.pay.fapi.Invoice(ctx, id)
	if errors.Is(err, fapi.ErrNotFound) {
		return "unknown_invoice", nil
	}
	if err != nil {
		return "", providerErr("fetch invoice", err)
	}
	if inv.CreditNote {
		return s.applyProviderCreditNote(inv)
	}
	if inv.Cancelled {
		return s.applyCancelledInvoice(inv)
	}
	if !inv.Paid {
		return "not_paid", nil
	}
	// A proforma's tax document is processed as its proforma (review 2, C2): the payment row is always keyed on the
	// proforma (FAPI's payment record, our custom field), whichever webhook comes first.
	if inv.Parent != nil && *inv.Parent != 0 && inv.Type != "proforma" {
		parent, err := s.pay.fapi.Invoice(ctx, *inv.Parent)
		if err != nil && !errors.Is(err, fapi.ErrNotFound) {
			return "", providerErr("fetch parent invoice", err)
		}
		if err == nil && parent.Type == "proforma" && parent.Paid && !parent.Cancelled && !parent.CreditNote {
			inv = parent
		}
	}
	docID, docNo, err := s.taxDocument(ctx, inv)
	if err != nil {
		return "", providerErr("tax document", err)
	}
	pi := paidInvoice{inv: inv, docID: docID, docNo: docNo}
	if pi.upTiming, err = s.upgradeTiming(inv); err != nil {
		return "", err
	}
	out, userID, err := s.applyPaid(pi)
	if err != nil {
		return "", err
	}
	if userID != 0 {
		s.conns.AccessChanged(userID)
		s.wakeMailer()
	}
	return out, nil
}

// upgradeTiming is the FAPI timing of the subscription whose upgrade checkout invoice inv may pay (by our invoice id or
// the checkout token), asked before the transaction (review 4, I1); zero when it pays no upgrade.
func (s *Service) upgradeTiming(inv fapi.Invoice) (changeTiming, error) {
	tok := strings.TrimSpace(inv.CustomField(s.pay.cfg.CheckoutFieldID))
	var subID int64
	err := s.db.QueryRow(`SELECT COALESCE(subscription_id, 0) FROM checkouts WHERE kind = 'upgrade' AND status IN ('pending', 'expired')
		AND (provider_invoice_id = ? OR (? <> '' AND token = ?)) ORDER BY id DESC LIMIT 1`, inv.ID, tok, tok).Scan(&subID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && subID == 0) {
		return changeTiming{}, nil
	} else if err != nil {
		return changeTiming{}, err
	}
	sub, err := scanSub(s.db.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE id = ?`, subID))
	if errors.Is(err, sql.ErrNoRows) {
		return changeTiming{}, nil
	} else if err != nil {
		return changeTiming{}, err
	}
	return s.timingOf(sub)
}

// applyPaid matches paid invoice pi and applies it in one transaction (Decision 8).
func (s *Service) applyPaid(pi paidInvoice) (string, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	// A proforma's tax document (or the proforma a document belongs to) was applied with the first one (review C2);
	// the proforma's known child too, whichever of the two was recorded (review 2, C2).
	var parent, child int64
	if pi.inv.Parent != nil {
		parent = *pi.inv.Parent
	}
	if pi.docID != 0 && pi.docID != pi.inv.ID {
		child = pi.docID
	}
	var twin bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM payments WHERE status NOT IN ('failed', 'pending', 'cancelled') AND provider_invoice_id <> ?
		AND (provider_document_id = ? OR provider_invoice_id = ? OR (? <> 0 AND (provider_invoice_id = ? OR provider_document_id = ?))))`,
		pi.inv.ID, pi.inv.ID, parent, child, child, child).Scan(&twin); err != nil {
		return "", 0, err
	} else if twin {
		return "duplicate", 0, nil
	}
	var payID int64
	var status, invNo string
	err = tx.QueryRow(`SELECT id, status, invoice_no FROM payments WHERE provider_invoice_id = ?`, pi.inv.ID).Scan(&payID, &status, &invNo)
	switch {
	case err == nil && status != "failed" && status != "pending" && status != "cancelled":
		if invNo == "" && pi.docNo != "" {
			if _, err := tx.Exec(`UPDATE payments SET provider_document_id = ?, invoice_no = ?, updated_at = ? WHERE id = ?`,
				pi.docID, pi.docNo, s.nowMs(), payID); err != nil {
				return "", 0, err
			}
			return "updated", 0, tx.Commit()
		}
		return "duplicate", 0, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return "", 0, err
	}
	var out string
	var userID int64
	co, found, err := s.matchCheckout(tx, pi)
	switch {
	case err != nil:
		return "", 0, err
	case found && co.kind == "new":
		out, userID, err = s.applyFirstPayment(tx, pi, co)
	case found && co.kind == "upgrade":
		out, userID, err = s.applyUpgradePaid(tx, pi, co)
	default:
		sub, serr := subByProviderRef(tx, pi.periodic())
		switch {
		case serr == nil:
			out, userID, err = s.applyRenewal(tx, pi, sub)
		case errors.Is(serr, ErrNotFound):
			log.Warn().Int64("invoice", pi.inv.ID).Msg("billing: paid invoice matches nothing; recorded for staff")
			if err := s.recordUnmatched(tx, pi); err != nil {
				return "", 0, err
			}
			return "unmatched", 0, tx.Commit()
		default:
			return "", 0, serr
		}
	}
	if err != nil {
		return "", 0, err
	}
	return out, userID, tx.Commit()
}

// recordUnmatched records a paid invoice that matches nothing (review 2, I5): on the account FAPI's client id names
// (else the customer email's live account) as a payment flagged unmatched, else in unmatched_payments. Both show in
// Needs attention; a repeat changes nothing. An invoice of a FAPI periodic invoice (no subscription of ours holds it)
// that carries one of our offers' item codes also stops that periodic invoice, like stopPeriodic after a deletion
// (review 3, N5): nothing grants it, so FAPI must not charge it again; the row keeps the periodic id (recurring in Needs
// attention). Without our item code it may be another product of the same FAPI account (the reconcile lists any paid
// invoice of a customer email): only recorded, never stopped (review 4, I3 a).
func (s *Service) recordUnmatched(tx *sql.Tx, pi paidInvoice) error {
	email := strings.ToLower(strings.TrimSpace(pi.inv.Customer.Email))
	var userID int64
	err := tx.QueryRow(`SELECT id FROM users WHERE (? <> 0 AND provider_client_id = ?) OR (? <> '' AND email = ? AND deleted_at IS NULL)
		ORDER BY (provider_client_id = ?) DESC, deleted_at IS NOT NULL, id LIMIT 1`, pi.inv.Client, pi.inv.Client, email, email, pi.inv.Client).Scan(&userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var periodic sql.NullInt64 // set only for a periodic invoice of ours, which is stopped (review 4, I3 a)
	if pi.inv.PeriodicInvoice != nil && *pi.inv.PeriodicInvoice != 0 {
		if ours, err := carriesOurCode(tx, pi.inv); err != nil {
			return err
		} else if ours {
			periodic = sql.NullInt64{Int64: *pi.inv.PeriodicInvoice, Valid: true}
		}
	}
	now := s.nowMs()
	var res sql.Result
	if userID != 0 {
		res, err = tx.Exec(`INSERT INTO payments (user_id, kind, amount, status, method, provider_invoice_id, provider_document_id, invoice_no, flag,
				provider_periodic_id, created_at, paid_at, updated_at) VALUES (?, 'first', ?, 'paid', ?, ?, ?, ?, 'unmatched', ?, ?, ?, ?)
			ON CONFLICT (provider_invoice_id) DO NOTHING`,
			userID, pi.amount(), pi.method(), pi.inv.ID, nullID(pi.docID), pi.docNo, periodic, now, now, now)
	} else {
		no := pi.docNo
		if no == "" {
			no = pi.inv.Number
		}
		res, err = tx.Exec(`INSERT INTO unmatched_payments (provider_invoice_id, provider_client_id, email, amount, invoice_no, provider_periodic_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (provider_invoice_id) DO NOTHING`, pi.inv.ID, nullID(pi.inv.Client), email, pi.amount(), no, periodic, now)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 || !periodic.Valid {
		return nil
	}
	return s.stopPeriodic(tx, pi.inv.PeriodicInvoice, "Payment matches no subscription")
}

// carriesOurCode: a line of inv carries one of our offers' item codes (any plan, any kind).
func carriesOurCode(q querier, inv fapi.Invoice) (bool, error) {
	for _, it := range inv.Items {
		if it.Code == nil || *it.Code == "" {
			continue
		}
		var ok bool
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM plan_offers WHERE item_code = ?)`, *it.Code).Scan(&ok); err != nil {
			return false, err
		} else if ok {
			return true, nil
		}
	}
	return false, nil
}

// ResolveUnmatched is POST /api/admin/unmatched-payments/{id}/resolve: staff settled an unmatched payment outside the
// app (refunded or granted in FAPI); it leaves Needs attention. ErrNotFound: no open row with that id.
func (s *Service) ResolveUnmatched(a Actor, id int64, note string) error {
	if err := checkText(&note, 500, "note"); err != nil {
		return err
	}
	var inv, amount int64
	if err := s.db.QueryRow(`SELECT provider_invoice_id, amount FROM unmatched_payments WHERE id = ? AND resolved_at IS NULL`, id).
		Scan(&inv, &amount); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if _, err := s.db.Exec(`UPDATE unmatched_payments SET resolved_at = ?, resolved_by = ?, note = ? WHERE id = ? AND resolved_at IS NULL`,
		s.nowMs(), nullID(a.ID), note, id); err != nil {
		return err
	}
	s.logAudit(a.entry("payment.unmatched_resolved", "payment", id, strconv.FormatInt(inv, 10), kc(amount)+" · "+note))
	return nil
}

// ResolvePaymentFlag is POST /api/admin/payments/{id}/flag/resolve {note}: staff settled a flagged payment (refunded,
// granted, or checked it is fine). Who, when and the note are stored on the payment and in the audit log; it leaves
// Needs attention, and the flag stays in the payments history (review 3, minor 1). ErrNotFound: no payment with that id
// and an open flag.
func (s *Service) ResolvePaymentFlag(a Actor, id int64, note string) error {
	if err := checkText(&note, 500, "note"); err != nil {
		return err
	}
	var flag, email string
	var amount int64
	if err := s.db.QueryRow(`SELECT p.flag, p.amount, u.email FROM payments p JOIN users u ON u.id = p.user_id
		WHERE p.id = ? AND p.flag <> '' AND p.flag_resolved_at IS NULL`, id).Scan(&flag, &amount, &email); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if res, err := tx.Exec(`UPDATE payments SET flag_resolved_at = ?, flag_resolved_by = ?, flag_note = ?, updated_at = ?
		WHERE id = ? AND flag <> '' AND flag_resolved_at IS NULL`, s.nowMs(), nullID(a.ID), note, s.nowMs(), id); err != nil {
		return err
	} else if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := s.writeAudit(tx, a.entry("payment.flag_resolved", "payment", id, email, fmt.Sprintf("%s · %s · %s", flag, kc(amount), note))); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) handleResolvePaymentFlag(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if !decodeJSON(w, r, &in, 2<<10) {
		return
	}
	if err := s.ResolvePaymentFlag(ActorOf(r), id, in.Note); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Service) handleResolveUnmatched(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if !decodeJSON(w, r, &in, 2<<10) {
		return
	}
	if err := s.ResolveUnmatched(ActorOf(r), id, in.Note); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// matchCheckout finds the checkout a paid invoice belongs to: our token in the custom field; an upgrade invoice we
// created; else the newest pending new checkout of the invoice's customer email whose offer item code is on it.
func (s *Service) matchCheckout(tx *sql.Tx, pi paidInvoice) (checkoutRow, bool, error) {
	if tok := strings.TrimSpace(pi.inv.CustomField(s.pay.cfg.CheckoutFieldID)); tok != "" {
		co, err := checkoutByToken(tx, tok)
		if err == nil && (co.status == "pending" || co.status == "expired") {
			return co, true, nil
		} else if err == nil {
			return co, false, nil // already paid, failed: a second payment with the same token grants nothing (review C2)
		}
		if !errors.Is(err, ErrNotFound) {
			return co, false, err
		}
	}
	co, err := scanCheckout(tx.QueryRow(`SELECT `+checkoutCols+` FROM checkouts WHERE provider_invoice_id = ? AND kind = 'upgrade' AND status IN ('pending', 'expired')`, pi.inv.ID))
	if err == nil {
		return co, true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return co, false, err
	}
	if pi.inv.PeriodicInvoice != nil {
		if _, err := subByProviderRef(tx, pi.periodic()); err == nil {
			return co, false, nil // a renewal
		}
	}
	rows, err := tx.Query(`SELECT c.id, o.item_code FROM checkouts c JOIN users u ON u.id = c.user_id
		JOIN plan_offers o ON o.plan_id = c.plan_id AND o.kind = CASE WHEN c.trial = 1 THEN 'trial' ELSE c.period END
		WHERE u.email = ? AND c.kind = 'new' AND c.status IN ('pending', 'expired') ORDER BY c.id DESC LIMIT 5`,
		strings.ToLower(strings.TrimSpace(pi.inv.Customer.Email)))
	if err != nil {
		return co, false, err
	}
	var pick int64
	for rows.Next() {
		var id int64
		var code string
		if err := rows.Scan(&id, &code); err != nil {
			rows.Close()
			return co, false, err
		}
		if pick == 0 && pi.inv.HasItemCode(code) {
			pick = id
		}
	}
	rows.Close()
	if pick == 0 {
		return co, false, nil
	}
	co, err = scanCheckout(tx.QueryRow(`SELECT `+checkoutCols+` FROM checkouts WHERE id = ?`, pick))
	return co, err == nil, err
}

// applyCancelledInvoice fails the pending checkout the cancelled invoice belongs to ("cancelled") and marks its payment
// row failed; anything else (our own cancel of an open renewal invoice) changes nothing.
func (s *Service) applyCancelledInvoice(inv fapi.Invoice) (string, error) {
	now := s.nowMs()
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE checkouts SET status = 'failed', failure = 'Payment not completed', updated_at = ?
		WHERE status = 'pending' AND (provider_invoice_id = ? OR token = ?)`, now, inv.ID, inv.CustomField(s.pay.cfg.CheckoutFieldID))
	if err != nil {
		return "", err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`UPDATE payments SET status = 'failed', updated_at = ? WHERE provider_invoice_id = ? AND status = 'pending'`,
		now, inv.ID); err != nil {
		return "", err
	}
	if err := markCancelled(tx, inv.ID, now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if n == 0 {
		return "ignored", nil
	}
	return "cancelled", nil
}

// markCancelled marks the failed charge of invoice id cancelled (we or FAPI cancelled the invoice): it is no longer
// open (banner, pay link, failed_open, Needs attention; review 2, minor 12).
func markCancelled(q querier, id, now int64) error {
	_, err := q.Exec(`UPDATE payments SET status = 'cancelled', updated_at = ? WHERE provider_invoice_id = ? AND status = 'failed'`, now, id)
	return err
}

// ReturnCheckout is the thank-you page (POST /api/me/checkout/{token}/return {path}): the order is looked up by its
// public path (order-conversion → number → GET /invoices/?number=) and processed like a webhook (Decision 5).
func (s *Service) ReturnCheckout(p Principal, token, path string) (CheckoutView, error) {
	if err := s.requirePayments(false); err != nil {
		return CheckoutView{}, err
	}
	if _, err := s.CheckoutStatus(p, token); err != nil {
		return CheckoutView{}, err
	}
	path = strings.TrimSpace(path)
	if path == "" || len(path) > 200 {
		return CheckoutView{}, &FieldError{Field: "path"}
	}
	outcome, status, ext, perr := s.processPath(path)
	s.recordProviderEvent("return", ext, status, outcome, perr)
	if perr != nil {
		log.Warn().Err(perr).Msg("billing: return page lookup failed; the webhook or the reconcile will catch it")
	}
	return s.CheckoutStatus(p, token)
}

// processPath resolves a thank-you path to an invoice and processes it.
func (s *Service) processPath(path string) (outcome string, status int, ext string, err error) {
	ctx, cancel := fapiCtx()
	defer cancel()
	o, err := s.pay.fapi.OrderByPath(ctx, path)
	if errors.Is(err, fapi.ErrNotFound) {
		return "unknown_order", 200, path, nil
	}
	if err != nil {
		return "", 502, path, providerErr("order by path", err)
	}
	list, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{Number: o.Number.String(), Limit: 5})
	if err != nil {
		return "", 502, path, providerErr("invoice by number", err)
	}
	if len(list) == 0 {
		return "unknown_invoice", 200, path, nil
	}
	id := list[0].ID
	out, err := s.processInvoice(id)
	if err != nil {
		return "", 500, strconv.FormatInt(id, 10), err
	}
	return out, 200, strconv.FormatInt(id, 10), nil
}

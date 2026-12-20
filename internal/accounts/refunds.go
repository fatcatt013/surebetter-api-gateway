package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/fapi"
)

var refundReasons = map[string]string{"customer_request": "Customer request", "duplicate": "Duplicate", "service_issue": "Service issue",
	"other": "Other", "withdrawal": "Withdrawal (14 days)", "unused": "Unused days"}

// RefundInput is POST /api/admin/payments/{id}/refund (#a-refund).
type RefundInput struct {
	Amount          int64  `json:"amount"` // partial; ignored with full
	Full            bool   `json:"full"`   // the rest of the payment
	Reason          string `json:"reason"`
	EndSubscription bool   `json:"end_subscription"`
}

// RefundView is one refund.
type RefundView struct {
	ID           int64  `json:"id"`
	PaymentID    int64  `json:"payment_id"`
	Kind         string `json:"kind"`
	Amount       int64  `json:"amount"`
	Reason       string `json:"reason"`
	Status       string `json:"status"` // requesting, done, failed, unknown
	CreditNoteNo string `json:"credit_note_no"`
	Error        string `json:"error"`
	CreatedAt    int64  `json:"created_at"`
}

func (s *Service) refundView(id int64) (RefundView, error) {
	var r RefundView
	err := s.db.QueryRow(`SELECT id, payment_id, kind, amount, reason, status, credit_note_no, error, created_at FROM refunds WHERE id = ?`, id).
		Scan(&r.ID, &r.PaymentID, &r.Kind, &r.Amount, &r.Reason, &r.Status, &r.CreditNoteNo, &r.Error, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Service) mustRefundView(id int64) RefundView { v, _ := s.refundView(id); return v }

// moneyRefunded is what we know FAPI paid back on payment id: our done refunds that moved money (a credit note made
// in FAPI's admin is a document, it may not have moved any).
func moneyRefunded(q querier, paymentID int64) (int64, error) {
	var n int64
	err := q.QueryRow(`SELECT COALESCE(SUM(amount), 0) FROM refunds WHERE payment_id = ? AND status = 'done' AND kind <> 'fapi'`, paymentID).Scan(&n)
	return n, err
}

// fapiPayment is the FAPI payment of invoice invID (exactly that invoice's, never a guess).
func (s *Service) fapiPayment(ctx context.Context, invID int64) (fapi.Payment, error) {
	inv, err := s.pay.fapi.Invoice(ctx, invID)
	if err != nil {
		return fapi.Payment{}, err
	}
	pays, err := s.pay.fapi.PaymentsForInvoice(ctx, inv.ID, inv.Number)
	if err != nil {
		return fapi.Payment{}, err
	}
	if len(pays) != 1 {
		return fapi.Payment{}, fmt.Errorf("%d FAPI payments for invoice %d", len(pays), invID)
	}
	return pays[0], nil
}

// refund runs one refund (Decision 17): our row first (requesting), then FAPI outside any transaction, then the
// result. One refund of a payment at a time: while another is requesting or unknown a new one is refused
// (ErrRefundInFlight), so an unknown outcome can never become a second refund. FAPI's refunded amount is read before
// the call and compared with what we know and, after the call, with the amount sent:
//   - a gateway refusal (non-empty JSON string in error_info) or a 4xx → failed (ErrProvider);
//   - no answer, 5xx, an error_info of a shape we do not know → unknown, then FAPI is read once more: refunded amount
//     before + amount → done, otherwise it stays unknown (Needs attention) for ResolveRefund.
//
// amount 0 with full = the rest.
func (s *Service) refund(paymentID, amount int64, full bool, reason, kind string, a *Actor) (RefundView, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return RefundView{}, err
	}
	defer tx.Rollback()
	var userID, paid, refunded, invID int64
	var docID sql.NullInt64
	var status string
	err = tx.QueryRow(`SELECT user_id, amount, refunded, provider_invoice_id, provider_document_id, status FROM payments WHERE id = ?`, paymentID).
		Scan(&userID, &paid, &refunded, &invID, &docID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return RefundView{}, ErrNotFound
	} else if err != nil {
		return RefundView{}, err
	}
	if status != "paid" && status != "partially_refunded" {
		return RefundView{}, ErrNotPaid
	}
	var inFlight bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM refunds WHERE payment_id = ? AND status IN ('requesting', 'unknown'))`, paymentID).Scan(&inFlight); err != nil {
		return RefundView{}, err
	}
	if inFlight {
		return RefundView{}, ErrRefundInFlight
	}
	if kind == "withdrawal" || kind == "cancel" { // once per payment (review 2, I8; refunds_once enforces it too)
		var once bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM refunds WHERE payment_id = ? AND kind IN ('withdrawal', 'cancel') AND status <> 'failed')`,
			paymentID).Scan(&once); err != nil {
			return RefundView{}, err
		}
		if once {
			return RefundView{}, ErrAlreadyRefunded
		}
	}
	rest := paid - refunded
	if full {
		amount = rest
	}
	if amount <= 0 || amount > rest {
		return RefundView{}, ErrRefundTooLarge
	}
	if !docID.Valid {
		return RefundView{}, ErrNoTaxDocument
	}
	now := s.nowMs()
	var actorID int64
	if a != nil {
		actorID = a.ID
	}
	res, err := tx.Exec(`INSERT INTO refunds (payment_id, user_id, kind, amount, reason, status, actor_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'requesting', ?, ?, ?)`, paymentID, userID, kind, amount, reason, nullID(actorID), now, now)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return RefundView{}, ErrAlreadyRefunded
	} else if err != nil {
		return RefundView{}, err
	}
	refundID, _ := res.LastInsertId()
	known, err := moneyRefunded(tx, paymentID)
	if err != nil {
		return RefundView{}, err
	}
	if err := tx.Commit(); err != nil {
		return RefundView{}, err
	}
	fail := func(msg string, ret error) (RefundView, error) {
		s.db.Exec(`UPDATE refunds SET status = 'failed', error = ?, updated_at = ? WHERE id = ?`, msg, s.nowMs(), refundID)
		return s.mustRefundView(refundID), ret
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	pay, err := s.fapiPayment(ctx, invID)
	if err != nil {
		return fail(err.Error(), providerErr("find payment", err))
	}
	before := pay.RefundedAmount.Kc()
	if before != known {
		return fail(fmt.Sprintf("FAPI shows %d refunded, we know %d: check FAPI first", before, known),
			providerErr("refunded amount differs", errors.New("see Needs attention")))
	}
	if before+amount > pay.Total.Kc() {
		return fail("more than FAPI's payment", ErrRefundTooLarge)
	}
	out, cerr := s.pay.fapi.Refund(ctx, pay.ID, amount, refundReasons[reason])
	var re *fapi.RefundError
	var he *fapi.HTTPError
	switch {
	case cerr == nil && out.RefundedAmount.Kc() == before+amount:
		// done
	case errors.As(cerr, &re):
		return fail(re.Info, providerErr("refund refused", cerr))
	case errors.As(cerr, &he) && he.Status >= 400 && he.Status < 500:
		return fail(cerr.Error(), providerErr("refund", cerr))
	default:
		log.Error().Err(cerr).Int64("refund", refundID).Msg("billing: refund outcome unknown; reading FAPI")
		s.db.Exec(`UPDATE refunds SET status = 'unknown', error = ?, updated_at = ? WHERE id = ?`, errText(cerr), s.nowMs(), refundID)
		if s.checkRefund(refundID, invID, before, amount, a) {
			return s.refundView(refundID)
		}
		return s.mustRefundView(refundID), nil
	}
	if err := s.settleRefund(refundID, a, ""); err != nil {
		return s.mustRefundView(refundID), err
	}
	s.runCreditNote(refundID) // the credit note, now when FAPI answers
	return s.refundView(refundID)
}

func errText(err error) string {
	if err == nil {
		return "FAPI answered, but its refunded amount did not change as sent"
	}
	if len(err.Error()) > 300 {
		return err.Error()[:300]
	}
	return err.Error()
}

// checkRefund reads FAPI once more: refunded amount before + amount means the refund happened (settled done).
func (s *Service) checkRefund(refundID, invID, before, amount int64, a *Actor) bool {
	ctx, cancel := fapiCtx()
	defer cancel()
	pay, err := s.fapiPayment(ctx, invID)
	if err != nil || pay.RefundedAmount.Kc() != before+amount {
		return false
	}
	if err := s.settleRefund(refundID, a, ""); err != nil {
		log.Error().Err(err).Int64("refund", refundID).Msg("billing: settle checked refund")
		return false
	}
	s.runCreditNote(refundID)
	return true
}

// settleRefund marks refund id done (creditNo: a number FAPI made or staff typed), adds it to the payment, writes the
// event and audit row, and queues the credit note when there is none. Only a requesting or unknown refund can be
// settled, once: a repeat changes nothing (never counted twice).
func (s *Service) settleRefund(id int64, a *Actor, creditNo string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var paymentID, userID, amount int64
	var reason string
	if err := tx.QueryRow(`SELECT payment_id, user_id, amount, reason FROM refunds WHERE id = ?`, id).
		Scan(&paymentID, &userID, &amount, &reason); err != nil {
		return err
	}
	now := s.nowMs()
	res, err := tx.Exec(`UPDATE refunds SET status = 'done', credit_note_no = CASE WHEN ? <> '' THEN ? ELSE credit_note_no END, updated_at = ?
		WHERE id = ? AND status IN ('requesting', 'unknown')`, creditNo, creditNo, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if _, err := tx.Exec(`UPDATE payments SET refunded = refunded + ?, status = CASE WHEN refunded + ? >= amount THEN 'refunded' ELSE 'partially_refunded' END,
		updated_at = ? WHERE id = ?`, amount, amount, now, paymentID); err != nil {
		return err
	}
	var subID sql.NullInt64
	var email string
	if err := tx.QueryRow(`SELECT p.subscription_id, u.email FROM payments p JOIN users u ON u.id = p.user_id WHERE p.id = ?`, paymentID).
		Scan(&subID, &email); err != nil {
		return err
	}
	if subID.Valid {
		if err := s.subscriptionEvent(tx, subID.Int64, userID, "refunded", 0, map[string]any{"amount": amount, "refund": id, "reason": reason}); err != nil {
			return err
		}
	}
	detail := fmt.Sprintf("%s · %s", kc(amount), refundReasons[reason])
	e := AuditEntry{ActorKind: ActorSystem, Action: "payment.refunded", TargetKind: "user", TargetID: userID, TargetLabel: email, Detail: detail}
	if a != nil {
		e = a.entry("payment.refunded", "user", userID, email, detail)
	}
	if err := s.writeAudit(tx, e); err != nil {
		return err
	}
	if creditNo == "" {
		if err := s.queueTask(tx, "credit_note", 0, map[string]any{"refund": id}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RefundPayment is the admin refund (and End subscription now).
func (s *Service) RefundPayment(a Actor, paymentID int64, in RefundInput) (RefundView, error) {
	if err := s.requirePayments(false); err != nil {
		return RefundView{}, err
	}
	if _, ok := refundReasons[in.Reason]; !ok {
		return RefundView{}, &FieldError{Field: "reason"}
	}
	r, err := s.refund(paymentID, in.Amount, in.Full, in.Reason, "staff", &a)
	if err != nil || !in.EndSubscription || r.Status == "failed" {
		return r, err
	}
	var userID int64
	s.db.QueryRow(`SELECT user_id FROM payments WHERE id = ?`, paymentID).Scan(&userID)
	tx, err := s.db.Begin()
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	sub, err := currentPaid(tx, userID)
	if errors.Is(err, ErrNoSubscription) || errors.Is(err, ErrNotPaid) {
		return r, nil
	} else if err != nil {
		return r, err
	}
	if err := s.cancelNow(tx, sub, a.ID, "Refunded · "+refundReasons[in.Reason]); err != nil {
		return r, err
	}
	if err := tx.Commit(); err != nil {
		return r, err
	}
	s.conns.AccessChanged(userID)
	return r, nil
}

// ResolveRefund settles an unknown (or a long-stuck requesting) refund. status "check" reads FAPI's refunded amount:
// our known refunds + this one → done, our known refunds only → failed, anything else stays (a provider error).
// "done" (with the credit note number if FAPI made one) and "failed" are staff's own word after checking FAPI.
func (s *Service) ResolveRefund(a Actor, id int64, status, creditNo string) (RefundView, error) {
	if err := s.requirePayments(false); err != nil { // review 2, minor 7
		return RefundView{}, err
	}
	r, err := s.refundView(id)
	if err != nil {
		return r, err
	}
	stuck := r.Status == "requesting" && s.nowMs()-r.CreatedAt > 120_000
	if r.Status != "unknown" && !stuck {
		return r, ErrNothingPending
	}
	switch status {
	case "check":
		var invID int64
		if err := s.db.QueryRow(`SELECT provider_invoice_id FROM payments WHERE id = ?`, r.PaymentID).Scan(&invID); err != nil {
			return r, err
		}
		known, err := moneyRefunded(s.db, r.PaymentID)
		if err != nil {
			return r, err
		}
		ctx, cancel := fapiCtx()
		pay, err := s.fapiPayment(ctx, invID)
		cancel()
		if err != nil {
			return r, providerErr("check refund", err)
		}
		switch got := pay.RefundedAmount.Kc(); got {
		case known + r.Amount:
			err = s.settleRefund(id, &a, "")
			s.runCreditNote(id)
		case known:
			_, err = s.db.Exec(`UPDATE refunds SET status = 'failed', error = 'FAPI shows it was not refunded', updated_at = ? WHERE id = ?
				AND status IN ('requesting', 'unknown')`, s.nowMs(), id)
			s.logAudit(a.entry("payment.refund_failed", "user", r.PaymentID, "", fmt.Sprintf("refund %d: FAPI shows nothing refunded", id)))
		default:
			return r, providerErr("check refund", fmt.Errorf("FAPI shows %d refunded, expected %d or %d", got, known, known+r.Amount))
		}
		if err != nil {
			return r, err
		}
	case "done":
		if err := s.settleRefund(id, &a, creditNo); err != nil {
			return r, err
		}
	case "failed":
		if _, err := s.db.Exec(`UPDATE refunds SET status = 'failed', updated_at = ? WHERE id = ? AND status IN ('requesting', 'unknown')`, s.nowMs(), id); err != nil {
			return r, err
		}
		s.logAudit(a.entry("payment.refund_failed", "user", r.PaymentID, "", fmt.Sprintf("refund %d marked failed by staff", id)))
	default:
		return r, &FieldError{Field: "status"}
	}
	return s.refundView(id)
}

// runCreditNote runs the queued credit_note task of refund id now (review 2, minor 3: a request never runs the whole
// queue). The claim is the same guarded update as RunTasksOnce's, so the background runner never runs it twice.
func (s *Service) runCreditNote(id int64) {
	if s.pay == nil {
		return
	}
	var t providerTask
	var args string
	err := s.db.QueryRow(`SELECT id, kind, COALESCE(subscription_id, 0), args_json, attempts FROM provider_tasks
		WHERE kind = 'credit_note' AND status = 'queued' AND json_extract(args_json, '$.refund') = ? ORDER BY id LIMIT 1`, id).
		Scan(&t.id, &t.kind, &t.subID, &args, &t.attempts)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Error().Err(err).Int64("refund", id).Msg("billing: find credit note task")
		}
		return
	}
	json.Unmarshal([]byte(args), &t.args)
	if res, err := s.db.Exec(`UPDATE provider_tasks SET status = 'running', updated_at = ? WHERE id = ? AND status = 'queued'`, s.nowMs(), t.id); err != nil {
		log.Error().Err(err).Int64("task", t.id).Msg("billing: claim credit note task")
		return
	} else if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	s.settleTask(t, s.runTask(t))
}

// creditNoteTask creates the credit note of refund id (provider task credit_note). A credit note already on the
// payment's tax document for exactly this amount and not claimed by another refund is adopted instead of made again
// (a retry after a lost answer must not issue two).
func (s *Service) creditNoteTask(id int64) error {
	var amount, docID, invID int64
	var client sql.NullInt64
	var invNo, reason, existing string
	var cnID sql.NullInt64
	if err := s.db.QueryRow(`SELECT r.amount, r.reason, r.credit_note_no, r.provider_credit_note_id, p.provider_document_id, p.provider_invoice_id,
			p.invoice_no, u.provider_client_id FROM refunds r JOIN payments p ON p.id = r.payment_id JOIN users u ON u.id = r.user_id WHERE r.id = ?`, id).
		Scan(&amount, &reason, &existing, &cnID, &docID, &invID, &invNo, &client); err != nil {
		return err
	}
	if existing != "" || cnID.Valid {
		return nil
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	kids, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{Parent: docID})
	if err != nil {
		return err
	}
	for _, k := range kids {
		if !k.CreditNote || -k.Total.Kc() != amount {
			continue
		}
		var claimed bool
		if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM refunds WHERE provider_credit_note_id = ?)`, k.ID).Scan(&claimed); err != nil {
			return err
		}
		if !claimed {
			_, err := s.db.Exec(`UPDATE refunds SET credit_note_no = ?, provider_credit_note_id = ?, updated_at = ? WHERE id = ?`, k.Number, k.ID, s.nowMs(), id)
			return err
		}
	}
	cn, err := s.pay.fapi.CreateCreditNote(ctx, fapi.NewCreditNote{Client: client.Int64, Parent: docID, Reason: refundReasons[reason],
		ItemName: "Dobropis k dokladu " + invNo, Amount: amount})
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE refunds SET credit_note_no = ?, provider_credit_note_id = ?, updated_at = ? WHERE id = ?`, cn.Number, cn.ID, s.nowMs(), id)
	return err
}

// applyProviderCreditNote records a credit note made in FAPI's admin (not by us) as a done refund of kind fapi. A
// credit note we made ourselves (known by id, or the one our pending credit_note task is about to store) is a
// duplicate, never a second refund.
func (s *Service) applyProviderCreditNote(inv fapi.Invoice) (string, error) {
	var known bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM refunds WHERE provider_credit_note_id = ?)`, inv.ID).Scan(&known); err != nil {
		return "", err
	}
	if known || inv.Parent == nil {
		return "duplicate", nil
	}
	var payID, userID, paid, refunded int64
	err := s.db.QueryRow(`SELECT id, user_id, amount, refunded FROM payments WHERE provider_document_id = ? OR provider_invoice_id = ? LIMIT 1`,
		*inv.Parent, *inv.Parent).Scan(&payID, &userID, &paid, &refunded)
	if errors.Is(err, sql.ErrNoRows) {
		return "unmatched", nil
	} else if err != nil {
		return "", err
	}
	amount := -inv.Total.Kc()
	if amount <= 0 {
		return "ignored", nil
	}
	var ours bool // our own credit note whose task has not stored its id yet
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM refunds WHERE payment_id = ? AND kind <> 'fapi' AND status = 'done'
		AND credit_note_no = '' AND provider_credit_note_id IS NULL AND amount = ?)`, payID, amount).Scan(&ours); err != nil {
		return "", err
	}
	if ours {
		return "duplicate", nil
	}
	if amount > paid-refunded {
		log.Warn().Int64("credit_note", inv.ID).Int64("payment", payID).Msg("billing: FAPI credit note exceeds what is left of the payment; not recorded")
		return "over_refund", nil
	}
	now := s.nowMs()
	res, err := s.db.Exec(`INSERT INTO refunds (payment_id, user_id, kind, amount, reason, status, credit_note_no, provider_credit_note_id,
		created_at, updated_at) VALUES (?, ?, 'fapi', ?, 'other', 'requesting', ?, ?, ?, ?)`, payID, userID, amount, inv.Number, inv.ID, now, now)
	if err != nil {
		return "", err
	}
	id, _ := res.LastInsertId()
	return "applied", s.settleRefund(id, nil, inv.Number)
}

func (s *Service) handleRefund(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in RefundInput
	if !decodeJSON(w, r, &in, 1<<10) {
		return
	}
	v, err := s.RefundPayment(ActorOf(r), id, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	code := http.StatusOK
	if v.Status == "unknown" {
		code = http.StatusAccepted
	}
	writeJSON(w, code, v)
}

func (s *Service) handleResolveRefund(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Status       string `json:"status"`
		CreditNoteNo string `json:"credit_note_no"`
	}
	if !decodeJSON(w, r, &in, 1<<10) {
		return
	}
	v, err := s.ResolveRefund(ActorOf(r), id, in.Status, in.CreditNoteNo)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

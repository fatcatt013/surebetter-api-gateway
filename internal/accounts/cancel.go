package accounts

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// cancelReasons are the chips of #c-acc-cancel and the reasons of #a-customer-cancel (Customer request, Payment
// dispute, Terms violation, Other).
var cancelReasons = map[string]bool{"too_expensive": true, "accounts_limited": true, "not_enough_arbs": true,
	"taking_break": true, "other": true, "customer_request": true, "payment_dispute": true, "terms_violation": true}

// CancelInput is POST /api/me/subscription/cancel.
type CancelInput struct {
	Reason  string `json:"reason"`
	Comment string `json:"comment"`
}

// queueStopTasks stops FAPI from charging sub again: suspend the template, cancel its open invoice (FAPI help 115).
func (s *Service) queueStopTasks(q querier, sub subRow, reason string) error {
	pid := sub.periodicID()
	if pid == 0 {
		return nil
	}
	if err := s.queueTask(q, "suspend", sub.id, map[string]any{"periodic": pid}); err != nil {
		return err
	}
	return s.queueTask(q, "cancel_open_invoice", sub.id, map[string]any{"periodic": pid, "reason": reason})
}

// scheduleCancel sets cancel_at = the end of the paid period or trial (tx: the caller's transaction); e is the audit
// entry (actor and target label; the action, target and detail are filled in here).
func (s *Service) scheduleCancel(tx *sql.Tx, sub subRow, reason string, e AuditEntry) (int64, error) {
	if sub.cancelAt.Valid {
		return 0, ErrAlreadyCancelled
	}
	at := sub.end.Int64
	if sub.state == StateTrialing && sub.trialEnd.Valid {
		at = sub.trialEnd.Int64
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET cancel_at = ?, cancel_reason = ?, updated_at = ? WHERE id = ?`, at, reason, s.nowMs(), sub.id); err != nil {
		return 0, err
	}
	if err := s.subscriptionEvent(tx, sub.id, sub.userID, "cancel_scheduled", e.ActorID, map[string]any{"at": at, "reason": reason}); err != nil {
		return 0, err
	}
	if err := s.queueStopTasks(tx, sub, "Subscription cancelled"); err != nil {
		return 0, err
	}
	e.Action, e.TargetKind, e.TargetID = "subscription.cancel_scheduled", "user", sub.userID
	e.Detail = "until " + czDate(at) + " · " + reason
	return at, s.writeAudit(tx, e)
}

// CancelSubscription is the customer's cancel at period end.
func (s *Service) CancelSubscription(p Principal, in CancelInput) (*SubscriptionView, error) {
	if err := s.requirePayments(false); err != nil {
		return nil, err
	}
	in.Comment = strings.TrimSpace(in.Comment)
	if !cancelReasons[in.Reason] {
		return nil, &FieldError{Field: "reason"}
	}
	if len(in.Comment) > 1000 {
		return nil, &FieldError{Field: "comment"}
	}
	reason := in.Reason
	if in.Comment != "" {
		reason += " · " + in.Comment
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	sub, err := currentPaid(tx, p.UserID)
	if err != nil {
		return nil, err
	}
	// The customer's own cancel: no customer actor kind exists, so a system row whose email is the customer's.
	if _, err := s.scheduleCancel(tx, sub, reason, AuditEntry{ActorKind: ActorSystem, ActorEmail: p.Email, TargetLabel: p.Email}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Subscription(p.UserID)
}

// ResumeSubscription clears a scheduled cancel before it took effect and reactivates the FAPI template.
func (s *Service) ResumeSubscription(p Principal) (*SubscriptionView, error) {
	if err := s.requirePayments(false); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	sub, err := currentPaid(tx, p.UserID)
	if err != nil {
		return nil, err
	}
	if !sub.cancelAt.Valid || sub.cancelAt.Int64 <= s.nowMs() {
		return nil, ErrNothingPending
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET cancel_at = NULL, cancel_reason = '', updated_at = ? WHERE id = ?`, s.nowMs(), sub.id); err != nil {
		return nil, err
	}
	if err := s.subscriptionEvent(tx, sub.id, sub.userID, "resumed", 0, nil); err != nil {
		return nil, err
	}
	if pid := sub.periodicID(); pid != 0 {
		if err := s.queueTask(tx, "activate", sub.id, map[string]any{"periodic": pid}); err != nil {
			return nil, err
		}
		// The cancel may have cancelled the already-issued renewal invoice; FAPI issues no other one for this period
		// (review 2, I3). The task asks FAPI and issues it again only then.
		if err := s.queueTask(tx, "create_next_invoice", sub.id, map[string]any{"periodic": pid}); err != nil {
			return nil, err
		}
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorSystem, ActorEmail: p.Email, Action: "subscription.resumed", TargetKind: "user",
		TargetID: p.UserID, TargetLabel: p.Email}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Subscription(p.UserID)
}

// cancelNow ends sub at once (state cancelled) and queues the FAPI stop (admin cancel now, withdrawal, deletion).
func (s *Service) cancelNow(tx *sql.Tx, sub subRow, actorID int64, reason string) error {
	if err := s.endSubscription(tx, sub.id, sub.userID, StateCancelled, actorID, reason); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET cancel_reason = ? WHERE id = ?`, reason, sub.id); err != nil {
		return err
	}
	return s.queueStopTasks(tx, sub, reason)
}

// providerStatus is the FAPI status of sub's periodic invoice, fetched now (a form action is only a hint).
func (s *Service) providerStatus(sub subRow) (string, error) {
	ctx, cancel := fapiCtx()
	defer cancel()
	p, err := s.pay.fapi.PeriodicInvoice(ctx, sub.periodicID())
	if err != nil {
		return "", providerErr("fetch periodic invoice", err)
	}
	return p.Status, nil
}

// applyProviderStop is a stop made on FAPI's side (customer on the order page): cancel at period end, actor webhook.
func (s *Service) applyProviderStop(sub subRow) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var email string
	if err := tx.QueryRow(`SELECT email FROM users WHERE id = ?`, sub.userID).Scan(&email); err != nil {
		return "", err
	}
	if _, err := s.scheduleCancel(tx, sub, "Stopped at FAPI", AuditEntry{ActorKind: ActorWebhook, TargetLabel: email}); errors.Is(err, ErrAlreadyCancelled) {
		return "duplicate", nil
	} else if err != nil {
		return "", err
	}
	return "applied", tx.Commit()
}

// processFormAction handles FAPI form actions (event = stopped, resumed, card_removed, credit_note). id is the
// periodic invoice or an invoice of it (both are accepted). Only fetched data changes anything (Decision 5): a stop
// or resume acts only when FAPI reports the template suspended or active now.
func (s *Service) processFormAction(event string, id int64) (string, error) {
	if event == "credit_note" {
		return s.processInvoice(id)
	}
	sub, err := subByProviderRef(s.db, strconv.FormatInt(id, 10))
	if errors.Is(err, ErrNotFound) {
		ctx, cancel := fapiCtx()
		inv, ferr := s.pay.fapi.Invoice(ctx, id)
		cancel()
		if ferr != nil || inv.PeriodicInvoice == nil {
			return "unmatched", nil
		}
		sub, err = subByProviderRef(s.db, strconv.FormatInt(*inv.PeriodicInvoice, 10))
	}
	if errors.Is(err, ErrNotFound) || (err == nil && sub.endedAt.Valid) {
		return "unmatched", nil
	} else if err != nil {
		return "", err
	}
	switch event {
	case "stopped":
		st, err := s.providerStatus(sub)
		if err != nil {
			return "", err
		}
		if st != "suspended" {
			return "ignored", nil
		}
		return s.applyProviderStop(sub)
	case "card_removed":
		return "noted", s.subscriptionEvent(s.db, sub.id, sub.userID, "card_removed", 0, nil)
	case "resumed":
		var ours bool // our own suspend has not run yet: the template is still active only because of that
		if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM provider_tasks WHERE subscription_id = ? AND kind = 'suspend'
			AND (status = 'queued' OR (status = 'running' AND updated_at > ?)))`, sub.id, s.nowMs()-staleRunning).Scan(&ours); err != nil {
			return "", err
		}
		if ours {
			return "ignored", nil
		}
		st, err := s.providerStatus(sub)
		if err != nil {
			return "", err
		}
		if st != "active" {
			return "ignored", nil
		}
		res, err := s.db.Exec(`UPDATE subscriptions SET cancel_at = NULL, cancel_reason = '', updated_at = ? WHERE id = ? AND cancel_at IS NOT NULL`,
			s.nowMs(), sub.id)
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return "duplicate", nil
		}
		return "applied", s.subscriptionEvent(s.db, sub.id, sub.userID, "resumed", 0, map[string]any{"by": "fapi"})
	}
	return "ignored", nil
}

func (s *Service) handleCancel(w http.ResponseWriter, r *http.Request) {
	var in CancelInput
	if !decodeJSON(w, r, &in, 4<<10) {
		return
	}
	v, err := s.CancelSubscription(principal(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) handleResume(w http.ResponseWriter, r *http.Request) {
	v, err := s.ResumeSubscription(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

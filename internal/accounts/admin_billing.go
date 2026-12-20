package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
)

// AdminCancelInput is POST /api/admin/customers/{id}/cancel.
type AdminCancelInput struct {
	When   string `json:"when"`   // period_end, now
	Refund string `json:"refund"` // none, unused, full (with now only)
	Reason string `json:"reason"`
}

// AdminCancelResult carries the refunds made, if any (Refund: the last one, as before).
type AdminCancelResult struct {
	Subscription *SubscriptionView `json:"subscription"`
	Refund       *RefundView       `json:"refund"`
	Refunds      []RefundView      `json:"refunds"`
}

// cancelPart is one payment of the current period and what a cancel now would refund of it.
type cancelPart struct {
	paymentID    int64
	full, unused int64 // the rest; the unused days' share of it
	done         bool  // it already has its withdrawal or cancel refund: never refunded again
}

// grantedFlags are the payment flags whose payment bought access (the others granted nothing).
const grantedFlags = `('', 'amount_mismatch', 'charged_after_cancel', 'change_not_charged', 'coupon_overused')`

// cancelParts are the payments of sub's current period (review 2, I7): its period payment (the newest first, trial
// or renewal) and the upgrades paid after it, each with the unused share of what it covered (the period from its start,
// a trial from its payment, an upgrade from its payment, to the period end), at most its rest. ErrNotPaid: none.
func (s *Service) cancelParts(q rowsQuerier, sub subRow) ([]cancelPart, error) {
	var periodID, periodAt int64
	err := q.QueryRow(`SELECT id, COALESCE(paid_at, created_at) FROM payments WHERE subscription_id = ? AND kind IN ('first', 'trial', 'renewal')
		AND status IN ('paid', 'partially_refunded', 'refunded') AND flag IN `+grantedFlags+` ORDER BY id DESC LIMIT 1`, sub.id).Scan(&periodID, &periodAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotPaid
	} else if err != nil {
		return nil, err
	}
	rows, err := q.Query(`SELECT p.id, p.kind, p.amount, p.amount - p.refunded, COALESCE(p.paid_at, p.created_at),
			EXISTS (SELECT 1 FROM refunds r WHERE r.payment_id = p.id AND r.kind IN ('withdrawal', 'cancel') AND r.status <> 'failed')
		FROM payments p WHERE p.subscription_id = ? AND (p.id = ? OR (p.id > ? AND p.kind = 'upgrade'))
		AND p.status IN ('paid', 'partially_refunded', 'refunded') AND p.flag IN `+grantedFlags+` ORDER BY p.id`, sub.id, periodID, periodID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now, end := s.nowMs(), sub.end.Int64
	var out []cancelPart
	for rows.Next() {
		var c cancelPart
		var kind string
		var amount, at int64
		if err := rows.Scan(&c.paymentID, &kind, &amount, &c.full, &at, &c.done); err != nil {
			return nil, err
		}
		start := at
		if kind != "upgrade" && kind != "trial" {
			start = periodStartOf(sub)
		}
		c.unused = min(withdrawalRefund(amount, daysBetween(start, now), daysBetween(start, end)), c.full)
		if c.done {
			c.full, c.unused = 0, 0
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AdminCancelQuote is GET /api/admin/customers/{id}/cancel/quote: what a cancel now would refund (full = the rest of
// every payment of the current period, unused = their unused days), exactly as AdminCancel computes it. PaymentID is
// the period's newest payment.
type AdminCancelQuote struct {
	PaymentID    int64   `json:"payment_id"`
	PaymentIDs   []int64 `json:"payment_ids"`
	RefundFull   int64   `json:"refund_full"`
	RefundUnused int64   `json:"refund_unused"`
	Currency     string  `json:"currency"`
}

// AdminCancelQuote quotes a cancel now with a refund of userID's paid subscription.
func (s *Service) AdminCancelQuote(a Actor, userID int64) (AdminCancelQuote, error) {
	out := AdminCancelQuote{Currency: "CZK", PaymentIDs: []int64{}}
	if err := s.requirePayments(false); err != nil {
		return out, err
	}
	if _, err := s.checkTarget(s.db, a, userID, false); err != nil {
		return out, err
	}
	sub, err := currentPaid(s.db, userID)
	if err != nil {
		return out, err
	}
	parts, err := s.cancelParts(s.db, sub)
	if err != nil {
		return out, err
	}
	for _, c := range parts {
		out.PaymentID = c.paymentID
		out.PaymentIDs = append(out.PaymentIDs, c.paymentID)
		out.RefundFull += c.full
		out.RefundUnused += c.unused
	}
	return out, nil
}

// AdminCancel cancels a customer's paid subscription at period end or now (with a refund of the unused days, or of
// everything left, of every payment of the current period: the period payment and its upgrades, review 2 I7). The
// refunds run first and never twice: a cancel retried after a refund went through skips that payment (its cancel
// refund exists) and refunds the rest. A refund needs the payments permission too (review 2, minor 8).
func (s *Service) AdminCancel(a Actor, userID int64, in AdminCancelInput) (AdminCancelResult, error) {
	out := AdminCancelResult{Refunds: []RefundView{}}
	if err := s.requirePayments(false); err != nil {
		return out, err
	}
	if !cancelReasons[in.Reason] {
		return out, &FieldError{Field: "reason"}
	}
	if in.When != "period_end" && in.When != "now" {
		return out, &FieldError{Field: "when"}
	}
	if in.Refund == "" {
		in.Refund = "none"
	}
	if in.Refund != "none" && (in.When != "now" || (in.Refund != "unused" && in.Refund != "full")) {
		return out, &FieldError{Field: "refund"}
	}
	if in.Refund != "none" && !Can(a.Role, PermPayments) {
		return out, ErrForbidden
	}
	if _, err := s.checkTarget(s.db, a, userID, false); err != nil {
		return out, err
	}
	sub, err := currentPaid(s.db, userID)
	if err != nil {
		return out, err
	}
	if in.Refund != "none" {
		parts, err := s.cancelParts(s.db, sub)
		if err != nil {
			return out, err
		}
		for _, c := range parts {
			amount, full, reason := c.full, true, "customer_request"
			if in.Refund == "unused" {
				amount, full, reason = c.unused, false, "unused"
			}
			if c.done || amount <= 0 {
				continue
			}
			r, err := s.refund(c.paymentID, amount, full, reason, "cancel", &a)
			out.Refunds = append(out.Refunds, r)
			out.Refund = &out.Refunds[len(out.Refunds)-1]
			if err != nil {
				return out, err
			}
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	email, err := s.checkTarget(tx, a, userID, false)
	if err != nil {
		return out, err
	}
	if in.When == "now" {
		if err := s.cancelNow(tx, sub, a.ID, in.Reason); err != nil {
			return out, err
		}
		if err := s.writeAudit(tx, a.entry("subscription.cancelled", "user", userID, email, fmt.Sprintf("now · %s · refund %s", in.Reason, in.Refund))); err != nil {
			return out, err
		}
	} else if _, err := s.scheduleCancel(tx, sub, in.Reason, a.entry("", "", 0, email, "")); err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	s.conns.AccessChanged(userID)
	out.Subscription, err = s.Subscription(userID)
	return out, err
}

func (s *Service) handleAdminCancelQuote(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q, err := s.AdminCancelQuote(ActorOf(r), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, q)
}

// ChangePlanPaid changes a paid subscription's plan by staff: now (no charge; the locked price stays, the template
// keeps charging it) or at renewal (pending, the template edited to the new plan's price). A subscription with an
// every-payment coupon is refused at renewal (ErrCouponLocked): its locked price and FAPI's discount line are not
// recomputed here. At renewal on the issued invoice's charge day, when that invoice was edited by us or carries the
// change due at the renewal: ErrRenewalPending (review 4, M4).
func (s *Service) ChangePlanPaid(a Actor, userID, planID int64, when, note string) (*SubscriptionView, error) {
	if when != "now" && when != "renewal" {
		return nil, &FieldError{Field: "when"}
	}
	if err := checkText(&note, 500, "note"); err != nil {
		return nil, err
	}
	// FAPI is asked before the transaction: is the next invoice already issued (review 2 C1; review 4 I1: both timings
	// record what an issued invoice charges)?
	var tm changeTiming
	if cur, err := currentPaid(s.db, userID); err == nil {
		if tm, err = s.timingOf(cur); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	email, err := s.checkTarget(tx, a, userID, false)
	if err != nil {
		return nil, err
	}
	sub, err := currentPaid(tx, userID)
	if err != nil {
		return nil, err
	}
	name, err := grantablePlan(tx, planID)
	if err != nil {
		return nil, err
	}
	if planID == sub.planID {
		return nil, ErrSamePlan
	}
	if when == "renewal" && chargeDayLocked(sub, tm) { // review 4, M4: as the customer's change (review 3, N4 a)
		return nil, ErrRenewalPending
	}
	if err := noteOpenCharge(tx, sub, tm); err != nil { // review 3 N4, review 4 I1: what the issued invoice charges
		return nil, err
	}
	if when == "now" { // an earlier pending change is dropped: "now" is the newer choice (review 2, minor 15)
		if _, err := tx.Exec(`UPDATE subscriptions SET plan_id = ?, pending_plan_id = NULL, pending_period = NULL, pending_price = NULL,
			pending_from = NULL, updated_at = ? WHERE id = ?`, planID, s.nowMs(), sub.id); err != nil {
			return nil, err
		}
		if sub.pendingPlan.Valid || sub.pendingPeriod.Valid {
			cur, err := planName(tx, planID)
			if err != nil {
				return nil, err
			}
			if err := s.queueTemplateEdit(tx, sub, cur, sub.period, sub.price, sub.pendingPeriod.Valid && sub.pendingPeriod.String != sub.period, true); err != nil {
				return nil, err
			}
		}
		if err := s.subscriptionEvent(tx, sub.id, userID, "plan_changed", a.ID, map[string]any{"plan_id": planID, "charge": 0, "note": note}); err != nil {
			return nil, err
		}
	} else {
		if locked, err := everyCoupon(tx, sub); err != nil {
			return nil, err
		} else if locked {
			return nil, ErrCouponLocked
		}
		to, err := scanPlan(tx.QueryRow(planSelect+` WHERE p.id = ?`, planID))
		if err != nil {
			return nil, err
		}
		price := to.PriceMonthly
		if sub.period == PeriodQuarterly {
			if to.PriceQuarterly == nil {
				return nil, ErrNotSellable
			}
			price = *to.PriceQuarterly
		}
		from := renewalBase(sub)
		if tm.deferred {
			from = renewEnd(renewalAnchor(sub), renewalBase(sub), sub.period)
		}
		if _, err := tx.Exec(`UPDATE subscriptions SET pending_plan_id = ?, pending_period = ?, pending_price = ?, pending_from = ?, updated_at = ?
			WHERE id = ?`, planID, sub.period, price, from, s.nowMs(), sub.id); err != nil {
			return nil, err
		}
		if err := s.queueTemplateEdit(tx, sub, name, sub.period, price, false, true); err != nil { // review 3, N4 c
			return nil, err
		}
		if err := s.subscriptionEvent(tx, sub.id, userID, "change_scheduled", a.ID, map[string]any{"plan_id": planID, "price": price, "note": note}); err != nil {
			return nil, err
		}
	}
	if err := s.writeAudit(tx, a.entry("subscription.plan_changed", "user", userID, email, fmt.Sprintf("→ %s · %s · %s", name, when, note))); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.conns.AccessChanged(userID)
	return s.Subscription(userID)
}

func (s *Service) handleAdminCancel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in AdminCancelInput
	if !decodeJSON(w, r, &in, 1<<10) {
		return
	}
	v, err := s.AdminCancel(ActorOf(r), id, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

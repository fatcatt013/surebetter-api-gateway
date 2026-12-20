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

// AdminCancelResult carries the refund made, if any.
type AdminCancelResult struct {
	Subscription *SubscriptionView `json:"subscription"`
	Refund       *RefundView       `json:"refund"`
}

// AdminCancel cancels a customer's paid subscription at period end or now (with a refund of the unused days or all of
// the latest payment's rest). The refund runs first and never twice: a cancel retried after the refund went through
// finds that payment's cancel refund and only ends the subscription.
func (s *Service) AdminCancel(a Actor, userID int64, in AdminCancelInput) (AdminCancelResult, error) {
	var out AdminCancelResult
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
	if _, err := s.checkTarget(s.db, a, userID, false); err != nil {
		return out, err
	}
	sub, err := currentPaid(s.db, userID)
	if err != nil {
		return out, err
	}
	if in.Refund != "none" {
		var payID, paid, rest int64
		var payStatus string
		err := s.db.QueryRow(`SELECT id, amount, amount - refunded, status FROM payments WHERE subscription_id = ? AND status IN ('paid', 'partially_refunded', 'refunded')
			ORDER BY id DESC LIMIT 1`, sub.id).Scan(&payID, &paid, &rest, &payStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return out, ErrNotPaid
		} else if err != nil {
			return out, err
		}
		var done bool
		if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM refunds WHERE payment_id = ? AND kind = 'cancel' AND status IN ('requesting', 'done', 'unknown'))`,
			payID).Scan(&done); err != nil {
			return out, err
		}
		amount, full, reason := rest, true, "customer_request"
		if in.Refund == "unused" {
			start := periodStartOf(sub)
			amount, full, reason = min(withdrawalRefund(paid, daysBetween(start, s.nowMs()), daysBetween(start, sub.end.Int64)), rest), false, "unused"
		}
		if !done && payStatus == "refunded" {
			return out, ErrNotPaid
		}
		if !done && amount > 0 {
			r, err := s.refund(payID, amount, full, reason, "cancel", &a)
			out.Refund = &r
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

// ChangePlanPaid changes a paid subscription's plan by staff: now (no charge; the locked price stays, the template
// keeps charging it) or at renewal (pending, the template edited to the new plan's price). A subscription with an
// every-payment coupon is refused at renewal (ErrCouponLocked): its locked price and FAPI's discount line are not
// recomputed here.
func (s *Service) ChangePlanPaid(a Actor, userID, planID int64, when, note string) (*SubscriptionView, error) {
	if when != "now" && when != "renewal" {
		return nil, &FieldError{Field: "when"}
	}
	if err := checkText(&note, 500, "note"); err != nil {
		return nil, err
	}
	var tm changeTiming
	if when == "renewal" { // FAPI is asked before the transaction: is the next invoice already issued (review 2, C1)?
		if cur, err := currentPaid(s.db, userID); err == nil {
			if tm, err = s.timingOf(cur); err != nil {
				return nil, err
			}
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
		if err := s.queueTemplateEdit(tx, sub, name, sub.period, price, false, tm.editOpen); err != nil {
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

package accounts

import (
	"database/sql"
	"errors"
	"net/http"
)

const withdrawalDays = 14

// WithdrawalView is GET /api/me/subscription/withdrawal (#c-acc-withdraw).
type WithdrawalView struct {
	Eligible  bool   `json:"eligible"`
	Reason    string `json:"reason"` // when not: no_subscription, not_paid, window_over, renewed, not_first, refunded, upgraded
	PaidAt    int64  `json:"paid_at"`
	Paid      int64  `json:"paid"`
	UsedDays  int64  `json:"used_days"`
	TotalDays int64  `json:"total_days"`
	Used      int64  `json:"used"` // Kč for the used days
	Refund    int64  `json:"refund"`
	RefundTo  string `json:"refund_to"`
	RefundBy  int64  `json:"refund_by"`
	Until     int64  `json:"until"` // the last moment to withdraw
	paymentID int64
	started   bool // a withdrawal refund of this payment exists: finish ending access, refund nothing more
	sub       subRow
}

// withdrawal checks Decision 18 for userID.
func (s *Service) withdrawal(q querier, userID int64, email string) (WithdrawalView, error) {
	v := WithdrawalView{RefundTo: "Card"}
	sub, err := currentPaid(q, userID)
	switch {
	case errors.Is(err, ErrNoSubscription):
		v.Reason = "no_subscription"
		return v, nil
	case errors.Is(err, ErrNotPaid):
		v.Reason = "not_paid"
		return v, nil
	case err != nil:
		return v, err
	}
	v.sub = sub
	var renewals int
	if err := q.QueryRow(`SELECT renewals FROM subscriptions WHERE id = ?`, sub.id).Scan(&renewals); err != nil {
		return v, err
	}
	var status string
	err = q.QueryRow(`SELECT id, amount, status, COALESCE(paid_at, created_at) FROM payments WHERE subscription_id = ? AND kind IN ('first', 'trial')
		AND flag = '' ORDER BY id LIMIT 1`, sub.id).Scan(&v.paymentID, &v.Paid, &status, &v.PaidAt)
	if errors.Is(err, sql.ErrNoRows) || !sub.firstPaid.Valid {
		v.Reason = "not_paid"
		return v, nil
	} else if err != nil {
		return v, err
	}
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM refunds WHERE payment_id = ? AND kind = 'withdrawal' AND status IN ('requesting', 'done', 'unknown'))`,
		v.paymentID).Scan(&v.started); err != nil {
		return v, err
	}
	// an unmatched payment stored on the account is no purchase (review 3, minor 4), nor a first payment that granted
	// nothing (offer_mismatch, amount_mismatch, account_deleted; review 4, M6)
	var earlier bool
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM payments p JOIN users u ON u.id = p.user_id
		WHERE p.id <> ? AND p.status NOT IN ('failed', 'cancelled') AND p.flag <> 'unmatched'
		AND NOT (p.kind IN ('first', 'trial') AND p.flag IN ('offer_mismatch', 'amount_mismatch', 'account_deleted')) AND p.created_at < ? AND (u.id = ? OR (u.deleted_at IS NOT NULL AND u.deleted_email = ?)))`,
		v.paymentID, v.PaidAt, userID, email).Scan(&earlier); err != nil {
		return v, err
	}
	var upgraded bool // review 2, I7: the period was paid twice; staff refund it (admin cancel counts every payment)
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM payments WHERE subscription_id = ? AND kind = 'upgrade' AND flag = ''
		AND status IN ('paid', 'partially_refunded', 'refunded'))`, sub.id).Scan(&upgraded); err != nil {
		return v, err
	}
	now := s.nowMs()
	v.Until = trialEnd(v.PaidAt, withdrawalDays)
	end := sub.end.Int64
	v.TotalDays = daysBetween(v.PaidAt, end)
	v.UsedDays = daysBetween(v.PaidAt, now)
	v.Refund = withdrawalRefund(v.Paid, v.UsedDays, v.TotalDays)
	v.Used = v.Paid - v.Refund
	v.RefundBy = now + withdrawalDays*86_400_000
	switch {
	case renewals > 0:
		v.Reason = "renewed"
	case earlier:
		v.Reason = "not_first"
	case upgraded && !v.started:
		v.Reason = "upgraded"
	case status != "paid" && !v.started:
		v.Reason = "refunded"
	case now > v.Until:
		v.Reason = "window_over"
	default:
		v.Eligible = true
	}
	return v, nil
}

// WithdrawalQuote is GET /api/me/subscription/withdrawal.
func (s *Service) WithdrawalQuote(p Principal) (WithdrawalView, error) {
	if err := s.requirePayments(false); err != nil {
		return WithdrawalView{}, err
	}
	return s.withdrawal(s.db, p.UserID, p.Email)
}

// WithdrawResult is POST /api/me/subscription/withdraw.
type WithdrawResult struct {
	WithdrawalView
	RefundResult RefundView `json:"refund_result"`
}

// Withdraw refunds the unused part, ends access now, stops FAPI and mails the confirmation. A refused refund changes
// nothing (ErrProvider); an unknown one still ends access (staff resolve the refund). A withdrawal whose refund was
// made but whose access did not end (a crash between) only finishes ending: nothing is refunded twice.
func (s *Service) Withdraw(p Principal) (WithdrawResult, error) {
	if err := s.requirePayments(false); err != nil {
		return WithdrawResult{}, err
	}
	v, err := s.withdrawal(s.db, p.UserID, p.Email)
	if err != nil {
		return WithdrawResult{}, err
	}
	if !v.Eligible {
		if v.Reason == "upgraded" {
			return WithdrawResult{WithdrawalView: v}, ErrWithdrawAfterUpgrade
		}
		return WithdrawResult{WithdrawalView: v}, ErrNotWithdrawable
	}
	res := WithdrawResult{WithdrawalView: v}
	if v.Refund > 0 && !v.started {
		r, err := s.refund(v.paymentID, v.Refund, false, "withdrawal", "withdrawal", nil)
		res.RefundResult = r
		if err != nil {
			return res, err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	if err := s.cancelNow(tx, v.sub, 0, "Withdrawal"); err != nil {
		return res, err
	}
	if err := s.subscriptionEvent(tx, v.sub.id, p.UserID, "withdrawn", 0, map[string]any{"refund": v.Refund, "used_days": v.UsedDays}); err != nil {
		return res, err
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorSystem, ActorEmail: p.Email, Action: "subscription.withdrawn", TargetKind: "user",
		TargetID: p.UserID, TargetLabel: p.Email, Detail: "refund " + kc(v.Refund)}); err != nil {
		return res, err
	}
	if _, err := s.queueMail(tx, Mail{Kind: MailWithdrawalConfirmed, To: p.Email, UserID: p.UserID,
		Data: map[string]string{"refund": kc(v.Refund), "refund_by": czDate(v.RefundBy)}}); err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	s.conns.AccessChanged(p.UserID)
	s.wakeMailer()
	return res, nil
}

func (s *Service) handleWithdrawalQuote(w http.ResponseWriter, r *http.Request) {
	v, err := s.WithdrawalQuote(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) handleWithdraw(w http.ResponseWriter, r *http.Request) {
	v, err := s.Withdraw(principal(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

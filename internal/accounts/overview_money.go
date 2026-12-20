package accounts

import (
	"database/sql"
	"fmt"
)

// refundStuckAfter is how long a refund may stay requesting before staff are shown it: ResolveRefund accepts a
// requesting refund older than this (the call to FAPI is bounded by a 20 s timeout, so it is not in flight any more).
const refundStuckAfter = 120_000

// attentionPerKind caps the rows of one money kind.
const attentionPerKind = 50

// payFlagLabels name the payment flags in Needs attention details.
var payFlagLabels = map[string]string{"amount_mismatch": "Paid less than due", "offer_mismatch": "Wrong offer paid",
	"paid_after_end": "Paid after the plan ended", "charged_after_cancel": "Charged after cancel",
	"double_purchase": "Second purchase", "unmatched": "Unmatched payment", "change_not_charged": "Plan change not charged",
	"account_deleted": "Paid after the account was deleted", "upgrade_stale": "Upgrade paid after a renewal",
	"coupon_overused": "Coupon over its use limit"}

// moneyAttention is the money rows of Needs attention at now, in this order: the webhooks failing, FAPI tasks past
// their retries, refunds unknown or stuck requesting, payments with an odd-money flag, past due (effective state,
// graceFor), trials ending within 48 h, disabled accounts still charged. The kinds are the strings the app's
// admin-attention.ts reads (offer_mismatch is new: the app falls back to the raw kind).
func (s *Service) moneyAttention(now int64) ([]AttentionRow, error) {
	out := []AttentionRow{}
	if s.pay == nil {
		return out, nil // the provider is off: nothing money-related can need staff
	}
	h, err := s.webhookHealth(s.db)
	if err != nil {
		return nil, err
	}
	if h.Failing {
		r := AttentionRow{Kind: "provider_webhook_failing", At: now,
			Detail: fmt.Sprintf("FAPI webhooks failing · %d failed deliveries", h.Failures)}
		if h.FailingFrom != nil {
			r.At = *h.FailingFrom
		}
		out = append(out, r)
	}
	type spec struct {
		kind  string
		query string
		args  []any
		scan  func(rows *sql.Rows, r *AttentionRow) error
	}
	plain := func(rows *sql.Rows, r *AttentionRow) error {
		return rows.Scan(&r.UserID, &r.Email, &r.Detail, &r.At, &r.PaymentID, &r.RefundID)
	}
	specs := []spec{
		// failed for good, or left running by a crash (review 2, I1; the next pass puts it back)
		// with the number of tasks waiting for it (waitsOn, review 3 N2); staff retry or skip it
		{"provider_task_failed", `SELECT COALESCE(s.user_id, 0), COALESCE(u.email, ''),
				t.kind || ' · ' || CASE t.status WHEN 'running' THEN 'interrupted, running since ' || datetime(t.updated_at / 1000, 'unixepoch') ELSE t.last_error END,
				t.updated_at, t.id, (SELECT COUNT(*) FROM provider_tasks l WHERE l.status = 'queued' AND ` + waitsOn("l", "t") + `)
			FROM provider_tasks t LEFT JOIN subscriptions s ON s.id = t.subscription_id LEFT JOIN users u ON u.id = s.user_id
			WHERE t.status = 'failed' OR (t.status = 'running' AND t.updated_at <= ?) ORDER BY t.id DESC LIMIT ?`,
			[]any{now - staleRunning, attentionPerKind}, func(rows *sql.Rows, r *AttentionRow) error {
				if err := rows.Scan(&r.UserID, &r.Email, &r.Detail, &r.At, &r.TaskID, &r.Waiting); err != nil {
					return err
				}
				if r.Waiting > 0 {
					r.Detail += fmt.Sprintf(" · %d waiting", r.Waiting)
				}
				return nil
			}},
		{"refund_unknown", `SELECT u.id, u.email, 'Refund ' || r.amount || ' Kč · ' ||
				CASE r.status WHEN 'unknown' THEN 'outcome unknown' ELSE 'stuck requesting' END || ' · check FAPI', r.created_at, r.payment_id, r.id
			FROM refunds r JOIN users u ON u.id = r.user_id
			WHERE r.status = 'unknown' OR (r.status = 'requesting' AND r.created_at <= ?) ORDER BY r.id DESC LIMIT ?`,
			[]any{now - refundStuckAfter, attentionPerKind}, plain},
		// a payment flagged as odd money leaves the list when a refund that moved money is done on it, or staff resolve
		// the flag (review 3, minor 1)
		{"flagged", `SELECT u.id, u.email, p.flag, p.amount, p.invoice_no, COALESCE(p.paid_at, p.created_at), p.id, p.provider_invoice_id,
				p.flag = 'unmatched' AND p.provider_periodic_id IS NOT NULL
			FROM payments p JOIN users u ON u.id = p.user_id WHERE p.flag <> '' AND p.flag_resolved_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM refunds r WHERE r.payment_id = p.id AND r.status = 'done' AND r.kind <> 'fapi')
			ORDER BY p.id DESC LIMIT ?`, []any{attentionPerKind}, func(rows *sql.Rows, r *AttentionRow) error {
			var amount int64
			var invoice string
			if err := rows.Scan(&r.UserID, &r.Email, &r.Kind, &amount, &invoice, &r.At, &r.PaymentID, &r.ProviderInvoiceID, &r.Recurring); err != nil {
				return err
			}
			r.Detail = fmt.Sprintf("%s · %s", payFlagLabels[r.Kind], kc(amount))
			if invoice != "" {
				r.Detail += " · " + invoice
			}
			if r.Recurring {
				r.Detail += " · recurring, FAPI stopped"
			}
			return nil
		}},
		// paid FAPI invoices of no account (review 2, I5); staff resolve them
		{"unmatched", `SELECT email, amount, invoice_no, created_at, provider_invoice_id, id, provider_periodic_id IS NOT NULL FROM unmatched_payments
			WHERE resolved_at IS NULL ORDER BY id DESC LIMIT ?`, []any{attentionPerKind}, func(rows *sql.Rows, r *AttentionRow) error {
			var amount int64
			var invoice string
			if err := rows.Scan(&r.Email, &amount, &invoice, &r.At, &r.ProviderInvoiceID, &r.UnmatchedID, &r.Recurring); err != nil {
				return err
			}
			r.Detail = fmt.Sprintf("%s · %s · FAPI invoice %d", payFlagLabels["unmatched"], kc(amount), r.ProviderInvoiceID)
			if invoice != "" {
				r.Detail += " · " + invoice
			}
			if r.Recurring {
				r.Detail += " · recurring, FAPI stopped"
			}
			return nil
		}},
		{"trial_ending", `SELECT u.id, u.email, pl.name || ' · trial ends', s.trial_end, 0, 0 FROM subscriptions s
			JOIN users u ON u.id = s.user_id JOIN plans pl ON pl.id = s.plan_id
			WHERE s.ended_at IS NULL AND s.state = 'trialing' AND s.cancel_at IS NULL AND s.trial_end <= ? AND u.deleted_at IS NULL
			ORDER BY s.trial_end LIMIT ?`, []any{now + attentionWindow.Milliseconds(), attentionPerKind}, plain},
		{"disabled_paying", `SELECT u.id, u.email, pl.name || ' · disabled, still charged', u.disabled_at, 0, 0 FROM users u
			JOIN subscriptions s ON s.user_id = u.id AND s.ended_at IS NULL JOIN plans pl ON pl.id = s.plan_id
			WHERE u.disabled_at IS NOT NULL AND u.deleted_at IS NULL AND s.provider_ref <> '' AND s.cancel_at IS NULL LIMIT ?`,
			[]any{attentionPerKind}, plain},
	}
	for _, sp := range specs {
		rows, err := s.db.Query(sp.query, sp.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r := AttentionRow{Kind: sp.kind}
			if err := sp.scan(rows, &r); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, r)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	past, err := s.pastDueAttention(now)
	if err != nil {
		return nil, err
	}
	// past due sits after the flags and before the trials: keep the documented order
	ordered := make([]AttentionRow, 0, len(out)+len(past))
	inserted := false
	for _, r := range out {
		if !inserted && (r.Kind == "trial_ending" || r.Kind == "disabled_paying") {
			ordered, inserted = append(ordered, past...), true
		}
		ordered = append(ordered, r)
	}
	if !inserted {
		ordered = append(ordered, past...)
	}
	return ordered, nil
}

// pastDueAttention lists current subscriptions whose EFFECTIVE state is past due (graceFor), with their newest open
// failed invoice: the plan, the attempt n of 5 and the bank's reason.
func (s *Service) pastDueAttention(now int64) ([]AttentionRow, error) {
	g, err := s.grace(s.db)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT u.id, u.email, COALESCE(pl.name, ''), p.retries, p.failure, COALESCE(p.last_failed_at, p.updated_at), p.id,
			s.id, s.state, s.current_period_end, s.cancel_at
		FROM payments p JOIN subscriptions s ON s.id = p.subscription_id JOIN users u ON u.id = p.user_id LEFT JOIN plans pl ON pl.id = s.plan_id
		WHERE p.status = 'failed' AND s.ended_at IS NULL ORDER BY p.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AttentionRow{}
	seen := map[int64]bool{}
	for rows.Next() {
		var r AttentionRow
		var plan, failure, state string
		var retries int
		var subID int64
		var end, cancelAt sql.NullInt64
		if err := rows.Scan(&r.UserID, &r.Email, &plan, &retries, &failure, &r.At, &r.PaymentID, &subID, &state, &end, &cancelAt); err != nil {
			return nil, err
		}
		if seen[subID] || effectiveState(state, end, cancelAt, now, g) != StatePastDue {
			continue
		}
		seen[subID] = true
		r.Kind, r.Detail = "past_due", fmt.Sprintf("%s · %d of %d attempts · %s", plan, retries, maxRetries, failure)
		if len(out) < attentionPerKind {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

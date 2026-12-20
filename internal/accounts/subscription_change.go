package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// ChangeInput is POST /api/me/subscription/change/quote and /change.
type ChangeInput struct {
	Plan   string `json:"plan"`
	Period string `json:"period"`
}

// ChangeQuote is what #c-acc-change prints.
type ChangeQuote struct {
	Kind      string `json:"kind"` // upgrade, downgrade, period
	When      string `json:"when"` // now, renewal, conversion (a trial)
	FromPlan  string `json:"from_plan"`
	ToPlan    string `json:"to_plan"`
	NewPart   int64  `json:"new_part"`
	Credit    int64  `json:"credit"`
	DueNow    int64  `json:"due_now"`
	Then      int64  `json:"then"`
	ThenFrom  int64  `json:"then_from"`
	Period    string `json:"period"`
	DaysLeft  int64  `json:"days_left"`
	DaysTotal int64  `json:"days_total"`
	// EffectiveAt is when the new plan and price start (now for an upgrade now; the renewal it waits for otherwise).
	// Deferred: the next invoice is already issued and cannot be edited safely, so the change waits one renewal more
	// (review 2, C1); ThenFrom = EffectiveAt.
	EffectiveAt int64 `json:"effective_at"`
	Deferred    bool  `json:"deferred"`
	toPlanID    int64
	sub         subRow
}

// ChangeResult is POST /api/me/subscription/change: an upgrade answers the checkout to pay (its pay_url), a free
// switch or a scheduled change none.
type ChangeResult struct {
	ChangeQuote
	Checkout *CheckoutView `json:"checkout"`
}

// itemName is the FAPI template line for a plan and period ("Pro · měsíčně").
func itemName(plan, period string) string {
	if period == PeriodQuarterly {
		return plan + " · čtvrtletně"
	}
	return plan + " · měsíčně"
}

func fapiPeriod(period string) string {
	if period == PeriodQuarterly {
		return "3 months"
	}
	return "1 months"
}

// periodStartOf is the start (midnight of its Prague day) of the period that ends at sub.end, derived from the
// anchor like renewEnd so a 28 Feb end of a 31 Jan anchored subscription starts on 31 Jan, not 28 Jan.
func periodStartOf(sub subRow) int64 {
	anchor := sub.firstPaid.Int64
	if sub.trialEnd.Valid {
		anchor = sub.trialEnd.Int64
	}
	end := sub.end.Int64
	if anchor == 0 || anchor > end {
		anchor = end
	}
	a, p := pragueDate(anchor), pragueDate(end)
	m := (p.Year()-a.Year())*12 + int(p.Month()) - int(a.Month()) - periodMonths(sub.period)
	if m < 0 {
		m = 0
	}
	d := addMonths(a, m)
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, prague).UnixMilli()
}

// everyCoupon: the subscription carries an every-payment coupon (its locked price and FAPI's template discount line
// are not ours to recompute: staff change that plan).
func everyCoupon(q querier, sub subRow) (bool, error) {
	if !sub.couponID.Valid {
		return false, nil
	}
	var d string
	if err := q.QueryRow(`SELECT duration FROM coupons WHERE id = ?`, sub.couponID.Int64).Scan(&d); err != nil {
		return false, err
	}
	return d == "every", nil
}

// changeTiming is how a change made now reaches FAPI (Decision 14, review 2 C1, review 3 N3/N4). FAPI issues the next
// invoice 7 days before the period ends: once it is issued, a template edit no longer changes it.
type changeTiming struct {
	issued   bool    // an unpaid next invoice is issued
	editOpen bool    // issued and its charge is at least 2 Prague days away: a scheduled change edits it too
	deferred bool    // issued and closer than that: a scheduled change waits one renewal more
	editable bool    // issued and charged on a known day after today: an edit queued now still counts (H73)
	openIDs  []int64 // the issued invoices
}

// openEditable: every issued invoice is charged on a known day at least days Prague days after now (an edit made
// before about 08:00 on the charge day counts, H73; the 2-day margin of a scheduled change covers the task queue's
// backoff).
func openEditable(open []fapi.Invoice, now int64, days int) bool {
	limit := pragueDate(now).AddDate(0, 0, days).Format("2006-01-02")
	for _, inv := range open {
		if inv.AutomaticChargeDate == nil || len(*inv.AutomaticChargeDate) < 10 || (*inv.AutomaticChargeDate)[:10] < limit {
			return false
		}
	}
	return true
}

// timingOf asks FAPI whether sub's next invoice is already issued (outside every transaction). No provider or no
// periodic invoice: nothing to ask.
func (s *Service) timingOf(sub subRow) (changeTiming, error) {
	var t changeTiming
	pid := sub.periodicID()
	if s.pay == nil || pid == 0 {
		return t, nil
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	open, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Status: "issued", Limit: 5})
	if err != nil {
		return t, providerErr("open invoice", err)
	}
	if len(open) == 0 {
		return t, nil
	}
	t.issued = true
	for _, inv := range open {
		t.openIDs = append(t.openIDs, inv.ID)
	}
	t.editable = openEditable(open, s.nowMs(), 1)
	if openEditable(open, s.nowMs(), 2) {
		t.editOpen = true
	} else {
		t.deferred = true
	}
	return t, nil
}

// renewalBase is the end the next renewal extends (a trial's end on conversion).
func renewalBase(sub subRow) int64 {
	if sub.state == StateTrialing && sub.trialEnd.Valid {
		return sub.trialEnd.Int64
	}
	return sub.end.Int64
}

// renewalAnchor is the first period start renewals are anchored to (review I3).
func renewalAnchor(sub subRow) int64 {
	anchor := sub.firstPaid.Int64
	if sub.trialEnd.Valid {
		anchor = sub.trialEnd.Int64
	}
	if anchor == 0 {
		anchor = renewalBase(sub)
	}
	return anchor
}

// pendingDeferred: sub's pending change waits for a later renewal than the next one.
func pendingDeferred(sub subRow) bool {
	return sub.pendingFrom.Valid && sub.pendingFrom.Int64 > renewalBase(sub)+12*3_600_000
}

// charge is a plan, period and price an invoice charges.
type charge struct {
	planID int64
	period string
	price  int64
}

// renewalWant is what sub's next renewal should charge by our row: the pending change when it is due at that renewal,
// else the current plan (wantedCharge(forOpen) without the database).
func renewalWant(sub subRow) charge {
	c := charge{sub.planID, sub.period, sub.price}
	if (sub.pendingPlan.Valid || sub.pendingPeriod.Valid) && !pendingDeferred(sub) {
		if sub.pendingPlan.Valid {
			c.planID = sub.pendingPlan.Int64
		}
		if sub.pendingPeriod.Valid {
			c.period = sub.pendingPeriod.String
		}
		if sub.pendingPrice.Valid {
			c.price = sub.pendingPrice.Int64
		}
	}
	return c
}

// pendingDue: sub has a pending change due at the next renewal.
func pendingDue(sub subRow) bool {
	return (sub.pendingPlan.Valid || sub.pendingPeriod.Valid) && !pendingDeferred(sub)
}

// noteOpenCharge records, before a change of ours moves what sub's next renewal should charge, what the invoice FAPI
// already issued charges (open_inv_*, review 3 N4): the renewal of that invoice grants that when it was not edited in
// time. tm is the FAPI timing asked before the transaction (review 4, I1): the record is written only when an invoice is
// issued, tied to its id; a record of an issued invoice already there (an edit FAPI confirmed, or an earlier note) is
// kept. Nothing issued: no record (FAPI issues the next invoice from the edited template), and a record without an
// invoice id is cleared (it describes no invoice).
func noteOpenCharge(tx querier, sub subRow, tm changeTiming) error {
	if sub.periodicID() == 0 || sub.price == 0 || sub.period == "" {
		return nil
	}
	if !tm.issued || len(tm.openIDs) == 0 {
		if sub.openPrice.Valid && !sub.openID.Valid {
			_, err := tx.Exec(`UPDATE subscriptions SET open_inv_plan_id = NULL, open_inv_period = NULL, open_inv_price = NULL, open_inv_id = NULL
				WHERE id = ?`, sub.id)
			return err
		}
		return nil
	}
	if sub.openPrice.Valid && sub.openID.Valid {
		for _, id := range tm.openIDs {
			if id == sub.openID.Int64 {
				return nil
			}
		}
	}
	c := renewalWant(sub)
	_, err := tx.Exec(`UPDATE subscriptions SET open_inv_plan_id = ?, open_inv_period = ?, open_inv_price = ?, open_inv_id = ? WHERE id = ?`,
		c.planID, c.period, c.price, tm.openIDs[0], sub.id)
	return err
}

// chargeDayLocked (review 3, N4 a): the issued next invoice can no longer be edited (its charge day) and a Keep plan or
// another change would leave it charging something else than what the renewal should grant: we edited that invoice, or
// it carries the pending change due at that renewal. Answered with renewal_pending: try again after the renewal.
func chargeDayLocked(sub subRow, tm changeTiming) bool {
	if !tm.issued || tm.editable {
		return false
	}
	if pendingDue(sub) {
		return true
	}
	for _, id := range tm.openIDs {
		if sub.openID.Valid && sub.openID.Int64 == id {
			return true
		}
	}
	return false
}

// changeQuote prices in against p's current paid subscription (q: connection or transaction); tm is the FAPI timing
// of a scheduled change (zero = the next invoice is not issued yet).
func (s *Service) changeQuote(q querier, p Principal, in ChangeInput, tm changeTiming) (ChangeQuote, error) {
	var out ChangeQuote
	if in.Period != PeriodMonthly && in.Period != PeriodQuarterly {
		return out, &FieldError{Field: "period"}
	}
	sub, err := currentPaid(q, p.UserID)
	if err != nil {
		return out, err
	}
	if sub.state == StatePastDue {
		return out, ErrPastDue
	}
	if locked, err := everyCoupon(q, sub); err != nil {
		return out, err
	} else if locked {
		return out, ErrCouponLocked
	}
	to, err := scanPlan(q.QueryRow(planSelect+` WHERE p.slug = ? AND p.archived_at IS NULL AND p.visibility <> 'invite_only'`, in.Plan))
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	} else if err != nil {
		return out, err
	}
	if to.ID == sub.planID && in.Period == sub.period {
		return out, ErrSamePlan
	}
	newPrice := to.PriceMonthly
	if in.Period == PeriodQuarterly {
		if to.PriceQuarterly == nil {
			return out, ErrNotSellable
		}
		newPrice = *to.PriceQuarterly
	}
	if _, err := s.offerFor(q, to.ID, in.Period); err != nil { // a plan with no mapped FAPI offer is not sellable
		return out, err
	}
	from, err := planName(q, sub.planID)
	if err != nil {
		return out, err
	}
	out = ChangeQuote{FromPlan: from, ToPlan: to.Name, Then: newPrice, Period: in.Period, toPlanID: to.ID, sub: sub}
	end := sub.end.Int64
	out.ThenFrom = renewalBase(sub)
	scheduled := func() (ChangeQuote, error) {
		if chargeDayLocked(sub, tm) {
			return out, ErrRenewalPending
		}
		if tm.deferred {
			out.When, out.Deferred = "renewal", true
			out.ThenFrom = renewEnd(renewalAnchor(sub), renewalBase(sub), sub.period)
		}
		out.EffectiveAt = out.ThenFrom
		return out, nil
	}
	switch {
	case sub.state == StateTrialing:
		out.Kind, out.When = "upgrade", "conversion"
		if newPrice < sub.price {
			out.Kind = "downgrade"
		}
		return scheduled()
	case in.Period != sub.period:
		out.Kind, out.When = "period", "renewal"
		return scheduled()
	case newPrice <= sub.price:
		out.Kind, out.When = "downgrade", "renewal"
		return scheduled()
	}
	if tm.issued && !tm.editable { // review 3, N3: the renewal invoice charges the old price whatever we do now
		return out, ErrRenewalPending
	}
	out.ThenFrom, out.EffectiveAt = end, s.nowMs()
	out.DaysLeft, out.DaysTotal = daysBetween(s.nowMs(), end), daysBetween(periodStartOf(sub), end)
	pr := proration(sub.price, newPrice, out.DaysLeft, out.DaysTotal)
	out.Kind, out.When, out.NewPart, out.Credit, out.DueNow = "upgrade", "now", pr.NewPart, pr.Credit, max(pr.Due, 0)
	return out, nil
}

// ChangeQuote is POST /api/me/subscription/change/quote.
func (s *Service) ChangeQuote(p Principal, in ChangeInput) (ChangeQuote, error) {
	if err := s.requirePayments(false); err != nil {
		return ChangeQuote{}, err
	}
	tm, err := s.quoteTiming(p, in)
	if err != nil {
		return ChangeQuote{}, err
	}
	return s.changeQuote(s.db, p, in, tm)
}

// quoteTiming asks FAPI about the next invoice: a scheduled change may be deferred, and an upgrade now is refused while
// the issued renewal invoice can no longer be edited (review 3, N3).
func (s *Service) quoteTiming(p Principal, in ChangeInput) (changeTiming, error) {
	pre, err := s.changeQuote(s.db, p, in, changeTiming{})
	if err != nil {
		return changeTiming{}, err
	}
	return s.timingOf(pre.sub)
}

// queueTemplateEdit edits sub's FAPI template (name, price and item code, the period when it differs) by tasks; the
// tasks read what to write from the subscription row when they run (review 2, I2), the args are for the log. openToo:
// the already-issued unpaid next invoice is edited as well (update_open_invoice: it writes what the row wants for that
// renewal, so it also reverts an earlier edit; nothing when no invoice is issued or it is charged today). A
// subscription with no periodic invoice has no template.
func (s *Service) queueTemplateEdit(tx querier, sub subRow, plan, period string, price int64, periodChanged, openToo bool) error {
	pid := sub.periodicID()
	if pid == 0 {
		return nil
	}
	if err := s.queueTask(tx, "update_template", sub.id, map[string]any{"periodic": pid, "name": itemName(plan, period), "price": price}); err != nil {
		return err
	}
	if periodChanged {
		if err := s.queueTask(tx, "set_period", sub.id, map[string]any{"periodic": pid, "period": fapiPeriod(period)}); err != nil {
			return err
		}
	}
	if openToo {
		return s.queueTask(tx, "update_open_invoice", sub.id, map[string]any{"periodic": pid})
	}
	return nil
}

// ChangeSubscription applies a change (Decisions 13, 14): an upgrade now creates a FAPI invoice for the difference
// and answers its checkout (the switch happens when it is paid, applyUpgradePaid); a difference below minCharge
// switches at once; anything else is scheduled for the renewal (the template edited by tasks now).
func (s *Service) ChangeSubscription(p Principal, in ChangeInput) (ChangeResult, error) {
	if err := s.requirePayments(true); err != nil {
		return ChangeResult{}, err
	}
	tm, err := s.quoteTiming(p, in) // FAPI is asked before the transaction (Decision 7)
	if err != nil {
		return ChangeResult{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return ChangeResult{}, err
	}
	defer tx.Rollback()
	q, err := s.changeQuote(tx, p, in, tm)
	if err != nil {
		return ChangeResult{}, err
	}
	res := ChangeResult{ChangeQuote: q}
	now := s.nowMs()
	switch {
	case q.When == "now" && q.DueNow >= minCharge:
		var client sql.NullInt64
		if err := tx.QueryRow(`SELECT provider_client_id FROM users WHERE id = ?`, p.UserID).Scan(&client); err != nil {
			return res, err
		}
		if !client.Valid {
			return res, ErrNotPaid
		}
		// An older unpaid upgrade invoice of this account is cancelled: only one can be paid.
		rows, err := tx.Query(`SELECT id, provider_invoice_id FROM checkouts WHERE user_id = ? AND kind = 'upgrade' AND status = 'pending'`, p.UserID)
		if err != nil {
			return res, err
		}
		type old struct{ id, inv int64 }
		var olds []old
		for rows.Next() {
			var o old
			var inv sql.NullInt64
			if err := rows.Scan(&o.id, &inv); err != nil {
				rows.Close()
				return res, err
			}
			o.inv = inv.Int64
			olds = append(olds, o)
		}
		rows.Close()
		for _, o := range olds {
			if _, err := tx.Exec(`UPDATE checkouts SET status = 'expired', updated_at = ? WHERE id = ?`, now, o.id); err != nil {
				return res, err
			}
			if o.inv != 0 {
				if err := s.queueTask(tx, "cancel_invoice", 0, map[string]any{"invoice": o.inv, "reason": "Replaced by a newer upgrade"}); err != nil {
					return res, err
				}
			}
		}
		token := newCheckoutToken()
		ins, err := tx.Exec(`INSERT INTO checkouts (token, user_id, kind, plan_id, period, amount_due, then_amount, subscription_id, period_end,
				status, created_at, updated_at) VALUES (?, ?, 'upgrade', ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
			token, p.UserID, q.toPlanID, q.Period, q.DueNow, q.Then, q.sub.id, q.sub.end, now, now)
		if err != nil {
			return res, err
		}
		coID, _ := ins.LastInsertId()
		if err := tx.Commit(); err != nil {
			return res, err
		}
		ctx, cancel := fapiCtx() // the FAPI call runs outside the transaction (Decision 7)
		defer cancel()
		inv, err := s.pay.fapi.CreateInvoice(ctx, fapi.NewInvoice{Client: client.Int64, Amount: q.DueNow,
			ItemName: fmt.Sprintf("%s · změna tarifu (%d dní)", q.ToPlan, q.DaysLeft)})
		if err != nil {
			s.db.Exec(`UPDATE checkouts SET status = 'failed', failure = 'Invoice not created', updated_at = ? WHERE id = ?`, s.nowMs(), coID)
			return res, providerErr("create upgrade invoice", err)
		}
		payURL := ""
		if inv.Path != nil && *inv.Path != "" {
			payURL = s.orderPage(*inv.Path)
		}
		if _, err := s.db.Exec(`UPDATE checkouts SET provider_invoice_id = ?, provider_path = ?, pay_url = ?, updated_at = ? WHERE id = ?`,
			inv.ID, derefStr(inv.Path), payURL, s.nowMs(), coID); err != nil {
			return res, err
		}
		v, err := s.CheckoutStatus(p, token)
		res.Checkout = &v
		return res, err
	case q.When == "now": // below the gateway minimum: switch without a charge
		if err := noteOpenCharge(tx, q.sub, tm); err != nil {
			return res, err
		}
		if _, err := tx.Exec(`UPDATE subscriptions SET plan_id = ?, price = ?, updated_at = ? WHERE id = ?`, q.toPlanID, q.Then, now, q.sub.id); err != nil {
			return res, err
		}
		if err := s.subscriptionEvent(tx, q.sub.id, p.UserID, "plan_changed", 0, map[string]any{"plan_id": q.toPlanID, "price": q.Then, "charge": 0}); err != nil {
			return res, err
		}
		if err := s.queueTemplateEdit(tx, q.sub, q.ToPlan, q.Period, q.Then, false, true); err != nil {
			return res, err
		}
		if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorSystem, ActorEmail: p.Email, Action: "subscription.plan_changed", TargetKind: "user",
			TargetID: p.UserID, TargetLabel: p.Email, Detail: fmt.Sprintf("→ %s · now · no charge", q.ToPlan)}); err != nil {
			return res, err
		}
		if err := tx.Commit(); err != nil {
			return res, err
		}
		s.conns.AccessChanged(p.UserID)
		return res, nil
	}
	if err := noteOpenCharge(tx, q.sub, tm); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET pending_plan_id = ?, pending_period = ?, pending_price = ?, pending_from = ?, updated_at = ?
		WHERE id = ?`, q.toPlanID, q.Period, q.Then, q.ThenFrom, now, q.sub.id); err != nil {
		return res, err
	}
	if err := s.subscriptionEvent(tx, q.sub.id, p.UserID, "change_scheduled", 0, map[string]any{"plan_id": q.toPlanID,
		"period": q.Period, "price": q.Then, "from": q.ThenFrom, "deferred": q.Deferred}); err != nil {
		return res, err
	}
	// The issued invoice is always edited to what the row wants for its renewal (review 3, N4 c): the change when it is
	// due then, else the current plan (a deferred change reverts an earlier edit). Its charge day is refused above.
	if err := s.queueTemplateEdit(tx, q.sub, q.ToPlan, q.Period, q.Then, q.Period != q.sub.period, true); err != nil {
		return res, err
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorSystem, ActorEmail: p.Email, Action: "subscription.change_scheduled", TargetKind: "user",
		TargetID: p.UserID, TargetLabel: p.Email, Detail: fmt.Sprintf("→ %s · %s · from %s", q.ToPlan, q.Period, czDate(q.ThenFrom))}); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// CancelPendingChange is DELETE /api/me/subscription/change ("Keep {plan}"): the pending change is dropped and the
// template reverted.
func (s *Service) CancelPendingChange(p Principal) error {
	if err := s.requirePayments(false); err != nil {
		return err
	}
	var tm changeTiming // FAPI is asked before the transaction: may the issued invoice still be edited (review 3, N4)?
	if pre, err := currentPaid(s.db, p.UserID); err == nil {
		if tm, err = s.timingOf(pre); err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	sub, err := currentPaid(tx, p.UserID)
	if errors.Is(err, ErrNoSubscription) || errors.Is(err, ErrNotPaid) {
		return ErrNothingPending
	} else if err != nil {
		return err
	}
	if !sub.pendingPlan.Valid && !sub.pendingPeriod.Valid {
		return ErrNothingPending
	}
	if chargeDayLocked(sub, tm) {
		return ErrRenewalPending
	}
	if err := noteOpenCharge(tx, sub, tm); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET pending_plan_id = NULL, pending_period = NULL, pending_price = NULL, pending_from = NULL,
		updated_at = ? WHERE id = ?`, s.nowMs(), sub.id); err != nil {
		return err
	}
	name, err := planName(tx, sub.planID)
	if err != nil {
		return err
	}
	if err := s.subscriptionEvent(tx, sub.id, p.UserID, "change_cancelled", 0, nil); err != nil {
		return err
	}
	if err := s.queueTemplateEdit(tx, sub, name, sub.period, sub.price, sub.pendingPeriod.Valid && sub.pendingPeriod.String != sub.period, true); err != nil {
		return err
	}
	return tx.Commit()
}

// applyUpgradePaid switches the subscription of paid upgrade checkout co (from processInvoice). Only what was bought
// is granted: the invoice must be the one we created for this checkout (matchCheckout), cover the amount due, belong
// to the checkout's own subscription, and the subscription must not already be on that plan and period. Otherwise
// the payment is recorded flagged, the checkout fails and nothing changes.
func (s *Service) applyUpgradePaid(tx *sql.Tx, pi paidInvoice, co checkoutRow) (string, int64, error) {
	now := s.nowMs()
	coID := sql.NullInt64{Int64: co.id, Valid: true}
	sub, err := scanSub(tx.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE id = ?`, co.subID.Int64))
	if err != nil {
		return "", 0, err
	}
	subID := sql.NullInt64{Int64: sub.id, Valid: true}
	email, deleted, err := userDeleted(tx, co.userID)
	if err != nil {
		return "", 0, err
	}
	flag, why := "", ""
	switch {
	case deleted:
		flag, why = "account_deleted", "Account deleted"
	case sub.userID != co.userID:
		flag, why = "offer_mismatch", "Payment does not match the order"
	case sub.endedAt.Valid:
		flag, why = "paid_after_end", "Subscription ended"
	case co.periodEnd.Valid && sub.end.Int64 != co.periodEnd.Int64: // review 2, I9: staff decide
		flag, why = "upgrade_stale", "Plan renewed before the upgrade was paid"
	case pi.amount() < co.amountDue-1:
		flag, why = "amount_mismatch", "Payment does not match the order"
	case sub.planID == co.planID && sub.period == co.period:
		flag, why = "double_purchase", "Already on this plan"
	}
	if flag != "" {
		if _, err := tx.Exec(`UPDATE checkouts SET status = 'failed', failure = ?, updated_at = ? WHERE id = ?`, why, now, co.id); err != nil {
			return "", 0, err
		}
		if _, err := s.insertPayment(tx, co.userID, subID, coID, "upgrade", co.planID, co.period, pi, flag); err != nil {
			return "", 0, err
		}
		if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorWebhook, Action: "payment.flagged", TargetKind: "user", TargetID: co.userID,
			TargetLabel: email, Detail: fmt.Sprintf("upgrade · %s · %s: nothing granted", kc(pi.amount()), flag)}); err != nil {
			return "", 0, err
		}
		// Our upgrade invoices are one-off; a periodic form order paid into the checkout grants nothing either, so its
		// periodic invoice is stopped (review 4, I3 b), never the subscription's own.
		if pi.inv.PeriodicInvoice != nil && *pi.inv.PeriodicInvoice != sub.periodicID() {
			if err := s.stopPeriodic(tx, pi.inv.PeriodicInvoice, "Payment does not match the order"); err != nil {
				return "", 0, err
			}
		}
		return "flagged", 0, nil
	}
	if _, err := tx.Exec(`UPDATE checkouts SET status = 'paid', updated_at = ? WHERE id = ?`, now, co.id); err != nil {
		return "", 0, err
	}
	if err := noteOpenCharge(tx, sub, pi.upTiming); err != nil { // an issued invoice not edited in time still charges the old plan
		return "", 0, err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET plan_id = ?, price = ?, pending_plan_id = NULL, pending_period = NULL, pending_price = NULL,
		pending_from = NULL, updated_at = ? WHERE id = ?`, co.planID, co.then, now, sub.id); err != nil {
		return "", 0, err
	}
	if err := s.subscriptionEvent(tx, sub.id, co.userID, "plan_changed", 0, map[string]any{"plan_id": co.planID, "price": co.then,
		"charge": pi.amount(), "invoice": pi.inv.ID}); err != nil {
		return "", 0, err
	}
	if _, err := s.insertPayment(tx, co.userID, subID, coID, "upgrade", co.planID, co.period, pi, ""); err != nil {
		return "", 0, err
	}
	name, err := planName(tx, co.planID)
	if err != nil {
		return "", 0, err
	}
	if err := s.queueTemplateEdit(tx, sub, name, co.period, co.then, sub.period != co.period, true); err != nil {
		return "", 0, err
	}
	if err := s.writeAudit(tx, AuditEntry{ActorKind: ActorWebhook, Action: "subscription.upgraded", TargetKind: "user", TargetID: co.userID,
		TargetLabel: email, Detail: fmt.Sprintf("→ %s · %s now · then %s", name, kc(pi.amount()), kc(co.then))}); err != nil {
		return "", 0, err
	}
	return "applied", co.userID, s.mailPaid(tx, co.userID, email, name, pi)
}

func (s *Service) handleChangeQuote(w http.ResponseWriter, r *http.Request) {
	var in ChangeInput
	if !decodeJSON(w, r, &in, 1<<10) {
		return
	}
	q, err := s.ChangeQuote(principal(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *Service) handleChange(w http.ResponseWriter, r *http.Request) {
	var in ChangeInput
	if !decodeJSON(w, r, &in, 1<<10) {
		return
	}
	res, err := s.ChangeSubscription(principal(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Service) handleCancelChange(w http.ResponseWriter, r *http.Request) {
	if err := s.CancelPendingChange(principal(r)); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// taskBackoff is the wait after each failed attempt; one more failure after the last → failed (Needs attention).
var taskBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// taskPassBudget is how long one runner pass may hold taskMu (wall time, review 4 M3); a pass also ends after a failed
// task. The rest runs in the next pass.
var taskPassBudget = 2 * time.Minute

// queueTask adds a FAPI write to run after the caller's transaction commits (q is that transaction). subID 0 = none.
// Kinds and args: suspend / activate {periodic}; cancel_invoice {invoice, reason}; cancel_open_invoice {periodic,
// reason}; update_template {periodic, name, price}; set_period {periodic, period}; update_open_invoice {periodic};
// create_next_invoice {periodic};
// delete_discount_item {periodic}; delete_discount_code {provider_id}. A task with a subscription reads what to write
// from that row when it runs (wantedCharge), so an older task never undoes a newer choice.
func (s *Service) queueTask(q querier, kind string, subID int64, args map[string]any) error {
	b, err := json.Marshal(args)
	if err != nil {
		return err
	}
	now := s.nowMs()
	_, err = q.Exec(`INSERT INTO provider_tasks (kind, subscription_id, args_json, status, next_attempt_at, created_at, updated_at)
		VALUES (?, ?, ?, 'queued', ?, ?, ?)`, kind, nullID(subID), string(b), now, now, now)
	return err
}

type providerTask struct {
	id       int64
	kind     string
	subID    int64 // 0 = none
	args     map[string]any
	attempts int
}

func argInt(a map[string]any, k string) int64 {
	switch v := a[k].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

func argStr(a map[string]any, k string) string { v, _ := a[k].(string); return v }

// staleRunning is how long a task may stay running before it counts as interrupted (a crash between the claim and
// the settle; a FAPI call is bounded by a 20 s timeout).
const staleRunning = 120_000

// requeueStale puts tasks a crash left running back in the queue (review 2, I1); the attempt counts.
func (s *Service) requeueStale() {
	now := s.nowMs()
	if _, err := s.db.Exec(`UPDATE provider_tasks SET status = 'queued', attempts = attempts + 1, last_error = 'interrupted (left running)',
		next_attempt_at = ?, updated_at = ? WHERE status = 'running' AND updated_at <= ?`, now, now, now-staleRunning); err != nil {
		log.Error().Err(err).Msg("billing: requeue stale tasks")
	}
}

// templateKinds are the tasks that edit what FAPI will charge: the template's line and period, the issued invoice's
// line, the first-payment discount line.
const templateKinds = `'update_template', 'set_period', 'update_open_invoice', 'delete_discount_item'`

// waitsOn is the SQL condition "task later must wait for task earlier" (two aliases of provider_tasks). The ordering
// rule (review 3, N2): only tasks of the same subscription are ordered, and only
//   - a template edit (templateKinds) waits for an earlier template edit: they write the same lines, so they land in
//     the order they were queued;
//   - create_next_invoice waits for an earlier activate, update_template and set_period: the invoice a resume asks for
//     is issued from an active template that already carries the wanted plan.
//
// suspend, activate and cancel_open_invoice never wait: they read the wanted state from our row when they run
// (wantedCharge), so their order does not matter, and a refused edit must never keep FAPI charging after a cancel.
// Tasks without a subscription (cancel_invoice, credit_note, delete_discount_code) never wait either. "Earlier" =
// a lower id that is not settled: queued, running or failed (done and skipped no longer hold anything).
func waitsOn(later, earlier string) string {
	return `(` + later + `.subscription_id IS NOT NULL AND ` + earlier + `.subscription_id = ` + later + `.subscription_id
	AND ` + earlier + `.id < ` + later + `.id AND ` + earlier + `.status IN ('queued', 'running', 'failed') AND (
		(` + later + `.kind IN (` + templateKinds + `) AND ` + earlier + `.kind IN (` + templateKinds + `))
		OR (` + later + `.kind = 'create_next_invoice' AND ` + earlier + `.kind IN ('activate', 'update_template', 'set_period'))))`
}

// waitsSQL is true for task t while an earlier task it must wait for is not settled. It is part of the SELECT (review
// 3, N1): LIMIT counts only runnable tasks, so blocked ones never fill a batch; and part of the claim.
var waitsSQL = `EXISTS (SELECT 1 FROM provider_tasks e WHERE ` + waitsOn("t", "e") + `)`

// RunTasksOnce runs the due tasks (batches of at most 20, again while a batch ran something and fewer than 100 ran, so
// a task that waited for one of the batch runs in the same pass; the pass ends after a failed task or taskPassBudget)
// and answers how many ran. Payments off: nothing runs
// (tasks wait). The order of a subscription's tasks is waitsOn's (review 2 I2, review 3 N2): a failed task holds the
// tasks that wait for it until staff retry or skip it.
func (s *Service) RunTasksOnce() int {
	if s.pay == nil {
		return 0
	}
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	s.requeueStale()
	deadline := time.Now().Add(taskPassBudget)
	ran := 0
	for ran < 100 { // a pass is bounded; the rest runs in the next one
		n, ok := s.runTaskBatch(deadline)
		ran += n
		if !ok || n == 0 {
			break
		}
	}
	return ran
}

// runTaskBatch runs up to 20 runnable due tasks, stops first (they never wait, and a pass that ends at a failed edit
// must not leave FAPI charging after a cancel); ok false = the pass ends (the database failed, a task failed, or the
// pass is past deadline: review 4 M3, taskMu is not held through every task's FAPI timeout).
func (s *Service) runTaskBatch(deadline time.Time) (int, bool) {
	rows, err := s.db.Query(`SELECT id, kind, COALESCE(subscription_id, 0), args_json, attempts FROM provider_tasks t WHERE status = 'queued'
		AND next_attempt_at <= ? AND NOT `+waitsSQL+` ORDER BY kind IN ('suspend', 'cancel_open_invoice') DESC, next_attempt_at, id LIMIT 20`, s.nowMs())
	if err != nil {
		log.Error().Err(err).Msg("billing: read tasks")
		return 0, false
	}
	var due []providerTask
	for rows.Next() {
		var t providerTask
		var args string
		if err := rows.Scan(&t.id, &t.kind, &t.subID, &args, &t.attempts); err != nil {
			rows.Close()
			log.Error().Err(err).Msg("billing: scan task")
			return 0, false
		}
		json.Unmarshal([]byte(args), &t.args)
		due = append(due, t)
	}
	rows.Close()
	ran := 0
	for _, t := range due {
		if res, err := s.db.Exec(`UPDATE provider_tasks AS t SET status = 'running', updated_at = ? WHERE id = ? AND status = 'queued'
			AND NOT `+waitsSQL, s.nowMs(), t.id); err != nil {
			log.Error().Err(err).Int64("task", t.id).Msg("billing: claim task")
			continue
		} else if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		ran++
		runErr := s.runTask(t)
		s.settleTask(t, runErr)
		if runErr != nil || !time.Now().Before(deadline) {
			return ran, false
		}
	}
	return ran, true
}

// nudgeTasks asks RunBilling for a pass now (non-blocking; a pass already asked for is enough).
func (s *Service) nudgeTasks() {
	select {
	case s.taskNudge <- struct{}{}:
	default:
	}
}

// settleTask records a task's attempt: done, queued again after its backoff, or failed.
func (s *Service) settleTask(t providerTask, runErr error) {
	now := s.nowMs()
	var err error
	switch {
	case runErr == nil:
		_, err = s.db.Exec(`UPDATE provider_tasks SET status = 'done', attempts = attempts + 1, last_error = '', updated_at = ? WHERE id = ?`, now, t.id)
	case t.attempts < len(taskBackoff):
		_, err = s.db.Exec(`UPDATE provider_tasks SET status = 'queued', attempts = attempts + 1, last_error = ?, next_attempt_at = ?,
			updated_at = ? WHERE id = ?`, runErr.Error(), now+taskBackoff[t.attempts].Milliseconds(), now, t.id)
	default:
		log.Error().Err(runErr).Int64("task", t.id).Str("kind", t.kind).Msg("billing: FAPI task failed for good")
		_, err = s.db.Exec(`UPDATE provider_tasks SET status = 'failed', attempts = attempts + 1, last_error = ?, updated_at = ? WHERE id = ?`,
			runErr.Error(), now, t.id)
	}
	if err != nil {
		log.Error().Err(err).Int64("task", t.id).Msg("billing: settle task")
	}
}

// runTask performs one FAPI write (never inside a transaction).
func (s *Service) runTask(t providerTask) error {
	ctx, cancel := fapiCtx()
	defer cancel()
	f := s.pay.fapi
	pid := argInt(t.args, "periodic")
	switch t.kind {
	case "suspend", "activate", "cancel_open_invoice", "create_next_invoice":
		if t.subID != 0 { // the state our row wants now (review 2, I2): a stale task is a no-op
			w, err := s.wantedCharge(t.subID, false)
			if err != nil {
				return err
			}
			wantStopped := t.kind == "suspend" || t.kind == "cancel_open_invoice"
			if w.periodicID != 0 && w.stopped != wantStopped {
				return nil
			}
		} else if t.kind == "suspend" || t.kind == "cancel_open_invoice" {
			// a periodic invoice no subscription held when queued (review 4, M2): one that holds it now and wants it
			// running wins
			if want, err := s.stopWanted(0, pid); err != nil {
				return err
			} else if !want {
				return nil
			}
		}
	}
	switch t.kind {
	case "suspend":
		_, err := f.SetPeriodicStatus(ctx, pid, "suspended")
		return err
	case "activate":
		_, err := f.SetPeriodicStatus(ctx, pid, "active")
		return err
	case "cancel_invoice":
		if err := f.CancelInvoice(ctx, argInt(t.args, "invoice"), argStr(t.args, "reason")); err != nil {
			return err
		}
		return markCancelled(s.db, argInt(t.args, "invoice"), s.nowMs())
	case "cancel_open_invoice":
		open, err := f.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Status: "issued"})
		if err != nil {
			return err
		}
		for _, inv := range open {
			if err := f.CancelInvoice(ctx, inv.ID, argStr(t.args, "reason")); err != nil {
				return err
			}
			if err := markCancelled(s.db, inv.ID, s.nowMs()); err != nil {
				return err
			}
		}
		return nil
	case "update_template":
		name, price, code := argStr(t.args, "name"), argInt(t.args, "price"), ""
		if t.subID != 0 {
			w, err := s.wantedCharge(t.subID, false)
			if err != nil || !w.ok {
				return err
			}
			name, price, code = w.name, w.price, w.code
		}
		item, err := templateItem(ctx, f, pid, false)
		if err != nil {
			return err
		}
		return f.UpdateItem(ctx, item.ID, name, price, code)
	case "set_period":
		period := argStr(t.args, "period")
		if t.subID != 0 {
			w, err := s.wantedCharge(t.subID, false)
			if err != nil || !w.ok {
				return err
			}
			period = fapiPeriod(w.period)
		}
		return f.SetPeriodicPeriod(ctx, pid, period)
	case "update_open_invoice":
		return s.updateOpenInvoice(ctx, t.subID, pid)
	case "create_next_invoice":
		return reissueCancelled(ctx, f, pid)
	case "delete_discount_item":
		item, err := templateItem(ctx, f, pid, true)
		if errors.Is(err, errNoItem) {
			return nil
		}
		if err != nil {
			return err
		}
		return f.DeleteItem(ctx, item.ID)
	case "delete_discount_code":
		return f.DeleteDiscountCode(ctx, argInt(t.args, "provider_id"))
	case "credit_note":
		return s.creditNoteTask(argInt(t.args, "refund"))
	}
	return fmt.Errorf("unknown task kind %q", t.kind)
}

var errNoItem = errors.New("no such item on the template")

// wanted is what a subscription's FAPI documents should charge, read from our row when a task runs (review 2, I2).
type wanted struct {
	ok           bool // the subscription is open (an ended one has nothing to edit)
	name, code   string
	period       string
	price        int64
	planID       int64
	stopped      bool // the template should be suspended (a cancel is scheduled, or the subscription ended)
	pendingDue   bool // the pending change is due at the next renewal (not deferred)
	hasPending   bool
	periodicID   int64
	subscription subRow
}

// wantedCharge reads subscription id: the template carries the pending change (else the current plan); an already
// issued next invoice (forOpen) carries it only when it is due at the next renewal.
func (s *Service) wantedCharge(id int64, forOpen bool) (wanted, error) {
	var w wanted
	sub, err := scanSub(s.db.QueryRow(`SELECT `+subCols+` FROM subscriptions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return w, nil
	} else if err != nil {
		return w, err
	}
	w.subscription, w.periodicID = sub, sub.periodicID()
	w.stopped = sub.endedAt.Valid || sub.cancelAt.Valid
	w.hasPending = sub.pendingPlan.Valid || sub.pendingPeriod.Valid
	w.pendingDue = w.hasPending && !pendingDeferred(sub)
	if sub.endedAt.Valid || sub.price == 0 || sub.period == "" {
		return w, nil
	}
	w.ok, w.planID, w.period, w.price = true, sub.planID, sub.period, sub.price
	if w.hasPending && (!forOpen || w.pendingDue) {
		if sub.pendingPlan.Valid {
			w.planID = sub.pendingPlan.Int64
		}
		if sub.pendingPeriod.Valid {
			w.period = sub.pendingPeriod.String
		}
		if sub.pendingPrice.Valid {
			w.price = sub.pendingPrice.Int64
		}
	}
	plan, err := planName(s.db, w.planID)
	if err != nil {
		return w, err
	}
	w.name = itemName(plan, w.period)
	if o, err := s.offerFor(s.db, w.planID, w.period); err == nil {
		w.code = o.ItemCode
	} else if !errors.Is(err, ErrNotSellable) {
		return w, err
	}
	return w, nil
}

// updateOpenInvoice edits the plan line of periodic pid's issued, unpaid invoices to what subscription subID wants
// (Decision 14). An invoice charged today or earlier (Prague) is left alone: an edit after about 08:00 on the charge
// day does not count (H73), and the renewal proves by the paid amount whether a change was charged (review 2, C1).
// After FAPI's ok the subscription records what was written (open_inv_*, review 3 N4): the renewal of that invoice
// grants exactly that.
func (s *Service) updateOpenInvoice(ctx context.Context, subID, pid int64) error {
	w, err := s.wantedCharge(subID, true)
	if err != nil || !w.ok {
		return err
	}
	f := s.pay.fapi
	open, err := f.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Status: "issued", Limit: 5})
	if err != nil {
		return err
	}
	today := pragueDate(s.nowMs()).Format("2006-01-02")
	for _, inv := range open {
		if inv.AutomaticChargeDate != nil && len(*inv.AutomaticChargeDate) >= 10 && (*inv.AutomaticChargeDate)[:10] <= today {
			continue
		}
		for _, it := range inv.Items {
			if it.Type == "discount" || it.Price < 0 {
				continue
			}
			if err := f.UpdateItem(ctx, it.ID, w.name, w.price, w.code); err != nil {
				return err
			}
			if _, err := s.db.Exec(`UPDATE subscriptions SET open_inv_plan_id = ?, open_inv_period = ?, open_inv_price = ?, open_inv_id = ?
				WHERE id = ?`, w.planID, w.period, w.price, inv.ID, subID); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// templateItem is periodic pid's template line: the plan line (discount false: the first line that is not a
// discount) or the discount line.
func templateItem(ctx context.Context, f billingProvider, pid int64, discount bool) (fapi.Item, error) {
	p, err := f.PeriodicInvoice(ctx, pid)
	if err != nil {
		return fapi.Item{}, err
	}
	tmpl, err := f.Invoice(ctx, p.Invoice)
	if err != nil {
		return fapi.Item{}, err
	}
	for _, it := range tmpl.Items {
		if isDiscount := it.Type == "discount" || it.Price < 0; isDiscount == discount {
			return it, nil
		}
	}
	return fapi.Item{}, errNoItem
}

// reissueCancelled issues periodic pid's next invoice again when its newest invoice is a cancelled, unpaid one and none
// is open (a resume after our cancel of the issued renewal invoice, review 2, I3). FAPI moves the new invoice's charge
// date by the days between (fapi-capability-check.md, CP-4 risks).
func reissueCancelled(ctx context.Context, f billingProvider, pid int64) error {
	list, err := f.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Limit: 10})
	if err != nil {
		return err
	}
	for _, inv := range list { // newest first
		if inv.CreditNote {
			continue
		}
		if !inv.Cancelled || inv.Paid {
			return nil // open or paid: nothing was lost
		}
		_, err := f.CreateNextInvoice(ctx, pid)
		return err
	}
	return nil
}

// RunBilling runs due provider tasks every `every` and the reconcile every reconcileEvery, until ctx ends.
func (s *Service) RunBilling(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	var last time.Time
	for {
		s.RunTasksOnce()
		if now := s.now(); now.Sub(last) >= reconcileEvery {
			last = now
			s.ReconcileOnce()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.taskNudge:
		}
	}
}

// RetryProviderTask is POST /api/admin/provider-tasks/{id}/retry: a failed task is queued again with fresh attempts
// (ErrNotFound: no failed task with that id). Tasks read the wanted state from our row, so a retry never undoes a newer
// choice.
func (s *Service) RetryProviderTask(a Actor, id int64) error {
	if err := s.requirePayments(false); err != nil {
		return err
	}
	var kind string
	if err := s.db.QueryRow(`SELECT kind FROM provider_tasks WHERE id = ? AND status = 'failed'`, id).Scan(&kind); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	now := s.nowMs()
	if _, err := s.db.Exec(`UPDATE provider_tasks SET status = 'queued', attempts = 0, next_attempt_at = ?, updated_at = ? WHERE id = ? AND status = 'failed'`,
		now, now, id); err != nil {
		return err
	}
	s.logAudit(a.entry("payments.task_retried", "provider_task", id, kind, ""))
	s.nudgeTasks()
	return nil
}

func (s *Service) handleRetryProviderTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.RetryProviderTask(ActorOf(r), id); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// stopWanted: our records want periodic pid stopped: subscription subID wants it stopped (an ended subscription or a
// cancel scheduled), or, subID 0 (a periodic invoice we never granted: an account deleted, a payment that matches no
// subscription), no subscription that holds pid now wants it running.
func (s *Service) stopWanted(subID, pid int64) (bool, error) {
	if subID == 0 {
		holder, err := subByProviderRef(s.db, strconv.FormatInt(pid, 10))
		if errors.Is(err, ErrNotFound) {
			return true, nil
		} else if err != nil {
			return false, err
		}
		subID = holder.id
	}
	w, err := s.wantedCharge(subID, false)
	if err != nil {
		return false, err
	}
	return w.stopped || w.periodicID == 0, nil
}

// providerStopped: FAPI reports periodic pid suspended and no issued, unpaid invoice of it (or does not know it).
func (s *Service) providerStopped(pid int64) (bool, error) {
	ctx, cancel := fapiCtx()
	defer cancel()
	p, err := s.pay.fapi.PeriodicInvoice(ctx, pid)
	if errors.Is(err, fapi.ErrNotFound) {
		return true, nil
	} else if err != nil {
		return false, providerErr("periodic invoice", err)
	}
	if p.Status != "suspended" {
		return false, nil
	}
	open, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Status: "issued", Limit: 1})
	if err != nil {
		return false, providerErr("open invoice", err)
	}
	return len(open) == 0, nil
}

// SkipProviderTask is POST /api/admin/provider-tasks/{id}/skip: staff settle a failed task by hand (or decide it is not
// needed); it becomes skipped (final), no longer holds the tasks waiting for it and leaves Needs attention
// (ErrNotFound: no failed task with that id). A suspend or cancel of the open invoice is refused with
// ErrStopStillNeeded while our records want the periodic invoice stopped, unless FAPI reports it suspended with no open
// invoice (review 4, I2): staff stop it in FAPI first.
func (s *Service) SkipProviderTask(a Actor, id int64) error {
	if err := s.requirePayments(false); err != nil {
		return err
	}
	var kind, args string
	var subID int64
	if err := s.db.QueryRow(`SELECT kind, COALESCE(subscription_id, 0), args_json FROM provider_tasks WHERE id = ? AND status = 'failed'`, id).
		Scan(&kind, &subID, &args); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if kind == "suspend" || kind == "cancel_open_invoice" { // review 4, I2: never skip a stop FAPI still needs
		var a map[string]any
		json.Unmarshal([]byte(args), &a)
		pid := argInt(a, "periodic")
		if want, err := s.stopWanted(subID, pid); err != nil {
			return err
		} else if want {
			if stopped, err := s.providerStopped(pid); err != nil {
				return err
			} else if !stopped {
				return ErrStopStillNeeded
			}
		}
	}
	if res, err := s.db.Exec(`UPDATE provider_tasks SET status = 'skipped', updated_at = ? WHERE id = ? AND status = 'failed'`, s.nowMs(), id); err != nil {
		return err
	} else if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.logAudit(a.entry("payments.task_skipped", "provider_task", id, kind, ""))
	s.nudgeTasks()
	return nil
}

func (s *Service) handleSkipProviderTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.SkipProviderTask(ActorOf(r), id); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

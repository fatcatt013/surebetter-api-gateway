package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// taskBackoff is the wait after each failed attempt; one more failure after the last → failed (Needs attention).
var taskBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// queueTask adds a FAPI write to run after the caller's transaction commits (q is that transaction). subID 0 = none.
// Kinds and args: suspend / activate {periodic}; cancel_invoice {invoice, reason}; cancel_open_invoice {periodic,
// reason}; update_template {periodic, name, price}; set_period {periodic, period}; delete_discount_item {periodic};
// delete_discount_code {provider_id}.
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

// RunTasksOnce runs the due tasks (at most 20) and answers how many ran. Payments off: nothing runs (tasks wait).
func (s *Service) RunTasksOnce() int {
	if s.pay == nil {
		return 0
	}
	rows, err := s.db.Query(`SELECT id, kind, args_json, attempts FROM provider_tasks WHERE status = 'queued' AND next_attempt_at <= ?
		ORDER BY next_attempt_at, id LIMIT 20`, s.nowMs())
	if err != nil {
		log.Error().Err(err).Msg("billing: read tasks")
		return 0
	}
	var due []providerTask
	for rows.Next() {
		var t providerTask
		var args string
		if err := rows.Scan(&t.id, &t.kind, &args, &t.attempts); err != nil {
			rows.Close()
			log.Error().Err(err).Msg("billing: scan task")
			return 0
		}
		json.Unmarshal([]byte(args), &t.args)
		due = append(due, t)
	}
	rows.Close()
	for _, t := range due {
		if res, err := s.db.Exec(`UPDATE provider_tasks SET status = 'running', updated_at = ? WHERE id = ? AND status = 'queued'`,
			s.nowMs(), t.id); err != nil {
			log.Error().Err(err).Int64("task", t.id).Msg("billing: claim task")
			continue
		} else if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		runErr := s.runTask(t)
		s.settleTask(t, runErr)
	}
	return len(due)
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
	case "suspend":
		_, err := f.SetPeriodicStatus(ctx, pid, "suspended")
		return err
	case "activate":
		_, err := f.SetPeriodicStatus(ctx, pid, "active")
		return err
	case "cancel_invoice":
		return f.CancelInvoice(ctx, argInt(t.args, "invoice"), argStr(t.args, "reason"))
	case "cancel_open_invoice":
		open, err := f.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Status: "issued"})
		if err != nil {
			return err
		}
		for _, inv := range open {
			if err := f.CancelInvoice(ctx, inv.ID, argStr(t.args, "reason")); err != nil {
				return err
			}
		}
		return nil
	case "update_template":
		item, err := templateItem(ctx, f, pid, false)
		if err != nil {
			return err
		}
		return f.UpdateItem(ctx, item.ID, argStr(t.args, "name"), argInt(t.args, "price"))
	case "set_period":
		return f.SetPeriodicPeriod(ctx, pid, argStr(t.args, "period"))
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
		}
	}
}

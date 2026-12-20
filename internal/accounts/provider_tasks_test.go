package accounts

import (
	"context"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi/fake"
)

// fakeSubscription makes a paid FAPI order for email on form path and returns its periodic invoice id.
func (e *billingEnv) fakeSubscription(t *testing.T, email, path string) int64 {
	t.Helper()
	res, err := e.fake.CreateOrder(path, fake.OrderInput{Email: email})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	inv, err := e.s.pay.fapi.Invoice(ctx, res.InvoiceID)
	if err != nil || inv.PeriodicInvoice == nil {
		t.Fatalf("fake order: %+v, %v", inv, err)
	}
	return *inv.PeriodicInvoice
}

func (e *billingEnv) periodicStatus(t *testing.T, id int64) string {
	t.Helper()
	p, err := e.s.pay.fapi.PeriodicInvoice(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.Status
}

func TestTasks_SuspendRunsAndIsDone(t *testing.T) {
	e := newBillingEnv(t)
	pid := e.fakeSubscription(t, "t1@example.com", "pro-monthly")
	e.s.db.Exec(`DELETE FROM provider_tasks`) // the unmatched order's own stop tasks (review 3, N5)
	if err := e.s.queueTask(e.s.db, "suspend", 0, map[string]any{"periodic": pid}); err != nil {
		t.Fatal(err)
	}
	if n := e.s.RunTasksOnce(); n != 1 {
		t.Fatalf("ran %d tasks, want 1", n)
	}
	if st := e.periodicStatus(t, pid); st != "suspended" {
		t.Fatalf("periodic status %q, want suspended", st)
	}
	var status string
	e.s.db.QueryRow(`SELECT status FROM provider_tasks`).Scan(&status)
	if status != "done" {
		t.Fatalf("task status %q", status)
	}
	if n := e.s.RunTasksOnce(); n != 0 {
		t.Fatalf("a done task ran again (%d)", n)
	}
}

func TestTasks_BackoffThenFailed(t *testing.T) {
	e := newBillingEnv(t)
	if err := e.s.queueTask(e.s.db, "suspend", 0, map[string]any{"periodic": 999999}); err != nil {
		t.Fatal(err)
	}
	for i, wait := range taskBackoff {
		if n := e.s.RunTasksOnce(); n != 1 {
			t.Fatalf("attempt %d: ran %d", i+1, n)
		}
		var attempts int
		var next int64
		e.s.db.QueryRow(`SELECT attempts, next_attempt_at FROM provider_tasks`).Scan(&attempts, &next)
		if attempts != i+1 || next != e.s.nowMs()+wait.Milliseconds() {
			t.Fatalf("attempt %d: attempts %d next in %d ms, want %v", i+1, attempts, next-e.s.nowMs(), wait)
		}
		if n := e.s.RunTasksOnce(); n != 0 {
			t.Fatal("ran before its backoff")
		}
		e.clk.advance(wait)
	}
	e.s.RunTasksOnce()
	var status, lastErr string
	e.s.db.QueryRow(`SELECT status, last_error FROM provider_tasks`).Scan(&status, &lastErr)
	if status != "failed" || lastErr == "" {
		t.Fatalf("after %d attempts: status %q err %q, want failed", len(taskBackoff)+1, status, lastErr)
	}
}

func TestTasks_WaitWhilePaymentsOff(t *testing.T) {
	e := newBillingEnv(t)
	e.s.queueTask(e.s.db, "suspend", 0, map[string]any{"periodic": 1})
	e.s.SetPayments(PaymentsConfig{Provider: "off"}, nil)
	if n := e.s.RunTasksOnce(); n != 0 {
		t.Fatalf("ran %d tasks with payments off", n)
	}
}

func TestTasks_UpdateTemplateAndSetPeriod(t *testing.T) {
	e := newBillingEnv(t)
	pid := e.fakeSubscription(t, "t2@example.com", "live-monthly")
	e.s.db.Exec(`DELETE FROM provider_tasks`) // the unmatched order's own stop tasks (review 3, N5)
	e.s.queueTask(e.s.db, "update_template", 0, map[string]any{"periodic": pid, "name": "Pro · monthly", "price": 3990})
	e.s.queueTask(e.s.db, "set_period", 0, map[string]any{"periodic": pid, "period": "3 months"})
	if n := e.s.RunTasksOnce(); n != 2 {
		t.Fatalf("ran %d", n)
	}
	ctx := context.Background()
	p, _ := e.s.pay.fapi.PeriodicInvoice(ctx, pid)
	tmpl, _ := e.s.pay.fapi.Invoice(ctx, p.Invoice)
	if p.Period != "3 months" || tmpl.Total.Kc() != 3990 || tmpl.Items[0].Name != "Pro · monthly" {
		t.Fatalf("template = %+v, period %q", tmpl, p.Period)
	}
	_ = time.Second
}

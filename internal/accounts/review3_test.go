package accounts

import (
	"testing"
	"time"
)

// N1: more than 20 tasks waiting behind a head in backoff must not fill the runner's batch: the head itself runs
// again after its backoff, and another subscription's task runs at once.
func TestReview3N1_BlockedTasksNeverStarveTheQueue(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	_, sv, pid := e.paidSubscription(t, "n1@example.com")
	_, sv2, pid2 := e.paidSubscription(t, "n1b@example.com")
	e.s.RunTasksOnce()
	e.s.db.Exec(`DELETE FROM provider_tasks`)
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = current_period_end WHERE id = ?`, sv.ID)
	e.s.queueTask(e.s.db, "update_template", sv.ID, map[string]any{"periodic": pid}) // head: in backoff after a failure
	e.s.db.Exec(`UPDATE provider_tasks SET status = 'queued', attempts = 1, next_attempt_at = ? WHERE kind = 'update_template'`,
		e.s.nowMs()+30_000)
	for i := 0; i < 25; i++ {
		e.s.queueTask(e.s.db, "update_template", sv.ID, map[string]any{"periodic": pid})
	}
	e.s.db.Exec(`UPDATE subscriptions SET cancel_at = current_period_end WHERE id = ?`, sv2.ID)
	e.s.queueTask(e.s.db, "suspend", sv2.ID, map[string]any{"periodic": pid2})
	e.s.RunTasksOnce()
	if st := e.periodicStatus(t, pid2); st != "suspended" {
		t.Fatalf("other subscription's template %q: its suspend starved behind 25 blocked tasks", st)
	}
	e.clk.advance(time.Minute)
	e.s.RunTasksOnce()
	var left int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM provider_tasks WHERE status <> 'done'`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d tasks left after the head's backoff: the queue never drained", left)
	}
}

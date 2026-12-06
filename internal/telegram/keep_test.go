package telegram

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setKeep(t *testing.T, n *Notifier, keep bool) {
	t.Helper()
	c := n.Config()
	c.KeepMessages = keep
	if _, err := n.SetConfig(bg, c); err != nil {
		t.Fatal(err)
	}
}

// keepGone posts and ends arbs k1..kN (message ids 1..N) with keep_messages on; their GONE edits are done.
func keepGone(t *testing.T, n *Notifier, out *fakeOut, now time.Time, count int) {
	t.Helper()
	for i := 1; i <= count; i++ {
		key := "k" + string(rune('0'+i))
		sendLive(t, n, out, key, SampleArb(now), now, int64(i))
		n.handle(bg, remove(key), now.Add(time.Second))
		j := onlyJob(t, out, JobGone)
		if !strings.Contains(j.Text, "ZMIZEL") {
			t.Fatalf("a kept message shows GONE, got %q", j.Text)
		}
		n.onResult(bg, Result{Job: j, MessageID: j.MessageID}, now.Add(2*time.Second))
	}
}

func TestKeepMessages_EndedMessageShowsGoneAndStays(t *testing.T) {
	st := newMemStore()
	n, out := newTestNotifier(t, st, nil)
	n.opts.GoneDeleteAfter = 0 // the VPS setting: without keep the message is deleted at once
	setKeep(t, n, true)
	now := t0()
	keepGone(t, n, out, now, 1)
	n.tick(now.Add(time.Hour))
	noJobs(t, out)
	if n.Status().Kept != 1 || n.Status().Tracked != 0 {
		t.Fatalf("status %+v, want 1 kept and 0 tracked", n.Status())
	}
	if _, ok := st.msgs["gone:1"]; !ok {
		t.Fatal("the kept message must stay stored, so a restart can still clear it")
	}
}

func TestKeepMessages_SwitchedOffDeletesKeptInOneBatch(t *testing.T) {
	st := newMemStore()
	n, out := newTestNotifier(t, st, nil)
	n.opts.GoneDeleteAfter = 0
	setKeep(t, n, true)
	now := t0()
	keepGone(t, n, out, now, 3)
	sendLive(t, n, out, "live", SampleArb(now), now, 4) // an active arb: its message stays
	n.tick(now.Add(time.Minute))
	noJobs(t, out)

	setKeep(t, n, false)
	n.tick(now.Add(2 * time.Minute))
	j := onlyJob(t, out, JobDeleteMany)
	if !reflect.DeepEqual(j.MessageIDs, []int64{1, 2, 3}) || !reflect.DeepEqual(j.Keys, []string{"gone:1", "gone:2", "gone:3"}) {
		t.Fatalf("batch %+v", j)
	}
	n.tick(now.Add(2*time.Minute + time.Second))
	noJobs(t, out) // queued once
	n.onResult(bg, Result{Job: j}, now.Add(2*time.Minute+2*time.Second))
	if n.Status().Kept != 0 || n.Status().Tracked != 1 {
		t.Fatalf("status %+v, want 0 kept and the live one tracked", n.Status())
	}
	if len(st.msgs) != 1 || st.msgs["live"].MessageID != 4 {
		t.Fatalf("store %+v, want only the live message", st.msgs)
	}
}

func TestKeepMessages_BatchOver100IsSplit(t *testing.T) {
	n, out := newTestNotifier(t, newMemStore(), nil)
	now := t0()
	for i := int64(1); i <= 150; i++ {
		n.fading[fadeKey(i)] = &fade{Tracked: Tracked{MessageID: i, SentAt: now.UnixMilli(), GoneAt: now.UnixMilli()}}
	}
	n.tick(now.Add(10 * time.Minute))
	jobs := out.take()
	if len(jobs) != 2 || len(jobs[0].MessageIDs) != 100 || len(jobs[1].MessageIDs) != 50 {
		t.Fatalf("want batches of 100 and 50, got %d jobs", len(jobs))
	}
}

func TestKeepMessages_RefusedBatchFallsBackToSingleDeletes(t *testing.T) {
	st := newMemStore()
	n, out := newTestNotifier(t, st, nil)
	n.opts.GoneDeleteAfter = 0
	setKeep(t, n, true)
	now := t0()
	keepGone(t, n, out, now, 2)
	setKeep(t, n, false)
	n.tick(now.Add(time.Minute))
	j := onlyJob(t, out, JobDeleteMany)
	n.onResult(bg, Result{Job: j, Err: &APIError{Code: 400, Description: "Bad Request: message can't be deleted"}}, now.Add(time.Minute))
	jobs := out.take()
	if len(jobs) != 2 || jobs[0].Kind != JobDelete || jobs[1].Kind != JobDelete {
		t.Fatalf("want two single deletes, got %+v", jobs)
	}
	for _, d := range jobs {
		n.onResult(bg, Result{Job: d}, now.Add(time.Minute))
	}
	if len(st.msgs) != 0 || n.Status().Kept != 0 {
		t.Fatalf("store %+v kept %d", st.msgs, n.Status().Kept)
	}
}

func TestKeepMessages_TooOldToDeleteIsForgotten(t *testing.T) {
	st := newMemStore()
	n, out := newTestNotifier(t, st, nil)
	setKeep(t, n, true)
	now := t0()
	keepGone(t, n, out, now, 1)
	n.tick(now.Add(deletableFor + time.Second))
	noJobs(t, out)
	if len(st.msgs) != 0 || n.Status().Kept != 0 {
		t.Fatalf("store %+v kept %d", st.msgs, n.Status().Kept)
	}
}

func TestKeepMessages_LiveArbStillEditedInPlace(t *testing.T) {
	n, out := newTestNotifier(t, newMemStore(), nil)
	setKeep(t, n, true)
	now := t0()
	a := SampleArb(now)
	sendLive(t, n, out, "k", a, now, 1)
	n.handle(bg, upsert("k", withOdds(a, 2.4, 2.3)), now.Add(20*time.Second))
	if j := onlyJob(t, out, JobEdit); j.MessageID != 1 {
		t.Fatalf("edit %+v, want message 1", j)
	}
}

func TestHandler_PutWithoutKeepMessagesKeepsIt(t *testing.T) {
	n, _ := newTestNotifier(t, newMemStore(), nil)
	h := Handler(n, nil)
	cfg := validConfig()
	cfg.KeepMessages = true
	raw, _ := json.Marshal(cfg)
	if rec := do(t, h, "PUT", "/api/telegram/config", string(raw)); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"keep_messages":true`) {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	delete(m, "keep_messages")
	raw, _ = json.Marshal(m)
	if rec := do(t, h, "PUT", "/api/telegram/config", string(raw)); rec.Code != 200 || !n.Config().KeepMessages {
		t.Fatalf("a PUT without the field must keep it: %d %s", rec.Code, rec.Body)
	}
	m["keep_messages"] = false
	raw, _ = json.Marshal(m)
	if rec := do(t, h, "PUT", "/api/telegram/config", string(raw)); rec.Code != 200 || n.Config().KeepMessages {
		t.Fatalf("keep_messages false must switch it off: %d %s", rec.Code, rec.Body)
	}
}

func TestOutbox_DeleteManyCallsDeleteMessages(t *testing.T) {
	c := &scriptedClient{}
	o := newTestOutbox(c, newFakeClock())
	o.do(context.Background(), Job{Kind: JobDeleteMany, MessageIDs: []int64{3, 4}, Keys: []string{"gone:3", "gone:4"}})
	if !reflect.DeepEqual(c.calls, []string{"deleteMany:[3 4]"}) {
		t.Fatalf("calls %v", c.calls)
	}
}

func fadeKey(id int64) string { return fadePrefix + strconv.FormatInt(id, 10) }

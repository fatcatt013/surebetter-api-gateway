package telegram

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func newTestOutbox(c Client, clk *fakeClock) *Outbox {
	o := NewOutbox(c, 60, nil)
	o.now, o.sleep = clk.now, clk.sleep
	o.bucket = newBucket(60, 3, clk.now())
	return o
}

func TestOutbox_PriorityGoneTestSendEdit(t *testing.T) {
	o := newTestOutbox(&scriptedClient{}, newFakeClock())
	o.Enqueue(Job{Kind: JobEdit, Key: "a", Text: "e"})
	o.Enqueue(Job{Kind: JobSend, Key: "b", Text: "s"})
	o.Enqueue(Job{Kind: JobTest, Text: "t"})
	o.Enqueue(Job{Kind: JobGone, Key: "c", Text: "g"})
	var order []JobKind
	for {
		j, ok := o.next()
		if !ok {
			break
		}
		order = append(order, j.Kind)
	}
	if want := []JobKind{JobGone, JobTest, JobSend, JobEdit}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestOutbox_CoalescesEditsAndGoneDropsPendingEdit(t *testing.T) {
	o := newTestOutbox(&scriptedClient{}, newFakeClock())
	o.Enqueue(Job{Kind: JobEdit, Key: "a", Text: "v1"})
	o.Enqueue(Job{Kind: JobEdit, Key: "b", Text: "b1"})
	o.Enqueue(Job{Kind: JobEdit, Key: "a", Text: "v2"})
	j, _ := o.next()
	if j.Key != "a" || j.Text != "v2" {
		t.Fatalf("first edit = %+v, want a/v2 (latest text, original position)", j)
	}
	o.Enqueue(Job{Kind: JobGone, Key: "b", Text: "gone"})
	j, _ = o.next()
	if j.Kind != JobGone {
		t.Fatalf("got %+v, want the gone job", j)
	}
	if _, ok := o.next(); ok {
		t.Fatal("b's pending edit must have been dropped by its gone job")
	}
}

func TestOutbox_429WaitsRetryAfter(t *testing.T) {
	clk := newFakeClock()
	c := &scriptedClient{errs: []error{&APIError{Code: 429, RetryAfter: 7}}}
	o := newTestOutbox(c, clk)
	r := o.do(context.Background(), Job{Kind: JobSend, Text: "x"})
	if r.Err != nil || r.MessageID != 1 || len(c.calls) != 2 {
		t.Fatalf("result %+v calls %v", r, c.calls)
	}
	if !containsDuration(clk.slept, 7*time.Second) {
		t.Fatalf("slept %v, want a 7s wait", clk.slept)
	}
}

func TestOutbox_RetriesServerErrorsThreeTimes(t *testing.T) {
	clk := newFakeClock()
	e := &APIError{Code: 502}
	c := &scriptedClient{errs: []error{e, e, e, e}}
	o := newTestOutbox(c, clk)
	r := o.do(context.Background(), Job{Kind: JobEdit, MessageID: 1, Text: "x"})
	if r.Err == nil || len(c.calls) != 4 {
		t.Fatalf("want 1 try + 3 retries then failure; calls=%d err=%v", len(c.calls), r.Err)
	}
	for _, d := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		if !containsDuration(clk.slept, d) {
			t.Fatalf("missing backoff %v in %v", d, clk.slept)
		}
	}
}

func TestOutbox_PermanentErrorIsNotRetried(t *testing.T) {
	c := &scriptedClient{errs: []error{&APIError{Code: 400, Description: "chat not found"}}}
	r := newTestOutbox(c, newFakeClock()).do(context.Background(), Job{Kind: JobSend, Text: "x"})
	if r.Err == nil || len(c.calls) != 1 {
		t.Fatalf("calls=%d err=%v", len(c.calls), r.Err)
	}
}

func TestBucket_BurstThenRate(t *testing.T) {
	now := time.Now()
	b := newBucket(60, 3, now)
	for i := 0; i < 3; i++ {
		if d := b.take(now); d != 0 {
			t.Fatalf("burst token %d: wait %v", i, d)
		}
	}
	if d := b.take(now); d < 990*time.Millisecond || d > time.Second {
		t.Fatalf("4th call wait = %v, want ~1s at 60/min", d)
	}
}

func TestOutbox_RunDeliversReplyAndCallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan Result, 1)
	o := NewOutbox(&scriptedClient{}, 600, func(r Result) { got <- r })
	go o.Run(ctx)
	reply := make(chan Result, 1)
	o.Enqueue(Job{Kind: JobTest, Text: "t", Reply: reply})
	o.Enqueue(Job{Kind: JobSend, Key: "k", Text: "s"})
	select {
	case r := <-reply:
		if r.Err != nil {
			t.Fatal(r.Err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("test job reply never arrived")
	}
	select {
	case r := <-got:
		if r.Job.Key != "k" {
			t.Fatalf("callback result %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send result never delivered")
	}
}

func containsDuration(ds []time.Duration, want time.Duration) bool {
	for _, d := range ds {
		if d == want {
			return true
		}
	}
	return false
}

func TestOutbox_GoneEditsAndDeleteDeletes(t *testing.T) {
	c := &scriptedClient{}
	o := newTestOutbox(c, newFakeClock())
	o.do(context.Background(), Job{Kind: JobGone, MessageID: 5, Text: "gone"})
	o.do(context.Background(), Job{Kind: JobDelete, MessageID: 5})
	if !reflect.DeepEqual(c.calls, []string{"edit:gone", "delete"}) {
		t.Fatalf("calls %v, want the GONE edit then a delete", c.calls)
	}
}

// A send that timed out may have been posted; a retry would post a duplicate nobody tracks.
func TestOutbox_SendIsNotRetriedOnTimeoutOr5xx(t *testing.T) {
	for _, e := range []error{errors.New("context deadline exceeded"), &APIError{Code: 502}} {
		c := &scriptedClient{errs: []error{e}}
		r := newTestOutbox(c, newFakeClock()).do(context.Background(), Job{Kind: JobSend, Text: "x"})
		if r.Err == nil || len(c.calls) != 1 {
			t.Fatalf("%v: calls=%d err=%v, want one attempt", e, len(c.calls), r.Err)
		}
	}
}

func TestOutbox_OrphanProbeEditsInGoneQueue(t *testing.T) {
	c := &scriptedClient{}
	o := newTestOutbox(c, newFakeClock())
	o.Enqueue(Job{Kind: JobSend, Key: "s", Text: "s"})
	o.Enqueue(Job{Kind: JobOrphan, Key: "orphan:7", MessageID: 7, Text: "gone"})
	j, _ := o.next()
	if j.Kind != JobOrphan {
		t.Fatalf("first job %+v, want the orphan probe ahead of sends", j)
	}
	o.do(context.Background(), j)
	if !reflect.DeepEqual(c.calls, []string{"edit:gone"}) {
		t.Fatalf("calls %v, want an edit", c.calls)
	}
}

// A live edit leaves one token in the bucket: a GONE edit, a delete or a new post arriving while edits use up the
// budget goes out without waiting for the next refill.
func TestOutbox_EditLeavesATokenForGoneAndSends(t *testing.T) {
	clk := newFakeClock()
	o := newTestOutbox(&scriptedClient{}, clk)
	o.bucket = newBucket(60, 3, clk.now())
	o.bucket.tokens = 1
	o.Enqueue(Job{Kind: JobEdit, Key: "a", Text: "e"})
	if _, wait, ok := o.take(); ok || wait <= 0 {
		t.Fatalf("edit took the last token (ok=%v wait=%v), want it to wait", ok, wait)
	}
	o.Enqueue(Job{Kind: JobSend, Key: "b", Text: "s"})
	if j, _, ok := o.take(); !ok || j.Kind != JobSend {
		t.Fatalf("got %+v ok=%v, want the send at once on the reserved token", j, ok)
	}
}

// The worker picks a job only once the bucket can pay for it, so a GONE job enqueued while an edit waits for its
// token goes first (it used to wait behind the edit already picked).
func TestOutbox_RunGoneOvertakesAnEditWaitingForItsToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &scriptedClient{}
	got := make(chan Result, 4)
	o := NewOutbox(c, 600, func(r Result) { got <- r }) // a token every 100 ms
	o.bucket.tokens = 0
	go o.Run(ctx)
	o.Enqueue(Job{Kind: JobEdit, Key: "a", MessageID: 1, Text: "edit"})
	time.Sleep(20 * time.Millisecond)
	o.Enqueue(Job{Kind: JobGone, Key: "b", MessageID: 2, Text: "gone"})
	for i := 0; i < 2; i++ {
		select {
		case <-got:
		case <-time.After(3 * time.Second):
			t.Fatal("jobs not delivered")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if want := []string{"edit:gone", "edit:edit"}; !reflect.DeepEqual(c.calls, want) {
		t.Fatalf("calls %v, want %v", c.calls, want)
	}
}

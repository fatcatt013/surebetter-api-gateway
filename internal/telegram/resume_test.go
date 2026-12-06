package telegram

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// ResumeGrace (LIU Sharks vs Sacred Heart, 2026-12-05): one live arb, evicted by the hub every
// 7–80 s and back a few seconds later, was posted ~40 times per key, one stats row each.

// otherLegs copies a with its second leg at another bookmaker: a different arb for ResumeGrace.
func otherLegs(a Arb) Arb {
	a.Stakes = append([]Stake(nil), a.Stakes...)
	a.Stakes[1].Bookmaker = "fortuna"
	return a
}

func evicted(key string) Event { return Event{Key: key, Removed: true, Evicted: true} }

func TestResume_RedetectedWithTheSameLegsContinuesTheMessage(t *testing.T) {
	n, out, rec := newStatsNotifier(t, newMemStore(), nil)
	now := t0()
	a := SampleArb(now)
	sendLive(t, n, out, "k", a, now, 1)
	b := withOdds(a, 2.20, 2.02)
	b.FirstDetectedAt += 90_000 // the engine started a new run
	n.handle(bg, upsert("k", b), now.Add(time.Minute))
	j := onlyJob(t, out, JobEdit)
	if j.MessageID != 1 || len(rec.ends) != 0 || len(rec.sent) != 1 {
		t.Fatalf("edit %+v ends %+v sent %d", j, rec.ends, len(rec.sent))
	}
	e := n.tracked["k"]
	if e.Arb.FirstDetectedAt != a.FirstDetectedAt || e.RunStart != a.FirstDetectedAt || e.FirstDetectedAt != b.FirstDetectedAt {
		t.Fatalf("the message shows the run from its start: arb %d run %d engine %d", e.Arb.FirstDetectedAt, e.RunStart, e.FirstDetectedAt)
	}
	// The next event of the new engine run is an ordinary update, not another re-detection.
	n.handle(bg, upsert("k", withOdds(b, 2.25, 2.02)), now.Add(2*time.Minute))
	onlyJob(t, out, JobEdit)
	if len(rec.ends) != 0 {
		t.Fatalf("ended: %+v", rec.ends)
	}
}

func TestResume_BackWithinGraceEditsTheGoneMessageBackToLive(t *testing.T) {
	n, out, rec := newStatsNotifier(t, newMemStore(), nil) // GoneDeleteAfter 5 min: GONE stays a while
	now := t0()
	a := SampleArb(now)
	sendLive(t, n, out, "k", a, now, 1)
	end := now.Add(time.Minute)
	n.handle(bg, evicted("k"), end)
	g := onlyJob(t, out, JobGone)
	n.onResult(bg, Result{Job: g, MessageID: 1}, end)

	back := end.Add(10 * time.Second)
	n.handle(bg, upsert("k", a), back)
	j := onlyJob(t, out, JobEdit)
	if j.MessageID != 1 || strings.Contains(j.Text, "ZMIZEL") {
		t.Fatalf("want the message edited back to live, got %+v", j)
	}
	if len(rec.sent) != 1 || !reflect.DeepEqual(rec.resumes, []SentResume{{MessageID: 1, NewMessageID: 1}}) {
		t.Fatalf("sent %d resumes %+v", len(rec.sent), rec.resumes)
	}
	if len(n.fading) != 0 || n.tracked["k"] == nil || n.Status().Kept != 0 {
		t.Fatalf("the message is live again, not fading: fading %v", n.fading)
	}
	// It ends again later: the same row is closed again.
	n.handle(bg, remove("k"), back.Add(time.Minute))
	onlyJob(t, out, JobGone)
	if !reflect.DeepEqual(rec.calls, []string{"sweep", "sent", "end", "resume", "end"}) || rec.ends[1].MessageID != 1 {
		t.Fatalf("calls %v ends %+v", rec.calls, rec.ends)
	}
}

func TestResume_DeletedMessageSendsAnewButContinuesTheRow(t *testing.T) {
	n, out, rec := newStatsNotifier(t, newMemStore(), nil)
	n.opts.GoneDeleteAfter = 0 // production: a gone arb's message is deleted at once
	now := t0()
	a := SampleArb(now)
	sendLive(t, n, out, "k", a, now, 1)
	end := now.Add(time.Minute)
	n.handle(bg, evicted("k"), end)
	d := onlyJob(t, out, JobDelete)
	n.onResult(bg, Result{Job: d}, end)

	back := end.Add(5 * time.Second)
	b := a
	b.FirstDetectedAt = back.UnixMilli() // a new engine run
	n.handle(bg, upsert("k", b), back)
	j := onlyJob(t, out, JobSend)
	n.onResult(bg, Result{Job: j, MessageID: 2}, back)
	if len(rec.sent) != 1 || !reflect.DeepEqual(rec.resumes, []SentResume{{MessageID: 1, NewMessageID: 2}}) {
		t.Fatalf("sent %d resumes %+v", len(rec.sent), rec.resumes)
	}
	e := n.tracked["k"]
	if e.MessageID != 2 || e.Arb.FirstDetectedAt != a.FirstDetectedAt {
		t.Fatalf("tracked %+v", e.Tracked)
	}
	// Its next end closes the row under the new message id.
	n.handle(bg, evicted("k"), back.Add(time.Minute))
	if last := rec.ends[len(rec.ends)-1]; last.MessageID != 2 {
		t.Fatalf("end %+v", last)
	}
}

func TestResume_TheRunsAgeCountsForTheMinAge(t *testing.T) {
	st := newMemStore()
	st.cfg = validConfig()
	st.cfg.Filter.MinAgeSec = 30
	n, out, rec := newStatsNotifier(t, st, nil)
	n.opts.GoneDeleteAfter = 0
	now := t0()
	a := SampleArb(now) // first detected 38 s ago
	sendLive(t, n, out, "k", a, now, 1)
	n.handle(bg, remove("k"), now.Add(time.Minute))
	n.onResult(bg, Result{Job: onlyJob(t, out, JobDelete)}, now.Add(time.Minute))
	back := now.Add(time.Minute + 3*time.Second)
	b := a
	b.FirstDetectedAt = back.UnixMilli() // 0 s old for the engine
	n.handle(bg, upsert("k", b), back)
	n.onResult(bg, Result{Job: onlyJob(t, out, JobSend), MessageID: 2}, back)
	if len(rec.resumes) != 1 {
		t.Fatalf("resumes %+v", rec.resumes)
	}
}

func TestResume_AfterTheGraceOrWithOtherLegsIsANewRow(t *testing.T) {
	cases := []struct {
		name  string
		after time.Duration
		arb   func(Arb) Arb
	}{
		{"after the grace", ResumeGrace + time.Second, func(a Arb) Arb { return a }},
		{"other legs", 10 * time.Second, otherLegs},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n, out, rec := newStatsNotifier(t, newMemStore(), nil)
			n.opts.GoneDeleteAfter = 0
			now := t0()
			a := SampleArb(now)
			sendLive(t, n, out, "k", a, now, 1)
			n.handle(bg, evicted("k"), now.Add(time.Minute))
			n.onResult(bg, Result{Job: onlyJob(t, out, JobDelete)}, now.Add(time.Minute))
			back := now.Add(time.Minute + c.after)
			n.tick(back) // prunes an expired end
			b := c.arb(a)
			b.FirstDetectedAt = back.UnixMilli() - 60_000
			n.handle(bg, upsert("k", b), back)
			n.onResult(bg, Result{Job: onlyJob(t, out, JobSend), MessageID: 2}, back)
			if len(rec.sent) != 2 || len(rec.resumes) != 0 {
				t.Fatalf("sent %d resumes %+v", len(rec.sent), rec.resumes)
			}
		})
	}
}

func TestResume_AFailedResendStillContinuesOnTheNextSend(t *testing.T) {
	n, out, rec := newStatsNotifier(t, newMemStore(), nil)
	n.opts.GoneDeleteAfter = 0
	now := t0()
	a := SampleArb(now)
	sendLive(t, n, out, "k", a, now, 1)
	n.handle(bg, evicted("k"), now.Add(time.Minute))
	n.onResult(bg, Result{Job: onlyJob(t, out, JobDelete)}, now.Add(time.Minute))
	back := now.Add(time.Minute + 5*time.Second)
	n.handle(bg, upsert("k", a), back)
	n.onResult(bg, Result{Job: onlyJob(t, out, JobSend), Err: &APIError{Code: 400, Description: "Bad Request: chat not found"}}, back)
	again := back.Add(2 * time.Minute) // past the send pause, inside the grace
	n.tick(again)
	n.onResult(bg, Result{Job: onlyJob(t, out, JobSend), MessageID: 3}, again)
	if len(rec.sent) != 1 || !reflect.DeepEqual(rec.resumes, []SentResume{{MessageID: 1, NewMessageID: 3}}) {
		t.Fatalf("sent %d resumes %+v", len(rec.sent), rec.resumes)
	}
}

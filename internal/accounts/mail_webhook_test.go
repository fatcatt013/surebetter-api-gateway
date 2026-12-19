package accounts

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBrevoHook_SecretAndEvents(t *testing.T) {
	s, _, _ := newTestService(t)
	s.SetMailer(&fakeMailer{})
	id1, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example.com"})
	id2, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "v@example.com"})
	if n, err := s.SendDueMail(context.Background()); n != 2 || err != nil {
		t.Fatalf("send: %d %v", n, err)
	}
	srv := httptest.NewServer(s.HooksHandler())
	defer srv.Close()
	post := func(path, body string, hdr map[string]string) int {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	ev := func(event string, id int64) string {
		return fmt.Sprintf(`{"event":%q,"email":"u@example.com","message-id":"msg-%d@fake","reason":"mailbox unknown","ts_event":1766140000}`, event, id)
	}
	row := func(id int64) (status, kind string, bouncedAt *int64) {
		t.Helper()
		if err := s.db.QueryRow(`SELECT status, bounce_kind, bounced_at FROM email_log WHERE id = ?`, id).Scan(&status, &kind, &bouncedAt); err != nil {
			t.Fatal(err)
		}
		return
	}

	if code := post("/api/hooks/brevo", ev("delivered", id1), nil); code != 404 {
		t.Fatalf("no secret configured: %d", code)
	}
	s.SetBrevoWebhookSecret("s3cret")
	if code := post("/api/hooks/brevo?token=nope", ev("delivered", id1), nil); code != 401 {
		t.Fatalf("wrong secret: %d", code)
	}
	if code := post("/api/hooks/brevo?token=s3cret", ev("delivered", id1), nil); code != 204 {
		t.Fatalf("delivered: %d", code)
	}
	if st, _, _ := row(id1); st != "delivered" {
		t.Fatalf("after delivered: %s", st)
	}
	for i := 0; i < 2; i++ { // replayed (and as an array): the same result
		if code := post("/api/hooks/brevo", "["+ev("hard_bounce", id1)+"]", map[string]string{"Authorization": "Bearer s3cret"}); code != 204 {
			t.Fatalf("hard bounce %d: %d", i, code)
		}
	}
	if st, kind, at := row(id1); st != "bounced" || kind != "hard_bounce" || at == nil || *at != 1766140000000 {
		t.Fatalf("after the bounce: %s %s %v", st, kind, at)
	}
	post("/api/hooks/brevo?token=s3cret", ev("delivered", id1), nil) // a late delivered never undoes a bounce
	if st, _, _ := row(id1); st != "bounced" {
		t.Fatalf("a late delivered: %s", st)
	}
	post("/api/hooks/brevo?token=s3cret", ev("soft_bounce", id2), nil)
	if st, kind, _ := row(id2); st != "sent" || kind != "soft_bounce" {
		t.Fatalf("soft bounce: %s %s", st, kind)
	}
	post("/api/hooks/brevo?token=s3cret", ev("spam", id2), nil)
	if st, _, _ := row(id2); st != "complaint" {
		t.Fatalf("spam: %s", st)
	}
	if code := post("/api/hooks/brevo?token=s3cret", `{"event":"delivered","message-id":"unknown@x"}`, nil); code != 204 {
		t.Fatalf("an unknown message: %d", code)
	}
	if code := post("/api/hooks/brevo?token=s3cret", `{nope`, nil); code != 400 {
		t.Fatalf("bad json: %d", code)
	}
}

func TestBrevoHook_OtherEventsAndDeliveredClears(t *testing.T) {
	s, _, _ := newTestService(t)
	s.SetMailer(&fakeMailer{})
	s.SetBrevoWebhookSecret("s3cret")
	var ids []int64
	for i := 0; i < 6; i++ {
		id, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example.com"})
		ids = append(ids, id)
	}
	if n, err := s.SendDueMail(context.Background()); n != 6 || err != nil {
		t.Fatalf("send: %d %v", n, err)
	}
	srv := httptest.NewServer(s.HooksHandler())
	defer srv.Close()
	post := func(body string) int {
		t.Helper()
		resp, err := http.Post(srv.URL+"/api/hooks/brevo?token=s3cret", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	send := func(event string, id int64) {
		t.Helper()
		if code := post(fmt.Sprintf(`{"event":%q,"message-id":"<msg-%d@fake>","reason":"why"}`, event, id)); code != 204 {
			t.Fatalf("%s: %d", event, code)
		}
	}
	type row struct{ status, kind, lastErr string }
	get := func(id int64) (r row) {
		t.Helper()
		if err := s.db.QueryRow(`SELECT status, bounce_kind, last_error FROM email_log WHERE id = ?`, id).Scan(&r.status, &r.kind, &r.lastErr); err != nil {
			t.Fatal(err)
		}
		return
	}
	send("error", ids[0])
	if r := get(ids[0]); r.status != "failed" || !strings.Contains(r.lastErr, "brevo error: why") {
		t.Fatalf("error: %+v", r)
	}
	for i, ev := range []string{"invalid_email", "blocked"} {
		send(ev, ids[1+i])
		if r := get(ids[1+i]); r.status != "bounced" || r.kind != ev || r.lastErr != "why" {
			t.Fatalf("%s: %+v", ev, r)
		}
	}
	send("deferred", ids[3])
	if r := get(ids[3]); r.status != "sent" || r.kind != "deferred" || r.lastErr != "why" {
		t.Fatalf("deferred: %+v", r)
	}
	send("delivered", ids[3]) // a delivered after a deferral clears the transient marks
	if r := get(ids[3]); r.status != "delivered" || r.kind != "" || r.lastErr != "" {
		t.Fatalf("delivered after deferred: %+v", r)
	}
	// An oversized body is refused and changes nothing.
	big := `{"event":"hard_bounce","message-id":"<msg-` + fmt.Sprint(ids[4]) + `@fake>","reason":"` + strings.Repeat("x", 300<<10) + `"}`
	if code := post(big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized: %d", code)
	}
	if r := get(ids[4]); r.status != "sent" {
		t.Fatalf("oversized body applied: %+v", r)
	}
}

package accounts

import (
	"encoding/json"
	"fmt"
	"testing"
)

// insertMail adds n email_log rows in status, created now.
func insertMail(t *testing.T, s *Service, status string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := s.db.Exec(`INSERT INTO email_log (to_email, kind, subject, status, provider, next_attempt_at, created_at, updated_at)
			VALUES ('u@example.com', 'test', 'S', ?, 'fake', 0, ?, ?)`, status, s.nowMs(), s.nowMs()); err != nil {
			t.Fatal(err)
		}
	}
}

// insertMailAs adds one email_log row with the given provider, status and last_error, created now and updated at upd.
func insertMailAs(t *testing.T, s *Service, provider, status, lastErr string, upd int64) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO email_log (to_email, kind, subject, status, provider, last_error, next_attempt_at, created_at, updated_at)
		VALUES ('u@example.com', 'test', 'S', ?, ?, ?, 0, ?, ?)`, status, provider, lastErr, s.nowMs(), upd); err != nil {
		t.Fatal(err)
	}
}

func TestEmailStatus_CountsOnlyTheCurrentProvider(t *testing.T) {
	s, _, _ := newTestService(t)
	// Rows from the log provider (before a switch to Brevo): failures, bounces and sends must not show on Brevo's card.
	insertMailAs(t, s, "log", "failed", "x", s.nowMs())
	insertMailAs(t, s, "log", "bounced", "x", s.nowMs())
	insertMailAs(t, s, "log", "sent", "", s.nowMs())
	s.SetMailer(&fakeMailer{})
	insertMailAs(t, s, "fake", "delivered", "", s.nowMs())
	st, err := s.EmailStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "delivering" || st.Last7d.Sent != 1 || st.Last7d.Failed != 0 || st.Last7d.Bounced != 0 || len(st.LastFailures) != 0 {
		t.Fatalf("log rows leaked into the card: %+v", st)
	}
}

func TestEmailStatus_FailingIgnoresUpdatedAtAndPermanentRefusals(t *testing.T) {
	s, _, _ := newTestService(t)
	s.SetMailer(&fakeMailer{})
	now := s.nowMs()
	// The older row was touched later (a webhook): the newest by id still decides.
	insertMailAs(t, s, "fake", "failed", "brevo 503 : down", now+60_000)
	insertMailAs(t, s, "fake", "sent", "", now)
	if st, _ := s.EmailStatus(); st.Status != "delivering" {
		t.Fatalf("newest by id is sent: %+v", st)
	}
	// One mistyped address (a Brevo 400) does not flip the card.
	insertMailAs(t, s, "fake", "failed", "brevo 400 invalid_parameter: email is not valid", now)
	if st, _ := s.EmailStatus(); st.Status != "delivering" {
		t.Fatalf("a permanent refusal flipped the card: %+v", st)
	}
	insertMailAs(t, s, "fake", "failed", "brevo 401 unauthorized: key", now)
	if st, _ := s.EmailStatus(); st.Status != "failing" {
		t.Fatalf("a real failure: %+v", st)
	}
}

func TestEmailLog_LimitClampedAndPaged(t *testing.T) {
	s, _, _ := newTestService(t)
	insertMail(t, s, "sent", 205)
	rows, next, err := s.EmailLog(0, 1000)
	if err != nil || len(rows) != 200 || next == 0 {
		t.Fatalf("limit above 200 must be 200: %d next=%d %v", len(rows), next, err)
	}
	rows, next, err = s.EmailLog(next, 1000)
	if err != nil || len(rows) != 5 || next != 0 {
		t.Fatalf("second page: %d next=%d %v", len(rows), next, err)
	}
}

func TestHTTP_EmailLogPaging(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	_, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	insertMail(t, s, "sent", 5)
	c := newClient()
	page := func(path string) (rows []EmailLogRow, next int64) {
		code, b := a.call(c, "GET", path, nil, owner)
		var p struct {
			Rows       []EmailLogRow `json:"rows"`
			NextBefore int64         `json:"next_before"`
		}
		if json.Unmarshal(b, &p); code != 200 {
			t.Fatalf("%s: %d %s", path, code, b)
		}
		return p.Rows, p.NextBefore
	}
	rows, next := page("/api/admin/email/log?limit=2")
	if len(rows) != 2 || next == 0 || next != rows[1].ID {
		t.Fatalf("first page: %d next=%d", len(rows), next)
	}
	rows, next = page(fmt.Sprintf("/api/admin/email/log?limit=2&before=%d", next))
	if len(rows) != 2 || next == 0 {
		t.Fatalf("second page: %d next=%d", len(rows), next)
	}
	rows, next = page(fmt.Sprintf("/api/admin/email/log?limit=2&before=%d", next))
	if len(rows) != 1 || next != 0 {
		t.Fatalf("last page: %d next=%d", len(rows), next)
	}
}

func TestEmailStatus_CountsAndStates(t *testing.T) {
	s, _, _ := newTestService(t)
	if st, err := s.EmailStatus(); err != nil || st.Provider != "log" || st.Status != "log_only" || st.BounceLimitPct != 2 {
		t.Fatalf("log provider: %+v %v", st, err)
	}
	s.SetMailer(&fakeMailer{})
	s.SetMailSender("SureBetter", "noreply@surebetter.example")
	if st, _ := s.EmailStatus(); st.Status != "idle" || st.Sender != "SureBetter <noreply@surebetter.example>" {
		t.Fatalf("nothing sent: %+v", st)
	}
	insertMail(t, s, "delivered", 19)
	insertMail(t, s, "sent", 1)
	insertMail(t, s, "queued", 2)
	st, _ := s.EmailStatus()
	if st.Status != "delivering" || st.Last7d.Sent != 20 || st.Last7d.Delivered != 19 || st.Queued != 2 || st.BounceRatePct != 0 {
		t.Fatalf("delivering: %+v", st)
	}
	insertMail(t, s, "bounced", 1)
	st, _ = s.EmailStatus()
	if st.Status != "bounces_high" || st.Last7d.Bounced != 1 || st.BounceRatePct != 4.8 || len(st.LastFailures) != 1 {
		t.Fatalf("bounces: %+v", st)
	}
	rows, err := s.attention(s.nowMs())
	if err != nil || len(rows) == 0 || rows[0].Kind != "email_bounces" || rows[0].Detail != "Email bounces 4.8% · 7 days · limit 2%" || rows[0].UserID != 0 {
		t.Fatalf("attention: %+v %v", rows, err)
	}
}

func TestEmailStatus_FailingWhenTheNewestFinishedMailFailed(t *testing.T) {
	s, _, _ := newTestService(t)
	s.SetMailer(&fakeMailer{})
	insertMail(t, s, "delivered", 3)
	insertMail(t, s, "failed", 1)
	if st, _ := s.EmailStatus(); st.Status != "failing" || st.Last7d.Failed != 1 {
		t.Fatalf("failing: %+v", st)
	}
	insertMail(t, s, "sent", 1)
	if st, _ := s.EmailStatus(); st.Status != "delivering" {
		t.Fatalf("recovered: %+v", st)
	}
}

func TestHTTP_EmailAdmin(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	ownerID, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	c := newClient()
	for _, path := range []string{"/api/admin/email", "/api/admin/email/log"} {
		if code, _ := a.call(c, "GET", path, nil, support); code != 403 {
			t.Fatalf("support %s: %d", path, code)
		}
	}
	if code, b := a.call(c, "GET", "/api/admin/email", nil, owner); code != 200 || obj(t, b)["provider"] != "log" {
		t.Fatalf("status: %d %s", code, b)
	}
	if code, b := a.call(c, "POST", "/api/admin/email/test", map[string]any{}, owner); code != 202 || obj(t, b)["id"] == nil {
		t.Fatalf("test mail: %d %s", code, b)
	}
	var to string
	if err := s.db.QueryRow(`SELECT to_email FROM email_log WHERE kind = 'test'`).Scan(&to); err != nil || to != "owner@example.com" {
		t.Fatalf("test mail row: %q %v", to, err)
	}
	var audited int
	s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'settings.email_test' AND actor_id = ?`, ownerID).Scan(&audited)
	if audited != 1 {
		t.Fatalf("audit rows: %d", audited)
	}
	code, b := a.call(c, "GET", "/api/admin/email/log?limit=10", nil, owner)
	var page struct {
		Rows       []EmailLogRow `json:"rows"`
		NextBefore int64         `json:"next_before"`
	}
	if json.Unmarshal(b, &page); code != 200 || len(page.Rows) != 1 || page.Rows[0].Kind != "test" || page.NextBefore != 0 {
		t.Fatalf("log: %d %s", code, b)
	}
}

package accounts

import (
	"encoding/json"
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

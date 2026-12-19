package accounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMailer records what it sends; while err is set every Send fails with it.
type fakeMailer struct {
	mu   sync.Mutex
	sent []Message
	err  error
	// onSend runs inside Send (before it returns) with the context Send got.
	onSend func(ctx context.Context)
}

func (f *fakeMailer) Name() string { return "fake" }

func (f *fakeMailer) Send(ctx context.Context, m Message) (string, error) {
	if f.onSend != nil {
		f.onSend(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	f.sent = append(f.sent, m)
	return fmt.Sprintf("<msg-%d@fake>", m.ID), nil
}

type mailState struct {
	status, provider, providerID, body, lastError string
	attempts                                      int
}

func mailRow(t *testing.T, s *Service, id int64) mailState {
	t.Helper()
	var m mailState
	if err := s.db.QueryRow(`SELECT status, provider, provider_id, body_text, last_error, attempts FROM email_log WHERE id = ?`, id).
		Scan(&m.status, &m.provider, &m.providerID, &m.body, &m.lastError, &m.attempts); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMail_QueuedThenSentBodyCleared(t *testing.T) {
	s, _, _ := newTestService(t)
	fm := &fakeMailer{}
	s.SetMailer(fm)
	id, err := s.queueMail(s.db, Mail{Kind: MailSignupCode, To: "u@example.com", Data: map[string]string{"code": "481920", "minutes": "15"}})
	if err != nil {
		t.Fatal(err)
	}
	if m := mailRow(t, s, id); m.status != "queued" || !strings.Contains(m.body, "481920") {
		t.Fatalf("queued: %+v", m)
	}
	if n, err := s.SendDueMail(context.Background()); err != nil || n != 1 {
		t.Fatalf("send: %d %v", n, err)
	}
	got := fm.sent[0]
	if got.To != "u@example.com" || got.Subject != "SureBetter: ověřovací kód" || strings.Contains(got.Subject, "481920") ||
		!strings.Contains(got.Text, "\n481920\n") || !strings.Contains(got.HTML, ">481920</p>") {
		t.Fatalf("message: %+v", got)
	}
	m := mailRow(t, s, id)
	if m.status != "sent" || m.provider != "fake" || m.providerID != fmt.Sprintf("msg-%d@fake", id) || m.body != "" || m.attempts != 1 {
		t.Fatalf("after the send: %+v", m)
	}
	if n, _ := s.SendDueMail(context.Background()); n != 0 {
		t.Fatalf("sent twice: %d", n)
	}
}

func TestMail_RetriedWithBackoffThenFailed(t *testing.T) {
	s, clk, _ := newTestService(t)
	s.SetMailer(&fakeMailer{err: errors.New("brevo 503 : unavailable")})
	id, err := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i, wait := range append([]time.Duration{0}, mailBackoff...) {
		clk.advance(wait)
		if n, err := s.SendDueMail(ctx); err != nil || n != 1 {
			t.Fatalf("attempt %d: %d %v", i+1, n, err)
		}
		if n, _ := s.SendDueMail(ctx); n != 0 {
			t.Fatalf("attempt %d: tried again before its backoff", i+1)
		}
	}
	if m := mailRow(t, s, id); m.status != "failed" || m.attempts != len(mailBackoff)+1 || m.lastError != "brevo 503 : unavailable" || m.body != "" {
		t.Fatalf("after the last attempt: %+v", m)
	}
}

func TestMail_PermanentErrorFailsAtOnce(t *testing.T) {
	s, _, _ := newTestService(t)
	s.SetMailer(&fakeMailer{err: &PermanentError{Err: errors.New("brevo 400 invalid_parameter: email is not valid")}})
	id, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example"})
	if n, err := s.SendDueMail(context.Background()); err != nil || n != 1 {
		t.Fatalf("send: %d %v", n, err)
	}
	if m := mailRow(t, s, id); m.status != "failed" || m.attempts != 1 || m.body != "" {
		t.Fatalf("permanent: %+v", m)
	}
}

func TestMail_RunMailerRequeuesWhatACrashLeftSending(t *testing.T) {
	s, _, _ := newTestService(t)
	fm := &fakeMailer{}
	s.SetMailer(fm)
	id, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example.com"})
	if _, err := s.db.Exec(`UPDATE email_log SET status = 'sending', attempts = 1 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunMailer(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for mailRow(t, s, id).status != "sent" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if m := mailRow(t, s, id); m.status != "sent" || m.attempts != 2 {
		t.Fatalf("after the restart: %+v", m)
	}
}

func TestMail_CancelledContextClaimsNothing(t *testing.T) {
	s, _, _ := newTestService(t)
	fm := &fakeMailer{}
	s.SetMailer(fm)
	id, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example.com"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, err := s.SendDueMail(ctx); err != nil || n != 0 {
		t.Fatalf("cancelled pass: %d %v", n, err)
	}
	if m := mailRow(t, s, id); m.status != "queued" || m.attempts != 0 || len(fm.sent) != 0 {
		t.Fatalf("a cancelled pass touched the mail: %+v", m)
	}
}

func TestMail_CancelDuringSendStillSettlesAndStops(t *testing.T) {
	s, _, _ := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	fm := &fakeMailer{}
	fm.onSend = func(sctx context.Context) {
		cancel() // shutdown arrives while the first send is in flight
		if sctx.Err() != nil {
			fm.err = sctx.Err() // a send that sees the cancellation fails
		}
	}
	s.SetMailer(fm)
	id1, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example.com"})
	id2, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "v@example.com"})
	if n, err := s.SendDueMail(ctx); err != nil || n != 1 {
		t.Fatalf("pass: %d %v", n, err)
	}
	if m := mailRow(t, s, id1); m.status != "sent" || m.attempts != 1 {
		t.Fatalf("the in-flight mail: %+v", m)
	}
	if m := mailRow(t, s, id2); m.status != "queued" || m.attempts != 0 {
		t.Fatalf("the next mail was claimed after the cancel: %+v", m)
	}
}

func TestMail_FailedSettleIsRetriedAndNeverSendsTwice(t *testing.T) {
	s, _, _ := newTestService(t)
	old := mailSettleWait
	mailSettleWait = 0
	t.Cleanup(func() { mailSettleWait = old })
	fm := &fakeMailer{}
	s.SetMailer(fm)
	id, _ := s.queueMail(s.db, Mail{Kind: MailTest, To: "u@example.com"})
	// The write that records the success fails (a locked or full database).
	if _, err := s.db.Exec(`CREATE TRIGGER no_settle BEFORE UPDATE ON email_log WHEN NEW.status = 'sent'
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendDueMail(context.Background()); err == nil {
		t.Fatal("a failed settle was not reported")
	}
	if m := mailRow(t, s, id); m.status != "sending" || len(fm.sent) != 1 {
		t.Fatalf("while the settle fails: %+v sent=%d", m, len(fm.sent))
	}
	if _, err := s.db.Exec(`DROP TRIGGER no_settle`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendDueMail(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := mailRow(t, s, id); m.status != "sent" || m.attempts != 1 || m.body != "" || len(fm.sent) != 1 {
		t.Fatalf("after the pending settle was applied: %+v sent=%d", m, len(fm.sent))
	}
}

func TestMailTemplates(t *testing.T) {
	for kind, data := range map[string]map[string]string{
		MailSignupCode:      {"code": "000123", "minutes": "15"},
		MailEmailChangeCode: {"code": "987654", "minutes": "15"},
		MailResetLink:       {"link": "https://app.example/app/reset?code=ab<c", "minutes": "60"},
		MailTest:            nil,
	} {
		subject, text, html, err := renderMail(kind, data)
		if err != nil || subject == "" || !strings.HasPrefix(text, "Dobrý den,") || !strings.HasSuffix(text, "SureBetter") {
			t.Errorf("%s: %q %q %v", kind, subject, text, err)
		}
		if c := data["code"]; c != "" && (strings.Contains(subject, c) || !strings.Contains(text, "\n"+c+"\n")) {
			t.Errorf("%s: the code belongs in the text only: %q / %q", kind, subject, text)
		}
		if strings.Contains(html, "ab<c") || strings.Contains(subject, "https://") {
			t.Errorf("%s: html not escaped or a link in the subject: %q", kind, html)
		}
	}
	if _, _, _, err := renderMail("nope", nil); err == nil {
		t.Fatal("an unknown kind rendered")
	}
}

func TestMailTemplates_MissingDataKeyIsAnError(t *testing.T) {
	for kind, data := range map[string]map[string]string{
		MailSignupCode:      {"code": "123456"},
		MailEmailChangeCode: {"minutes": "15"},
		MailResetLink:       {"link": "", "minutes": "60"},
	} {
		if _, _, _, err := renderMail(kind, data); err == nil {
			t.Errorf("%s rendered with data %v", kind, data)
		}
	}
	s, _, _ := newTestService(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := s.queueMail(tx, Mail{Kind: MailResetLink, To: "u@example.com"}); err == nil {
		t.Fatal("queueMail queued a mail with no link")
	}
	var n int
	tx.QueryRow(`SELECT COUNT(*) FROM email_log`).Scan(&n)
	if n != 0 {
		t.Fatalf("rows queued: %d", n)
	}
}

func TestMailTemplates_CzechWording(t *testing.T) {
	_, text, _, _ := renderMail(MailResetLink, map[string]string{"link": "https://x.example/r", "minutes": "60"})
	for _, want := range []string{"Nové heslo k účtu SureBetter si nastavíte na tomto odkazu:", "lze ho použít jen jednou", "\n\nTým SureBetter"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	for kind, data := range map[string]map[string]string{MailSignupCode: {"code": "123456", "minutes": "15"}, MailTest: nil} {
		if _, text, _, _ := renderMail(kind, data); !strings.HasSuffix(text, "\n\nTým SureBetter") {
			t.Errorf("%s signature: %q", kind, text)
		}
	}
}

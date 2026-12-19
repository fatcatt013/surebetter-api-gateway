package accounts

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// Message is one rendered email as a Mailer sends it.
type Message struct {
	ID      int64 // email_log id
	Kind    string
	To      string
	Subject string
	Text    string
	HTML    string
}

// Mailer is an email provider: Send delivers one message and returns the provider's message id ("" = none).
type Mailer interface {
	Name() string // email_log.provider: log, brevo
	Send(ctx context.Context, m Message) (providerID string, err error)
}

// PermanentError is a send the provider refused for good (a malformed address, a rejected sender): never retried.
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// LogMailer is the default and development provider: it writes the whole message, code or link included, to the
// gateway log, so local testing works without a provider.
type LogMailer struct{}

func (LogMailer) Name() string { return "log" }

func (LogMailer) Send(_ context.Context, m Message) (string, error) {
	log.Info().Int64("mail", m.ID).Str("kind", m.Kind).Str("to", m.To).Str("subject", m.Subject).Str("text", m.Text).
		Msg("email (log provider, not sent)")
	return "", nil
}

// OffMailer is the provider "off" (EMAIL_PROVIDER=off): nothing is sent and nothing is queued. Self sign-up then needs no
// code, forgot-password and the code routes answer 503 email_off.
type OffMailer struct{}

func (OffMailer) Name() string { return "off" }

func (OffMailer) Send(context.Context, Message) (string, error) { return "", nil }

// EmailEnabled is false only for the provider "off".
func (s *Service) EmailEnabled() bool { return s.mailer.Name() != "off" }

// Mail is one email to queue: its template kind, the recipient, the account (0 = none) and the template's data.
type Mail struct {
	Kind   string
	To     string
	UserID int64
	Data   map[string]string
}

const (
	mailBatch   = 10
	mailPoll    = 5 * time.Second
	mailTimeout = 20 * time.Second
	mailKeep    = 180 * 24 * time.Hour // email_log rows
	codesKeep   = 30 * 24 * time.Hour  // email_codes and reset_links rows
)

// mailBackoff is the wait before each retry; a mail whose len(mailBackoff)+1-th attempt fails is failed for good.
var mailBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour}

// SetMailer sets the provider (call once at startup; the default is LogMailer).
func (s *Service) SetMailer(m Mailer) {
	if m != nil {
		s.mailer = m
	}
}

// SetAppURL sets the app's public address (https://host) for links in emails.
func (s *Service) SetAppURL(u string) { s.appURL = strings.TrimRight(strings.TrimSpace(u), "/") }

// SetMailSender records the configured sender ("SureBetter <noreply@…>") for the admin Settings email card.
func (s *Service) SetMailSender(name, email string) {
	switch {
	case email == "":
		s.mailFrom = ""
	case name == "":
		s.mailFrom = email
	default:
		s.mailFrom = name + " <" + email + ">"
	}
}

// queueMail renders m and inserts it queued, due now. q may be a transaction: call s.wakeMailer after the commit.
func (s *Service) queueMail(q querier, m Mail) (int64, error) {
	if !s.EmailEnabled() { // off: nothing is queued
		return 0, nil
	}
	subject, text, html, err := renderMail(m.Kind, m.Data)
	if err != nil {
		return 0, err
	}
	now := s.nowMs()
	res, err := q.Exec(`INSERT INTO email_log (user_id, to_email, kind, subject, body_text, body_html, status, next_attempt_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?)`, nullID(m.UserID), m.To, m.Kind, subject, text, html, now, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// wakeMailer asks RunMailer for a pass now (non-blocking).
func (s *Service) wakeMailer() {
	select {
	case s.mailWake <- struct{}{}:
	default:
	}
}

// SendDueMail sends up to mailBatch queued mails that are due, oldest first, and returns how many it tried. Each is
// claimed (sending, attempts + 1) before the provider call, which runs outside every transaction; it then ends sent
// (bodies cleared), queued again after its backoff, or failed for good (a PermanentError or its last attempt; bodies
// cleared). A database error stops the pass. A cancelled ctx stops it before the next claim; a send already started
// finishes and is settled. If the settle write fails after a send, it is retried and then kept in memory, applied
// first on every later pass, so the mail is not left "sending" to be sent again.
func (s *Service) SendDueMail(ctx context.Context) (int, error) {
	if err := s.applyPendingSettles(); err != nil {
		return 0, err
	}
	if ctx.Err() != nil {
		return 0, nil
	}
	rows, err := s.db.Query(`SELECT id, kind, to_email, subject, body_text, body_html FROM email_log
		WHERE status = 'queued' AND next_attempt_at <= ? ORDER BY next_attempt_at, id LIMIT ?`, s.nowMs(), mailBatch)
	if err != nil {
		return 0, err
	}
	var due []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.Kind, &m.To, &m.Subject, &m.Text, &m.HTML); err != nil {
			rows.Close()
			return 0, err
		}
		due = append(due, m)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	tried := 0
	for _, m := range due {
		if ctx.Err() != nil {
			break
		}
		var attempts int
		err := s.db.QueryRow(`UPDATE email_log SET status = 'sending', attempts = attempts + 1, provider = ?, updated_at = ?
			WHERE id = ? AND status = 'queued' RETURNING attempts`, s.mailer.Name(), s.nowMs(), m.ID).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return tried, err
		}
		tried++
		// A send in flight finishes and is settled even when ctx is cancelled meanwhile: a cancelled ctx never uses
		// up an attempt or fails a mail.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mailTimeout)
		pid, sendErr := s.mailer.Send(sctx, m)
		cancel()
		p := pendingSettle{id: m.ID, attempts: attempts, providerID: pid, sendErr: sendErr}
		if err := s.settleRetry(p); err != nil {
			s.mailPendMu.Lock()
			s.mailPending = append(s.mailPending, p)
			s.mailPendMu.Unlock()
			return tried, err
		}
	}
	return tried, nil
}

// pendingSettle is the outcome of a send whose write to email_log failed: kept in memory and applied first on the next pass.
type pendingSettle struct {
	id         int64
	attempts   int
	providerID string
	sendErr    error
}

// settleRetry writes p, trying a few times.
func (s *Service) settleRetry(p pendingSettle) (err error) {
	for i := 0; i < 3; i++ {
		if i > 0 {
			time.Sleep(mailSettleWait)
		}
		if err = s.settleMail(p.id, p.attempts, p.providerID, p.sendErr); err == nil {
			return nil
		}
	}
	return err
}

// applyPendingSettles writes the outcomes an earlier pass could not, oldest first; the first that still fails stops the pass.
func (s *Service) applyPendingSettles() error {
	s.mailPendMu.Lock()
	defer s.mailPendMu.Unlock()
	for len(s.mailPending) > 0 {
		if err := s.settleRetry(s.mailPending[0]); err != nil {
			return err
		}
		s.mailPending = s.mailPending[1:]
	}
	return nil
}

// settleMail records the outcome of attempt number attempts of mail id.
func (s *Service) settleMail(id int64, attempts int, providerID string, sendErr error) error {
	now := s.nowMs()
	if sendErr == nil {
		_, err := s.db.Exec(`UPDATE email_log SET status = 'sent', provider_id = ?, sent_at = ?, body_text = '', body_html = '',
			last_error = '', updated_at = ? WHERE id = ?`, strings.Trim(providerID, "<> "), now, now, id)
		return err
	}
	msg := clip(sendErr.Error(), 300)
	var perm *PermanentError
	if errors.As(sendErr, &perm) || attempts > len(mailBackoff) {
		log.Warn().Int64("mail", id).Int("attempts", attempts).Str("error", msg).Msg("email failed for good")
		_, err := s.db.Exec(`UPDATE email_log SET status = 'failed', last_error = ?, body_text = '', body_html = '', updated_at = ?
			WHERE id = ?`, msg, now, id)
		return err
	}
	_, err := s.db.Exec(`UPDATE email_log SET status = 'queued', last_error = ?, next_attempt_at = ?, updated_at = ? WHERE id = ?`,
		msg, now+mailBackoff[attempts-1].Milliseconds(), now, id)
	return err
}

// RunMailer sends due mail until ctx ends: once at start (after putting back the mails a crash left "sending": only a
// real crash between claim and settle leaves one, so delivery is at-least-once), every
// mailPoll and whenever wakeMailer is called; once an hour it prunes (PruneMail). Start it once.
func (s *Service) RunMailer(ctx context.Context) {
	if _, err := s.db.Exec(`UPDATE email_log SET status = 'queued', updated_at = ? WHERE status = 'sending'`, s.nowMs()); err != nil {
		log.Error().Err(err).Msg("mailer: requeue of interrupted mails failed")
	}
	tick := time.NewTicker(mailPoll)
	defer tick.Stop()
	var pruned time.Time
	for {
		if _, err := s.SendDueMail(ctx); err != nil {
			log.Error().Err(err).Msg("mailer pass failed")
		}
		if time.Since(pruned) >= time.Hour {
			if err := s.PruneMail(); err != nil {
				log.Error().Err(err).Msg("mailer prune failed")
			}
			pruned = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.mailWake:
		}
	}
}

// PruneMail deletes finished email_log rows older than 180 days and codes and reset links older than 30 days.
func (s *Service) PruneMail() error {
	now := s.nowMs()
	for _, q := range []struct {
		sql  string
		keep time.Duration
	}{
		{`DELETE FROM email_log WHERE created_at < ? AND status NOT IN ('queued', 'sending')`, mailKeep},
		{`DELETE FROM email_codes WHERE created_at < ?`, codesKeep},
		{`DELETE FROM reset_links WHERE created_at < ?`, codesKeep},
	} {
		if _, err := s.db.Exec(q.sql, now-q.keep.Milliseconds()); err != nil {
			return err
		}
	}
	return nil
}

// clip cuts s to at most n bytes on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// mailSettleWait is the pause between the retries of a failed settle write.
var mailSettleWait = 200 * time.Millisecond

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
// cleared). A database error stops the pass.
func (s *Service) SendDueMail(ctx context.Context) (int, error) {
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
		sctx, cancel := context.WithTimeout(ctx, mailTimeout)
		pid, sendErr := s.mailer.Send(sctx, m)
		cancel()
		if err := s.settleMail(m.ID, attempts, pid, sendErr); err != nil {
			return tried, err
		}
	}
	return tried, nil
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

// RunMailer sends due mail until ctx ends: once at start (after putting back the mails a crash left "sending"), every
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

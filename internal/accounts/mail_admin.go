package accounts

import (
	"database/sql"
	"errors"
	"math"
	"time"
)

const (
	bounceLimitPct = 2.0 // the email card's bounce alert (mockup: above 2 % · 7 days)
	bounceMinSent  = 20  // below this many sends in the span a bounce rate is not judged
	emailSpan      = 7 * 24 * time.Hour
)

// EmailCounts are the email card's delivery figures over the last 7 days (by created_at). Sent counts every mail the
// provider accepted: sent, delivered, bounced and complaint.
type EmailCounts struct {
	Sent       int `json:"sent"`
	Delivered  int `json:"delivered"`
	Bounced    int `json:"bounced"`
	Complaints int `json:"complaints"`
	Failed     int `json:"failed"`
}

// EmailLogRow is one email_log row as the delivery log shows it (never the body).
type EmailLogRow struct {
	ID          int64  `json:"id"`
	To          string `json:"to"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Provider    string `json:"provider"`
	Attempts    int    `json:"attempts"`
	Error       string `json:"error"`
	BounceKind  string `json:"bounce_kind"`
	CreatedAt   int64  `json:"created_at"`
	SentAt      *int64 `json:"sent_at"`
	DeliveredAt *int64 `json:"delivered_at"`
	BouncedAt   *int64 `json:"bounced_at"`
}

// EmailStatus is the admin Settings email card.
type EmailStatus struct {
	Provider       string        `json:"provider"` // log, brevo
	Sender         string        `json:"sender"`   // "SureBetter <noreply@…>"; "" = not configured
	Status         string        `json:"status"`   // off, log_only, idle, delivering, failing, bounces_high
	Last7d         EmailCounts   `json:"last_7d"`
	BounceRatePct  float64       `json:"bounce_rate_pct"` // bounced / sent × 100, one decimal; 0 with nothing sent
	BounceLimitPct float64       `json:"bounce_limit_pct"`
	Queued         int           `json:"queued"`        // queued or sending now
	LastFailures   []EmailLogRow `json:"last_failures"` // the 5 newest failed or bounced mails
}

// EmailStatus reads the email card now.
func (s *Service) EmailStatus() (EmailStatus, error) {
	out := EmailStatus{Provider: s.mailer.Name(), Sender: s.mailFrom, BounceLimitPct: bounceLimitPct}
	since := s.nowMs() - emailSpan.Milliseconds()
	c := &out.Last7d
	if err := s.db.QueryRow(`SELECT
			COALESCE(SUM(status IN ('sent', 'delivered', 'bounced', 'complaint')), 0), COALESCE(SUM(status = 'delivered'), 0),
			COALESCE(SUM(status = 'bounced'), 0), COALESCE(SUM(status = 'complaint'), 0), COALESCE(SUM(status = 'failed'), 0)
		FROM email_log WHERE created_at >= ? AND provider = ?`, since, out.Provider).Scan(&c.Sent, &c.Delivered, &c.Bounced, &c.Complaints, &c.Failed); err != nil {
		return out, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM email_log WHERE status IN ('queued', 'sending')`).Scan(&out.Queued); err != nil {
		return out, err
	}
	if c.Sent > 0 {
		out.BounceRatePct = math.Round(float64(c.Bounced)*1000/float64(c.Sent)) / 10
	}
	var err error
	if out.LastFailures, err = s.emailLog(`WHERE status IN ('failed', 'bounced') AND provider = ?`, 5, out.Provider); err != nil {
		return out, err
	}
	var lastFailed bool
	// The newest finished mail of this provider decides, by id (a webhook touches updated_at of old rows). Brevo's
	// permanent per-address refusals (a 400 for one bad address) do not count: one mistyped address is not an outage.
	err = s.db.QueryRow(`SELECT status = 'failed' FROM email_log WHERE provider = ? AND status NOT IN ('queued', 'sending')
		AND NOT (status = 'failed' AND last_error LIKE 'brevo 400 %') ORDER BY id DESC LIMIT 1`, out.Provider).Scan(&lastFailed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	switch {
	case out.Provider == "off":
		out.Status = "off"
	case out.Provider == "log":
		out.Status = "log_only"
	case c.Sent >= bounceMinSent && out.BounceRatePct > bounceLimitPct:
		out.Status = "bounces_high"
	case lastFailed:
		out.Status = "failing"
	case c.Sent == 0:
		out.Status = "idle"
	default:
		out.Status = "delivering"
	}
	return out, nil
}

// emailLog reads the email_log rows matching where (with args), newest first, at most limit.
func (s *Service) emailLog(where string, limit int, args ...any) ([]EmailLogRow, error) {
	rows, err := s.db.Query(`SELECT id, to_email, kind, status, provider, attempts, last_error, bounce_kind, created_at,
			sent_at, delivered_at, bounced_at
		FROM email_log `+where+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EmailLogRow{}
	for rows.Next() {
		var r EmailLogRow
		var sent, delivered, bounced sql.NullInt64
		if err := rows.Scan(&r.ID, &r.To, &r.Kind, &r.Status, &r.Provider, &r.Attempts, &r.Error, &r.BounceKind, &r.CreatedAt,
			&sent, &delivered, &bounced); err != nil {
			return nil, err
		}
		r.SentAt, r.DeliveredAt, r.BouncedAt = nullable(sent), nullable(delivered), nullable(bounced)
		out = append(out, r)
	}
	return out, rows.Err()
}

// EmailLog is one page of the delivery log: rows with an id below before (0 = from the newest), newest first, at most
// limit (1–200, default 50), and the before of the next page (0 when there is none).
func (s *Service) EmailLog(before int64, limit int) ([]EmailLogRow, int64, error) {
	switch {
	case limit < 1:
		limit = 50
	case limit > 200:
		limit = 200
	}
	where, args := "", []any{}
	if before > 0 {
		where, args = "WHERE id < ?", []any{before}
	}
	rows, err := s.emailLog(where, limit+1, args...)
	if err != nil {
		return nil, 0, err
	}
	var next int64
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[len(rows)-1].ID
	}
	return rows, next, nil
}

// SendTestMail queues a test mail to staff member a's own email, audited (settings.email_test).
func (s *Service) SendTestMail(a Actor) (int64, error) {
	if !s.EmailEnabled() {
		return 0, ErrEmailOff
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := s.queueMail(tx, Mail{Kind: MailTest, To: a.Email, UserID: a.ID})
	if err != nil {
		return 0, err
	}
	if err := s.writeAudit(tx, a.entry("settings.email_test", "settings", 0, "Email", "Test email to "+a.Email)); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.wakeMailer()
	return id, nil
}

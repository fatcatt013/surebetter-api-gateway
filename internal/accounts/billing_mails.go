package accounts

import (
	"github.com/rs/zerolog/log"
)

// SendReminders queues trial_ends (2 days before a trial converts) and plan_ends (3 days before a scheduled cancel
// takes effect), once per subscription and end (billing_mails). While email is off queueMail queues nothing, but the
// billing_mails row is still written, so switching email on later does not mail stale reminders.
func (s *Service) SendReminders() {
	now := s.nowMs()
	type due struct {
		subID, userID, ref int64
		kind, email, plan  string
		price              int64
	}
	var list []due
	rows, err := s.db.Query(`SELECT s.id, s.user_id, s.trial_end, 'trial_ends', u.email, p.name, COALESCE(s.price, 0)
			FROM subscriptions s JOIN users u ON u.id = s.user_id JOIN plans p ON p.id = s.plan_id
			WHERE s.ended_at IS NULL AND s.state = 'trialing' AND s.cancel_at IS NULL AND s.trial_end > ? AND s.trial_end <= ?
				AND u.deleted_at IS NULL
		UNION ALL
		SELECT s.id, s.user_id, s.cancel_at, 'plan_ends', u.email, p.name, COALESCE(s.price, 0)
			FROM subscriptions s JOIN users u ON u.id = s.user_id JOIN plans p ON p.id = s.plan_id
			WHERE s.ended_at IS NULL AND s.cancel_at > ? AND s.cancel_at <= ? AND s.price IS NOT NULL AND u.deleted_at IS NULL`,
		now, now+2*86_400_000, now, now+3*86_400_000)
	if err != nil {
		log.Error().Err(err).Msg("billing: reminders")
		return
	}
	for rows.Next() {
		var d due
		if rows.Scan(&d.subID, &d.userID, &d.ref, &d.kind, &d.email, &d.plan, &d.price) == nil {
			list = append(list, d)
		}
	}
	rows.Close()
	sent := false
	for _, d := range list {
		tx, err := s.db.Begin()
		if err != nil {
			log.Error().Err(err).Msg("billing: reminders")
			return
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO billing_mails (subscription_id, kind, ref, at) VALUES (?, ?, ?, ?)`, d.subID, d.kind, d.ref, now)
		if err != nil {
			tx.Rollback()
			log.Error().Err(err).Msg("billing: reminders")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			tx.Rollback()
			continue
		}
		kind, data := MailTrialEnds, map[string]string{"plan": d.plan, "ends_on": czDate(d.ref), "price": kc(d.price)}
		if d.kind == "plan_ends" {
			kind, data = MailPlanEnds, map[string]string{"plan": d.plan, "ends_on": czDate(d.ref)}
		}
		if _, err := s.queueMail(tx, Mail{Kind: kind, To: d.email, UserID: d.userID, Data: data}); err != nil {
			tx.Rollback()
			log.Error().Err(err).Msg("billing: reminder mail")
			continue
		}
		if err := tx.Commit(); err != nil {
			log.Error().Err(err).Msg("billing: reminders commit")
			continue
		}
		sent = true
	}
	if sent {
		s.wakeMailer()
	}
}

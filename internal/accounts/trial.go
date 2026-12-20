package accounts

// trialEligible is the one trial rule (Decision 29, security review 2026-12-20), used by Me, the checkout quote and
// the checkout: the email provider is on, the account's mailbox is proven (email_verified_at set), and no trial or paid
// subscription exists on this account or on a deleted account that held this address with a proven mailbox. A deleted
// account that never proved the address burns nothing: with email off anyone could have signed up with it. Payments
// are not read: an unmatched payment stored on the account burns nothing either (review 3, minor 4).
func (s *Service) trialEligible(q querier, userID int64, email string) (bool, error) {
	if !s.EmailEnabled() {
		return false, nil
	}
	var ok bool
	err := q.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM users WHERE id = ? AND email_verified_at IS NOT NULL AND deleted_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM subscriptions s JOIN users u ON u.id = s.user_id
			WHERE (u.id = ? OR (u.deleted_at IS NOT NULL AND u.deleted_email = ? AND u.email_verified_at IS NOT NULL))
				AND (s.trial_end IS NOT NULL OR s.price IS NOT NULL))`, userID, userID, email).Scan(&ok)
	return ok, err
}

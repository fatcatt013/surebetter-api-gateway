package accounts

import "testing"

func trialOK(t *testing.T, s *Service, p Principal) bool {
	t.Helper()
	ok, err := s.trialEligible(s.db, p.UserID, p.Email)
	if err != nil {
		t.Fatal(err)
	}
	me, err := s.Me(p)
	if err != nil {
		t.Fatal(err)
	}
	if me.TrialEligible != ok {
		t.Fatalf("Me().TrialEligible = %v, trialEligible = %v: they must agree", me.TrialEligible, ok)
	}
	return ok
}

func TestTrial_ProvenMailboxWithoutHistory(t *testing.T) {
	e := newBillingEnv(t)
	p := e.customer(t, "new@example.com")
	if !trialOK(t, e.s, p) {
		t.Fatal("proven mailbox, no history: want eligible")
	}
}

func TestTrial_EmailOffMeansNoTrial(t *testing.T) {
	e := newBillingEnv(t)
	p := e.customer(t, "invited@example.com") // invited: email_verified_at set
	e.s.SetMailer(OffMailer{})
	if trialOK(t, e.s, p) {
		t.Fatal("EMAIL_PROVIDER=off: no trial for anyone")
	}
}

func TestTrial_UnprovenAccountGetsNoTrial(t *testing.T) {
	e := newBillingEnv(t)
	p := e.customer(t, "unproven@example.com")
	if _, err := e.s.db.Exec(`UPDATE users SET email_verified_at = NULL WHERE id = ?`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if trialOK(t, e.s, p) {
		t.Fatal("unproven mailbox: want not eligible")
	}
}

func TestTrial_OwnHistoryBurns(t *testing.T) {
	e := newBillingEnv(t)
	p := e.customer(t, "again@example.com")
	if _, err := e.s.db.Exec(`INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, trial_end, ended_at, updated_at)
		VALUES (?, ?, 'expired', 'self', 1, 2, 3, 3)`, p.UserID, e.planID(t, "pro")); err != nil {
		t.Fatal(err)
	}
	if trialOK(t, e.s, p) {
		t.Fatal("had a trial: want not eligible")
	}
}

// deleteWithTrial makes a deleted account that had a trial under email; proven = its mailbox was proven.
func deleteWithTrial(t *testing.T, e *billingEnv, email string, proven bool) {
	t.Helper()
	old := e.customer(t, email)
	if _, err := e.s.db.Exec(`INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, trial_end, ended_at, updated_at)
		VALUES (?, ?, 'expired', 'self', 1, 2, 3, 3)`, old.UserID, e.planID(t, "pro")); err != nil {
		t.Fatal(err)
	}
	verified := "email_verified_at"
	if !proven {
		verified = "NULL"
	}
	if _, err := e.s.db.Exec(`UPDATE users SET deleted_at = 5, deleted_email = email, email = 'deleted-' || id || '@deleted.invalid',
		email_verified_at = `+verified+` WHERE id = ?`, old.UserID); err != nil {
		t.Fatal(err)
	}
}

func TestTrial_FormerProvenAddressBurns(t *testing.T) {
	e := newBillingEnv(t)
	deleteWithTrial(t, e, "owner@example.com", true)
	p := e.customer(t, "owner@example.com")
	if trialOK(t, e.s, p) {
		t.Fatal("a deleted, proven account with this address had a trial: want not eligible")
	}
}

func TestTrial_FormerUnprovenAddressBurnsNothing(t *testing.T) {
	e := newBillingEnv(t)
	deleteWithTrial(t, e, "victim@example.com", false) // someone signed up with the owner's address while email was off
	p := e.customer(t, "victim@example.com")
	if !trialOK(t, e.s, p) {
		t.Fatal("a deleted account that never proved the address must not burn its trial")
	}
}

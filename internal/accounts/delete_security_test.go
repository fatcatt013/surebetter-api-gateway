package accounts

import (
	"errors"
	"testing"
	"time"
)

// M2 (review 2): the admin user list leaves deleted accounts out.
func TestListUsers_LeavesDeletedAccountsOut(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "d@example.com", RoleUser)
	mustUser(t, s, "k@example.com", RoleUser)
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range list {
		if u.ID == p.UserID {
			t.Fatalf("a deleted account is listed: %+v", u)
		}
	}
	if len(list) != 1 {
		t.Fatalf("users: %+v", list)
	}
}

// M3 (review 2): deletion also removes the Telegram link and the bot recordings.
func TestDeleteAccount_RemovesTelegramLinkAndRecordings(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "d@example.com", RoleUser)
	if _, err := s.db.Exec(`INSERT INTO telegram_links (user_id, chat_id, linked_at) VALUES (?, 42, 1)`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO extension_codes (id, user_id, name, code_hash, hint, created_at, kind) VALUES (900, ?, 'Bot', 'h900', 'x', 1, 'bot')`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO bot_recordings (code_id, user_id, kind, body_json, count, updated_at) VALUES (900, ?, 'mouse', '[]', 0, 1)`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	var links, recs int
	s.db.QueryRow(`SELECT COUNT(*) FROM telegram_links WHERE user_id = ?`, p.UserID).Scan(&links)
	s.db.QueryRow(`SELECT COUNT(*) FROM bot_recordings WHERE user_id = ?`, p.UserID).Scan(&recs)
	if links != 0 || recs != 0 {
		t.Fatalf("telegram links %d, recordings %d", links, recs)
	}
}

// M4 (review 2): an unchecked outcome_unknown order (the late proof or late cashout may still run) blocks deletion.
func TestDeleteAccount_RefusedWithAnUncheckedOutcomeUnknownOrder(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "d@example.com", RoleUser)
	if _, err := s.db.Exec(`INSERT INTO bot_orders (id, user_id, arb_key, state, dry_run, stake, legs_json, created_at)
		VALUES ('o1', ?, 'k', 'outcome_unknown', 0, 100, '[]', 1)`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); !errors.Is(err, ErrBotOrdersOpen) {
		t.Fatalf("an unchecked outcome_unknown order: %v", err)
	}
	s.db.Exec(`UPDATE bot_orders SET checked_at = 5 WHERE id = 'o1'`)
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatalf("once checked: %v", err)
	}
}

// M5 (review 2): a staff member deleting their own account leaves an audit row (actor = self), written with it.
func TestDeleteAccount_StaffDeletionIsAudited(t *testing.T) {
	s, _, _ := newTestService(t)
	staffUser(t, s, "owner@example.com", StaffOwner)
	id, _ := staffUser(t, s, "support@example.com", StaffSupport)
	if err := s.DeleteAccount(Principal{UserID: id, Email: "support@example.com"}, "185.62.40.17", testPassword); err != nil {
		t.Fatal(err)
	}
	var actor, target int64
	var kind, label, ip string
	if err := s.db.QueryRow(`SELECT actor_id, actor_kind, target_id, target_label, ip FROM audit_log WHERE action = 'user.deleted'`).
		Scan(&actor, &kind, &target, &label, &ip); err != nil {
		t.Fatalf("no user.deleted row: %v", err)
	}
	if actor != id || target != id || kind != ActorStaff || label != "support@example.com" || ip != "185.62.40.xx" {
		t.Fatalf("row: actor %d %s target %d %q %q", actor, kind, target, label, ip)
	}
	c, _ := mustUser(t, s, "c@example.com", RoleUser)
	if err := s.DeleteAccount(c, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'user.deleted'`).Scan(&n)
	if n != 1 {
		t.Fatalf("a customer's own deletion is audited too: %d rows", n)
	}
}

// M6 (review 2): the paid-plan guard reads the effective state: a paid plan past its grace no longer blocks, one that
// cancels later still does.
func TestDeleteAccount_PaidGuardUsesTheEffectiveState(t *testing.T) {
	s, clk, _ := newTestService(t)
	now := clk.now().UnixMilli()
	p, _ := mustUser(t, s, "cancels@example.com", RoleUser)
	s.db.Exec(`UPDATE subscriptions SET state = 'active', price = 990, period = 'monthly', current_period_end = ?, cancel_at = ?
		WHERE user_id = ? AND ended_at IS NULL`, now+(10*24*time.Hour).Milliseconds(), now+(10*24*time.Hour).Milliseconds(), p.UserID)
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatalf("a paid plan that cancels later no longer blocks (Decision 25): %v", err)
	}
	q, _ := mustUser(t, s, "lapsed@example.com", RoleUser)
	s.db.Exec(`UPDATE subscriptions SET state = 'active', price = 990, period = 'monthly', current_period_end = ?
		WHERE user_id = ? AND ended_at IS NULL`, now-(30*24*time.Hour).Milliseconds(), q.UserID)
	if err := s.DeleteAccount(q, "1.1.1.2", testPassword); err != nil {
		t.Fatalf("a paid plan past its grace: %v", err)
	}
}

package accounts

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

func TestRegister_StartsFreeProWithoutEnd(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	var slug, state, source string
	var end, verified sql.NullInt64
	var staff sql.NullString
	if err := s.db.QueryRow(`SELECT p.slug, s.state, s.source, s.current_period_end, u.staff_role, u.email_verified_at
		FROM subscriptions s JOIN plans p ON p.id = s.plan_id JOIN users u ON u.id = s.user_id
		WHERE s.user_id = ? AND s.ended_at IS NULL`, p.UserID).Scan(&slug, &state, &source, &end, &staff, &verified); err != nil {
		t.Fatal(err)
	}
	if slug != "pro" || state != StateFree || source != SourceInvite || end.Valid || staff.Valid || !verified.Valid {
		t.Fatalf("got %s %s %s end %v staff %v verified %v", slug, state, source, end, staff, verified)
	}
	var events int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM subscription_events WHERE user_id = ? AND kind = 'created'`, p.UserID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("created events: %d (err %v)", events, err)
	}
}

func TestRegister_StaffRoleFromTheInvite(t *testing.T) {
	s, _, _ := newTestService(t)
	boot, created, err := s.EnsureBootstrapInvite()
	if err != nil || !created {
		t.Fatalf("bootstrap invite: %v %v", created, err)
	}
	owner, _, err := s.Register("10.0.0.1", boot.Code, "owner@example.com", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := mustUser(t, s, "admin@example.com", RoleAdmin)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	for id, want := range map[int64]string{owner.UserID: StaffOwner, admin.UserID: StaffAdmin, user.UserID: ""} {
		var staff sql.NullString
		if err := s.db.QueryRow(`SELECT staff_role FROM users WHERE id = ?`, id).Scan(&staff); err != nil || staff.String != want {
			t.Errorf("user %d: staff %q (err %v), want %q", id, staff.String, err, want)
		}
	}
}

func TestExpireDue_EndsFreeTimeOnTime(t *testing.T) {
	s, clk, rec := newTestService(t)
	timed, _ := mustUser(t, s, "timed@example.com", RoleUser)
	forever, _ := mustUser(t, s, "forever@example.com", RoleUser)
	until := clk.now().Add(time.Hour).UnixMilli()
	setPlanForTest(t, s, timed.UserID, "live", &until)
	if users, err := s.ExpireDue(); err != nil || len(users) != 0 {
		t.Fatalf("before the end: %v %v", users, err)
	}
	clk.advance(2 * time.Hour)
	users, err := s.ExpireDue()
	if err != nil || len(users) != 1 || users[0] != timed.UserID {
		t.Fatalf("after the end: %v %v", users, err)
	}
	var state string
	var ended sql.NullInt64
	if err := s.db.QueryRow(`SELECT state, ended_at FROM subscriptions WHERE user_id = ? ORDER BY id DESC LIMIT 1`, timed.UserID).Scan(&state, &ended); err != nil ||
		state != StateExpired || ended.Int64 != clk.now().UnixMilli() {
		t.Fatalf("row: %s %v (err %v)", state, ended, err)
	}
	var audit string
	if err := s.db.QueryRow(`SELECT actor_kind || ':' || action || ':' || target_id || ':' || target_label || ':' || detail
		FROM audit_log WHERE action = 'subscription.expired'`).Scan(&audit); err != nil ||
		audit != "system:subscription.expired:"+fmt.Sprint(timed.UserID)+":timed@example.com:Free time ended" {
		t.Fatalf("audit: %q (err %v)", audit, err)
	}
	var events int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM subscription_events WHERE user_id = ? AND kind = 'expired'`, timed.UserID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("expired events: %d (err %v)", events, err)
	}
	rec.mu.Lock()
	access := append([]int64(nil), rec.access...)
	rec.mu.Unlock()
	if len(access) != 1 || access[0] != timed.UserID {
		t.Fatalf("AccessChanged: %v", access)
	}
	if users, err := s.ExpireDue(); err != nil || len(users) != 0 {
		t.Fatalf("second sweep: %v %v", users, err)
	}
	if ent, _ := s.Entitlements(forever.UserID); ent != EntAll {
		t.Fatalf("the account without end lost its plan: %v", ent.Keys())
	}
	// Production today: Free · Pro without end changes nothing, however long the sweep runs.
	clk.advance(1000 * 24 * time.Hour)
	if users, err := s.ExpireDue(); err != nil || len(users) != 0 {
		t.Fatalf("free without end: %v %v", users, err)
	}
	var cur int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND ended_at IS NULL AND state = 'free'`, forever.UserID).Scan(&cur); err != nil || cur != 1 {
		t.Fatalf("forever row touched: %d %v", cur, err)
	}
}

// A paid row with no current_period_end is effectively expired (fail closed): the sweep materialises it too.
func TestExpireDue_PaidWithoutPeriodEndExpires(t *testing.T) {
	s, _, rec := newTestService(t)
	u, _ := mustUser(t, s, "paid@example.com", RoleUser)
	if _, err := s.db.Exec(`UPDATE subscriptions SET state = 'active', current_period_end = NULL, cancel_at = NULL WHERE user_id = ? AND ended_at IS NULL`, u.UserID); err != nil {
		t.Fatal(err)
	}
	users, err := s.ExpireDue()
	if err != nil || len(users) != 1 || users[0] != u.UserID {
		t.Fatalf("sweep: %v %v", users, err)
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM subscriptions WHERE user_id = ? ORDER BY id DESC LIMIT 1`, u.UserID).Scan(&state); err != nil || state != StateExpired {
		t.Fatalf("state %s %v", state, err)
	}
	rec.mu.Lock()
	n := len(rec.access)
	rec.mu.Unlock()
	if n != 1 {
		t.Fatalf("AccessChanged calls: %d", n)
	}
}

func TestBotPauseCandidates(t *testing.T) {
	s, _, _ := newTestService(t)
	noBots, _ := mustUser(t, s, "nobots@example.com", RoleUser)
	pro, _ := mustUser(t, s, "pro@example.com", RoleUser)
	paused, _ := mustUser(t, s, "paused@example.com", RoleUser)
	noCode, _ := mustUser(t, s, "nocode@example.com", RoleUser)
	revoked, _ := mustUser(t, s, "revoked@example.com", RoleUser)
	var revokedID int64
	for _, u := range []Principal{noBots, pro, paused, revoked} {
		c, err := s.CreateCode(u.UserID, "bot", KindBot)
		if err != nil {
			t.Fatal(err)
		}
		if u.UserID == revoked.UserID {
			revokedID = c.ID
		}
	}
	if err := s.RevokeExtensionCode(revoked.UserID, revokedID); err != nil {
		t.Fatal(err)
	}
	for _, u := range []Principal{noBots, paused, noCode, revoked} {
		setPlanForTest(t, s, u.UserID, "live", nil)
	}
	if _, err := s.db.Exec(`INSERT INTO bot_settings (user_id, paused, updated_at) VALUES (?, 1, 1)`, paused.UserID); err != nil {
		t.Fatal(err)
	}
	got, err := s.BotPauseCandidates()
	if err != nil || len(got) != 1 || got[0] != noBots.UserID {
		t.Fatalf("candidates %v %v, want [%d]", got, err, noBots.UserID)
	}
}

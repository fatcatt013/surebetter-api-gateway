package accounts

import (
	"context"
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

// A row whose expiry fails does not stop the pass or skip AccessChanged for the rows already committed.
func TestExpireDue_BadRowDoesNotStopThePass(t *testing.T) {
	s, clk, rec := newTestService(t)
	a, _ := mustUser(t, s, "a@example.com", RoleUser)
	bad, _ := mustUser(t, s, "bad@example.com", RoleUser)
	c, _ := mustUser(t, s, "c@example.com", RoleUser)
	until := clk.now().Add(time.Hour).UnixMilli()
	for _, u := range []Principal{a, bad, c} {
		setPlanForTest(t, s, u.UserID, "live", &until)
	}
	if _, err := s.db.Exec(fmt.Sprintf(`CREATE TRIGGER fail_expiry BEFORE INSERT ON subscription_events
		WHEN NEW.kind = 'expired' AND NEW.user_id = %d BEGIN SELECT RAISE(ABORT, 'boom'); END`, bad.UserID)); err != nil {
		t.Fatal(err)
	}
	clk.advance(2 * time.Hour)
	users, err := s.ExpireDue()
	if err == nil {
		t.Fatal("want the per-row error returned")
	}
	if len(users) != 2 {
		t.Fatalf("users %v, want a and c", users)
	}
	rec.mu.Lock()
	access := append([]int64(nil), rec.access...)
	rec.mu.Unlock()
	if len(access) != 2 {
		t.Fatalf("AccessChanged %v, want 2 users", access)
	}
	var ended int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND ended_at IS NULL`, bad.UserID).Scan(&ended); err != nil || ended != 1 {
		t.Fatalf("bad row should stay current: %d %v", ended, err)
	}
}

func TestEndReason(t *testing.T) {
	v := func(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }
	none := sql.NullInt64{}
	cases := []struct {
		name        string
		stored      string
		end, cancel sql.NullInt64
		want        string
	}{
		{"free", StateFree, v(5), none, "Free time ended"},
		{"usual cancel", StateActive, v(100), v(100), "Cancelled at period end"},
		{"cancel before end", StateActive, v(200), v(100), "Cancelled at period end"},
		{"no period end", StateActive, none, none, "No period end"},
		{"grace over", StateActive, v(100), none, "Grace period ended"},
		{"cancel later than end, grace over", StateActive, v(100), v(100 + 1_000_000_000), "Grace period ended"},
	}
	now := int64(100 + 1_000_000)
	for _, c := range cases {
		if got := endReason(c.stored, c.end, c.cancel, now); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// expireOne skips a row that changed since the scan (renewed: updated_at moved).
func TestExpireOne_SkipsRowChangedSinceScan(t *testing.T) {
	s, clk, _ := newTestService(t)
	u, _ := mustUser(t, s, "chg@example.com", RoleUser)
	until := clk.now().Add(time.Hour).UnixMilli()
	setPlanForTest(t, s, u.UserID, "live", &until)
	var id int64
	var upd int64
	if err := s.db.QueryRow(`SELECT id, updated_at FROM subscriptions WHERE user_id = ? AND ended_at IS NULL`, u.UserID).Scan(&id, &upd); err != nil {
		t.Fatal(err)
	}
	clk.advance(2 * time.Hour)
	// renewed after the scan
	if _, err := s.db.Exec(`UPDATE subscriptions SET current_period_end = NULL, updated_at = updated_at + 1 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	ended, err := s.expireOne(id, u.UserID, "chg@example.com", "Free time ended", upd)
	if err != nil || ended {
		t.Fatalf("ended %v err %v, want skipped", ended, err)
	}
	var cur int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE id = ? AND ended_at IS NULL`, id).Scan(&cur); err != nil || cur != 1 {
		t.Fatalf("row ended: %d %v", cur, err)
	}
}

func TestExpireDue_GracePath(t *testing.T) {
	s, clk, _ := newTestService(t)
	u, _ := mustUser(t, s, "grace@example.com", RoleUser)
	end := clk.now().Add(time.Hour).UnixMilli()
	if _, err := s.db.Exec(`UPDATE subscriptions SET state = 'active', current_period_end = ?, cancel_at = NULL WHERE user_id = ? AND ended_at IS NULL`, end, u.UserID); err != nil {
		t.Fatal(err)
	}
	clk.advance(time.Hour + 24*time.Hour) // inside the 5-day grace
	if users, err := s.ExpireDue(); err != nil || len(users) != 0 {
		t.Fatalf("inside grace: %v %v", users, err)
	}
	clk.advance(5 * 24 * time.Hour)
	users, err := s.ExpireDue()
	if err != nil || len(users) != 1 {
		t.Fatalf("past grace: %v %v", users, err)
	}
	var detail string
	if err := s.db.QueryRow(`SELECT detail FROM audit_log WHERE action = 'subscription.expired'`).Scan(&detail); err != nil || detail != "Grace period ended" {
		t.Fatalf("detail %q %v", detail, err)
	}
}

// RunSubscriptionSweep sweeps at once, not after the first tick.
func TestRunSubscriptionSweep_FirstPassAtStart(t *testing.T) {
	s, clk, rec := newTestService(t)
	u, _ := mustUser(t, s, "first@example.com", RoleUser)
	until := clk.now().Add(time.Hour).UnixMilli()
	setPlanForTest(t, s, u.UserID, "live", &until)
	clk.advance(2 * time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunSubscriptionSweep(ctx, time.Hour); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		rec.mu.Lock()
		n := len(rec.access)
		rec.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no pass at start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// Two bot codes count once; a paid row past its grace but not yet swept counts as without bots.
func TestBotPauseCandidates_DistinctAndUnsweptExpired(t *testing.T) {
	s, clk, _ := newTestService(t)
	two, _ := mustUser(t, s, "two@example.com", RoleUser)
	stale, _ := mustUser(t, s, "stale@example.com", RoleUser)
	ok, _ := mustUser(t, s, "ok@example.com", RoleUser)
	for _, u := range []Principal{two, stale, ok} {
		if _, err := s.CreateCode(u.UserID, "bot", KindBot); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateCode(two.UserID, "bot2", KindBot); err != nil {
		t.Fatal(err)
	}
	setPlanForTest(t, s, two.UserID, "live", nil)
	end := clk.now().Add(time.Hour).UnixMilli()
	for _, u := range []int64{stale.UserID, ok.UserID} {
		if _, err := s.db.Exec(`UPDATE subscriptions SET state = 'active', current_period_end = ? WHERE user_id = ? AND ended_at IS NULL`, end, u); err != nil {
			t.Fatal(err)
		}
	}
	clk.advance(30 * 24 * time.Hour)
	if _, err := s.db.Exec(`UPDATE subscriptions SET current_period_end = ? WHERE user_id = ?`, clk.now().Add(time.Hour).UnixMilli(), ok.UserID); err != nil {
		t.Fatal(err)
	}
	got, err := s.BotPauseCandidates()
	if err != nil || len(got) != 2 {
		t.Fatalf("candidates %v %v", got, err)
	}
	want := map[int64]bool{two.UserID: true, stale.UserID: true}
	for _, id := range got {
		if !want[id] {
			t.Fatalf("unexpected %d in %v", id, got)
		}
	}
}

func TestRepairMissingSubscriptions(t *testing.T) {
	s, _, conns := newTestService(t)
	lost, _ := mustUser(t, s, "lost@example.com", RoleUser)
	ended, _ := mustUser(t, s, "ended@example.com", RoleUser)
	ok, _ := mustUser(t, s, "ok@example.com", RoleUser)
	gone, _ := mustUser(t, s, "gone@example.com", RoleUser)
	selfie, _ := mustUser(t, s, "selfie@example.com", RoleUser) // its invite is unlinked below: a self sign-up
	setPlanForTest(t, s, ended.UserID, "", nil)                 // free time removed: an ended row stays
	if _, err := s.db.Exec(`UPDATE invites SET used_by = NULL WHERE used_by = ?`, selfie.UserID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{lost.UserID, gone.UserID, selfie.UserID} {
		if _, err := s.db.Exec(`DELETE FROM subscription_events WHERE user_id = ?; DELETE FROM subscriptions WHERE user_id = ?`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`UPDATE users SET deleted_at = 1 WHERE id = ?`, gone.UserID); err != nil {
		t.Fatal(err)
	}
	count := func(uid int64) (n int) {
		s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ?`, uid).Scan(&n)
		return
	}
	n, err := s.RepairMissingSubscriptions()
	if err != nil || n != 1 {
		t.Fatalf("repaired %d, %v", n, err)
	}
	var slug, state, source string
	var end sql.NullInt64
	if err := s.db.QueryRow(`SELECT p.slug, s.state, s.source, s.current_period_end FROM subscriptions s JOIN plans p ON p.id = s.plan_id
		WHERE s.user_id = ? AND s.ended_at IS NULL`, lost.UserID).Scan(&slug, &state, &source, &end); err != nil ||
		slug != "pro" || state != StateFree || source != SourceInvite || end.Valid {
		t.Fatalf("row: %s %s %s %v %v", slug, state, source, end, err)
	}
	var ev, au int
	s.db.QueryRow(`SELECT COUNT(*) FROM subscription_events WHERE user_id = ? AND kind = 'created'`, lost.UserID).Scan(&ev)
	s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'subscription.repaired' AND target_id = ? AND actor_kind = 'system'`, lost.UserID).Scan(&au)
	if ev != 1 || au != 1 {
		t.Fatalf("events %d audit %d", ev, au)
	}
	if count(selfie.UserID) != 0 {
		t.Fatalf("self sign-up repaired: %d", count(selfie.UserID))
	}
	if count(ended.UserID) != 1 || count(ok.UserID) != 1 || count(gone.UserID) != 0 {
		t.Fatalf("others touched: ended %d ok %d deleted %d", count(ended.UserID), count(ok.UserID), count(gone.UserID))
	}
	if n, err := s.RepairMissingSubscriptions(); err != nil || n != 0 || count(lost.UserID) != 1 {
		t.Fatalf("second run: %d %v", n, err)
	}
	if access := conns.access; len(access) != 1 || access[0] != lost.UserID {
		t.Fatalf("AccessChanged: %v", access)
	}
}

func TestRunSubscriptionSweep_RepairsAtStart(t *testing.T) {
	s, _, _ := newTestService(t)
	lost, _ := mustUser(t, s, "lost@example.com", RoleUser)
	if _, err := s.db.Exec(`DELETE FROM subscription_events WHERE user_id = ?; DELETE FROM subscriptions WHERE user_id = ?`, lost.UserID, lost.UserID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunSubscriptionSweep(ctx, time.Hour); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var n int
		s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ?`, lost.UserID).Scan(&n)
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not repaired at start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

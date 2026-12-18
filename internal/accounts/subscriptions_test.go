package accounts

import (
	"database/sql"
	"testing"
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

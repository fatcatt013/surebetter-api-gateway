package accounts

import (
	"encoding/json"
	"testing"
)

func TestTeam_RolesAndTheLastOwner(t *testing.T) {
	s, _, _ := newTestService(t)
	api := newAPI(t, s)
	ownerID, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	_, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	custID, _ := staffUser(t, s, "cust@example.com", "")
	if code, _ := api.call(newClient(), "GET", "/api/admin/team", nil, admin); code != 403 {
		t.Fatalf("admin on team: %d", code)
	}
	for i, c := range []struct {
		method, path string
		body         any
		want         int
		err          string
	}{
		{"POST", "/api/admin/team", map[string]any{"email": "nobody@example.com", "role": "support"}, 404, "not_found"},
		{"POST", "/api/admin/team", map[string]any{"email": "Cust@Example.com", "role": "boss"}, 400, "invalid_role"},
		{"POST", "/api/admin/team", map[string]any{"email": "Cust@Example.com", "role": "support"}, 201, ""},
		{"POST", "/api/admin/team", map[string]any{"email": "cust@example.com", "role": "admin"}, 409, "already_staff"},
		{"PUT", "/api/admin/team/" + itoa(ownerID), map[string]any{"role": "admin"}, 409, "last_owner"},
		{"PUT", "/api/admin/team/" + itoa(custID), map[string]any{"role": "owner"}, 204, ""},
		{"PUT", "/api/admin/team/" + itoa(ownerID), map[string]any{"role": ""}, 400, "invalid_role"},
		{"PUT", "/api/admin/team/" + itoa(ownerID), map[string]any{"staff_role": "support"}, 400, "invalid_role"},
		{"PUT", "/api/admin/team/" + itoa(ownerID), map[string]any{}, 400, "invalid_role"},
		{"DELETE", "/api/admin/team/" + itoa(ownerID), nil, 204, ""},
	} {
		code, b := api.call(newClient(), c.method, c.path, c.body, owner)
		if code != c.want || (c.err != "" && obj(t, b)["error"] != c.err) {
			t.Fatalf("call %d %s %s: %d %s, want %d %s", i, c.method, c.path, code, b, c.want, c.err)
		}
	}
	var role, legacy string
	s.db.QueryRow(`SELECT COALESCE(staff_role, ''), role FROM users WHERE id = ?`, custID).Scan(&role, &legacy)
	if role != StaffOwner || legacy != RoleAdmin {
		t.Fatalf("promoted: %s %s", role, legacy)
	}
	s.db.QueryRow(`SELECT COALESCE(staff_role, ''), role FROM users WHERE id = ?`, ownerID).Scan(&role, &legacy)
	if role != "" || legacy != RoleUser {
		t.Fatalf("removed: %q %s", role, legacy)
	}
	team, err := s.ListTeam()
	if b, _ := json.Marshal(team); err != nil || len(team) != 2 {
		t.Fatalf("team: %s %v", b, err)
	}
	if got := staffAudit(t, s); got != "owner@example.com:team.member_added:cust@example.com:Support:185.62.40.xx | "+
		"owner@example.com:team.role_changed:cust@example.com:Support → Owner:185.62.40.xx | "+
		"owner@example.com:team.member_removed:owner@example.com:Owner → None:185.62.40.xx" {
		t.Fatalf("audit: %s", got)
	}
}

func TestTeam_CannotDisableTheLastOwner(t *testing.T) {
	s, _, _ := newTestService(t)
	a, _ := staffUser(t, s, "a@example.com", StaffOwner)
	b, _ := staffUser(t, s, "b@example.com", StaffOwner)
	if err := s.SetDisabled(a, b, true); err != nil {
		t.Fatal(err)
	}
	// b is now disabled; a is the only enabled owner, and a disabling owner a (by another admin id) is refused.
	if err := s.SetDisabled(b, a, true); err != ErrLastOwner {
		t.Fatalf("disable last owner: %v", err)
	}
	// demoting a (the last enabled owner) is refused although b exists, disabled
	if err := s.SetStaffRole(Actor{ID: a, Email: "a@example.com", Role: StaffOwner}, a, StaffAdmin); err != ErrLastOwner {
		t.Fatalf("demote: %v", err)
	}
}

func TestTeam_AdminInvitesNeedTheTeamPermission(t *testing.T) {
	s, _, _ := newTestService(t)
	api := newAPI(t, s)
	_, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	_, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	if code, b := api.call(newClient(), "POST", "/api/admin/invites", map[string]any{"role": "admin"}, admin); code != 403 {
		t.Fatalf("admin invites admin: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "POST", "/api/admin/invites", map[string]any{"role": "user"}, admin); code != 201 {
		t.Fatalf("admin invites user: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "POST", "/api/admin/invites", map[string]any{"role": "admin"}, owner); code != 201 {
		t.Fatalf("owner invites admin: %d %s", code, b)
	}
}

func TestTeam_AddRefusesDisabledAccount(t *testing.T) {
	s, _, _ := newTestService(t)
	api := newAPI(t, s)
	_, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	id, _ := staffUser(t, s, "off@example.com", "")
	if _, err := s.db.Exec(`UPDATE users SET disabled_at = 1 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	code, b := api.call(newClient(), "POST", "/api/admin/team", map[string]any{"email": "off@example.com", "role": "support"}, owner)
	if code != 409 || obj(t, b)["error"] != "user_disabled" {
		t.Fatalf("disabled: %d %s", code, b)
	}
}

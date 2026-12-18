package accounts

import (
	"strings"
	"testing"
)

// staffAudit is the staff audit rows as "actor:action:label:detail:ip", oldest first.
func staffAudit(t *testing.T, s *Service) string {
	t.Helper()
	var got string
	if err := s.db.QueryRow(`SELECT COALESCE(group_concat(actor_email || ':' || action || ':' || target_label || ':' || detail || ':' || ip, ' | '), '')
		FROM (SELECT * FROM audit_log WHERE actor_kind = 'staff' ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAdmin_OldRoutesFollowStaffRoles(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	ownerID, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	adminID, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	custID, _ := staffUser(t, s, "cust@example.com", "")
	cust := "/api/admin/users/" + itoa(custID)
	for i, c := range []struct {
		hdr          map[string]string
		method, path string
		body         any
		want         int
	}{
		{support, "GET", "/api/admin/users", nil, 200},
		{support, "GET", "/api/admin/invites", nil, 403},
		{support, "POST", "/api/admin/invites", map[string]any{}, 403},
		{support, "POST", cust + "/disable", map[string]any{}, 403},
		{support, "POST", cust + "/reset", map[string]any{}, 201},
		{admin, "POST", "/api/admin/invites", map[string]any{}, 201},
		{admin, "POST", "/api/admin/users/" + itoa(ownerID) + "/disable", map[string]any{}, 403},
		{admin, "POST", cust + "/disable", map[string]any{"reason": strings.Repeat("x", 501)}, 400},
		{admin, "POST", cust + "/disable", map[string]any{"reason": "Chargeback"}, 204},
		{admin, "POST", cust + "/enable", map[string]any{}, 204},
		{owner, "POST", "/api/admin/users/" + itoa(adminID) + "/disable", map[string]any{}, 204},
	} {
		if code, b := a.call(newClient(), c.method, c.path, c.body, c.hdr); code != c.want {
			t.Fatalf("call %d %s %s: %d %s, want %d", i, c.method, c.path, code, b, c.want)
		}
	}
	want := "support@example.com:user.password_reset_sent:cust@example.com:Code issued:185.62.40.xx | " +
		"admin@example.com:invite.created:User invite::185.62.40.xx | " +
		"admin@example.com:user.disabled:cust@example.com:Chargeback:185.62.40.xx | " +
		"admin@example.com:user.enabled:cust@example.com::185.62.40.xx | " +
		"owner@example.com:user.disabled:admin@example.com::185.62.40.xx"
	if got := staffAudit(t, s); got != want {
		t.Fatalf("audit:\n%s\nwant\n%s", got, want)
	}
}

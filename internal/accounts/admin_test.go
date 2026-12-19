package accounts

import (
	"slices"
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
		"admin@example.com:invite.created:User invite:Pro · free without end:185.62.40.xx | " +
		"admin@example.com:user.disabled:cust@example.com:Chargeback:185.62.40.xx | " +
		"admin@example.com:user.enabled:cust@example.com::185.62.40.xx | " +
		"owner@example.com:user.disabled:admin@example.com::185.62.40.xx"
	if got := staffAudit(t, s); got != want {
		t.Fatalf("audit:\n%s\nwant\n%s", got, want)
	}
}

func TestAdmin_CustomerActions(t *testing.T) {
	s, _, rec := newTestService(t)
	a := newAPI(t, s)
	_, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	custID, custHdr := staffUser(t, s, "cust@example.com", "")
	code, err := s.CreateCode(custID, "Laptop", KindExtension)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/admin/customers/" + itoa(custID)
	liveID, _ := planIDBySlug(s.db, "live")
	for i, c := range []struct {
		hdr          map[string]string
		method, path string
		body         any
		want         int
	}{
		{support, "POST", base + "/grant", map[string]any{"duration": "7d"}, 403},
		{admin, "POST", base + "/change-plan", map[string]any{"plan_id": liveID}, 200},
		{admin, "POST", base + "/grant", map[string]any{"duration": "7d"}, 409}, // free without end: nothing to grant
		{admin, "POST", base + "/remove-free", map[string]any{}, 204},
		{admin, "POST", base + "/grant", map[string]any{"duration": "7d", "plan_id": liveID, "note": "Trial extension"}, 200},
		{support, "POST", base + "/reset", map[string]any{}, 201},
		{support, "DELETE", base + "/codes/" + itoa(code.ID), nil, 403},
		{admin, "DELETE", base + "/codes/" + itoa(code.ID), nil, 204},
		{admin, "DELETE", base + "/codes/" + itoa(code.ID), nil, 404},
		{support, "POST", base + "/signout", map[string]any{}, 200},
		{admin, "POST", base + "/disable", map[string]any{"reason": "Fraud"}, 204},
		{admin, "POST", "/api/admin/customers/999/grant", map[string]any{"duration": "7d", "plan_id": liveID}, 404},
	} {
		if got, b := a.call(newClient(), c.method, c.path, c.body, c.hdr); got != c.want {
			t.Fatalf("call %d %s %s: %d %s, want %d", i, c.method, c.path, got, b, c.want)
		}
	}
	if got, _ := a.call(newClient(), "GET", "/api/auth/me", nil, custHdr); got != 401 {
		t.Fatalf("customer session after sign out: %d", got)
	}
	rec.mu.Lock()
	sessions, codes := len(rec.sessions), slices.Clone(rec.codes)
	rec.mu.Unlock()
	if sessions != 1 || !slices.Equal(codes, []int64{code.ID}) {
		t.Fatalf("closed sessions %d, codes %v", sessions, codes)
	}
	var actions string
	s.db.QueryRow(`SELECT group_concat(action, ' ') FROM (SELECT action FROM audit_log WHERE actor_kind = 'staff' ORDER BY id)`).Scan(&actions)
	if actions != "subscription.plan_changed subscription.free_removed subscription.granted user.password_reset_sent code.revoked user.signed_out user.disabled" {
		t.Fatalf("audit: %s", actions)
	}
}

package accounts

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCan_MockupRoleMatrix(t *testing.T) {
	all := []Permission{PermCustomersView, PermResets, PermNotes, PermSubscriptions, PermPayments, PermPlans, PermDisable, PermInvites, PermTeam}
	want := map[string]map[Permission]bool{
		StaffOwner:   {PermCustomersView: true, PermResets: true, PermNotes: true, PermSubscriptions: true, PermPayments: true, PermPlans: true, PermDisable: true, PermInvites: true, PermTeam: true},
		StaffAdmin:   {PermCustomersView: true, PermResets: true, PermNotes: true, PermSubscriptions: true, PermPayments: true, PermPlans: true, PermDisable: true, PermInvites: true},
		StaffSupport: {PermCustomersView: true, PermResets: true, PermNotes: true},
		"":           {},
		"boss":       {},
	}
	for role, perms := range want {
		for _, p := range all {
			if got := Can(role, p); got != perms[p] {
				t.Errorf("Can(%q, %s) = %v", role, p, got)
			}
		}
	}
	for staff, want := range map[string]string{StaffOwner: RoleAdmin, StaffAdmin: RoleAdmin, StaffSupport: RoleUser, "": RoleUser} {
		if got := legacyRole(staff); got != want {
			t.Errorf("legacyRole(%q) = %s", staff, got)
		}
	}
}

func TestRequireStaff(t *testing.T) {
	s, _, _ := newTestService(t)
	srv := httptest.NewServer(s.RequireStaff(PermPlans, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	t.Cleanup(srv.Close)
	get := func(hdr map[string]string) int {
		t.Helper()
		req, _ := http.NewRequest("GET", srv.URL, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for staff, want := range map[string]int{StaffOwner: 204, StaffAdmin: 204, StaffSupport: 403, "": 403} {
		_, hdr := staffUser(t, s, "u-"+staff+"@example.com", staff)
		if got := get(hdr); got != want {
			t.Errorf("%q: %d, want %d", staff, got, want)
		}
	}
	if got := get(nil); got != 401 {
		t.Errorf("anonymous: %d", got)
	}
}

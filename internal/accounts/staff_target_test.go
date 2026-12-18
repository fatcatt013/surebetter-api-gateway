package accounts

import (
	"testing"
	"time"
)

func TestStaffTarget_OnlyOwnerActsOnStaff(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	ownerID, owner := staffUser(t, s, "owner@example.com", StaffOwner)
	adminID, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	custID, _ := staffUser(t, s, "cust@example.com", "")
	liveID, _ := planIDBySlug(s.db, "live")
	setPlanForTest(t, s, ownerID, "live", nil)
	setPlanForTest(t, s, adminID, "live", nil)
	ownerCode, err := s.CreateCode(ownerID, "Bot", KindBot)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		hdr          map[string]string
		method, path string
		body         any
		want         int
	}{
		{support, "POST", "/api/admin/users/" + itoa(ownerID) + "/reset", map[string]any{}, 403},
		{admin, "POST", "/api/admin/users/" + itoa(ownerID) + "/reset", map[string]any{}, 403},
		{support, "POST", "/api/admin/customers/" + itoa(ownerID) + "/reset", map[string]any{}, 403},
		{admin, "POST", "/api/admin/customers/" + itoa(ownerID) + "/reset", map[string]any{}, 403},
		{admin, "POST", "/api/admin/customers/" + itoa(ownerID) + "/remove-free", map[string]any{}, 403},
		{admin, "POST", "/api/admin/customers/" + itoa(ownerID) + "/grant", map[string]any{"duration": "7d"}, 403},
		{admin, "POST", "/api/admin/customers/" + itoa(adminID) + "/change-plan", map[string]any{"plan_id": liveID}, 400}, // self
		{support, "POST", "/api/admin/customers/" + itoa(adminID) + "/signout", map[string]any{}, 403},
		{admin, "POST", "/api/admin/customers/" + itoa(ownerID) + "/signout", map[string]any{}, 403},
		{admin, "DELETE", "/api/admin/customers/" + itoa(ownerID) + "/codes/" + itoa(ownerCode.ID), nil, 403},
		{admin, "POST", "/api/admin/customers/" + itoa(adminID) + "/grant", map[string]any{"duration": "7d"}, 400},      // self
		{admin, "POST", "/api/admin/customers/" + itoa(adminID) + "/reset", map[string]any{}, 400},                      // self
		{owner, "POST", "/api/admin/customers/" + itoa(adminID) + "/grant", map[string]any{"duration": "forever"}, 409}, // allowed; free without end
		{owner, "POST", "/api/admin/customers/" + itoa(adminID) + "/reset", map[string]any{}, 201},
		{admin, "POST", "/api/admin/customers/" + itoa(custID) + "/reset", map[string]any{}, 201},
		{support, "POST", "/api/admin/customers/" + itoa(custID) + "/signout", map[string]any{}, 200},
		{owner, "POST", "/api/admin/customers/" + itoa(adminID) + "/signout", map[string]any{}, 200},
	} {
		if code, b := a.call(newClient(), c.method, c.path, c.body, c.hdr); code != c.want {
			t.Fatalf("call %d %s %s: %d %s, want %d", i, c.method, c.path, code, b, c.want)
		}
	}
	// the Owner's login was never reset: no reset code row for the Owner
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM reset_codes WHERE user_id = ?`, ownerID).Scan(&n)
	if n != 0 {
		t.Fatalf("owner has %d reset codes", n)
	}
}

func TestGrantUntil_ClampsMonthEnd(t *testing.T) {
	ms := func(y int, m time.Month, d int) int64 { return time.Date(y, m, d, 10, 0, 0, 0, time.UTC).UnixMilli() }
	for _, c := range []struct {
		from int64
		d    string
		want time.Time
	}{
		{ms(2027, 1, 31), "1m", time.Date(2027, 2, 28, 10, 0, 0, 0, time.UTC)},
		{ms(2028, 1, 31), "1m", time.Date(2028, 2, 29, 10, 0, 0, 0, time.UTC)},
		{ms(2026, 11, 30), "3m", time.Date(2027, 2, 28, 10, 0, 0, 0, time.UTC)},
		{ms(2026, 12, 18), "1m", time.Date(2027, 1, 18, 10, 0, 0, 0, time.UTC)},
		{ms(2026, 12, 18), "7d", time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)},
	} {
		got, err := grantUntil(c.from, c.d)
		if err != nil || got == nil || *got != c.want.UnixMilli() {
			t.Fatalf("grantUntil(%v,%s) = %v %v, want %v", time.UnixMilli(c.from).UTC(), c.d, got, err, c.want)
		}
	}
}

func TestUntilLabel_Prague(t *testing.T) {
	// 23:30 UTC on 11 Dec is already 12 Dec in Prague
	got := untilLabel(time.Date(2026, 12, 11, 23, 30, 0, 0, time.UTC).UnixMilli())
	if got != "until 2026-12-12" {
		t.Fatalf("got %q", got)
	}
}

package accounts

import (
	"testing"
	"time"
)

func TestOverview_SignupsFunnelAndAttention(t *testing.T) {
	s, clk, _ := newTestService(t)
	testActor(t, s)                             // admin@example.com, created at T0
	mustUser(t, s, "old@example.com", RoleUser) // T0
	clk.advance(40 * 24 * time.Hour)
	now := s.nowMs()
	h := func(n int) *int64 { v := now + int64(n)*3_600_000; return &v }
	one, _ := mustUser(t, s, "one@example.com", RoleUser)
	two, _ := mustUser(t, s, "two@example.com", RoleUser)
	three, _ := mustUser(t, s, "three@example.com", RoleUser)
	off, _ := mustUser(t, s, "off@example.com", RoleUser)
	setPlanForTest(t, s, one.UserID, "live", h(47))
	setPlanForTest(t, s, two.UserID, "pro", h(24))
	setPlanForTest(t, s, three.UserID, "pro", h(49)) // beyond 48 h
	setPlanForTest(t, s, off.UserID, "pro", h(10))   // disabled: left out
	for _, q := range []struct {
		sql string
		id  int64
	}{
		{`UPDATE users SET onboarded_at = 1 WHERE id = ?`, one.UserID},
		{`UPDATE users SET email_verified_at = NULL WHERE id = ?`, three.UserID},
		{`UPDATE users SET disabled_at = 1 WHERE id = ?`, off.UserID},
	} {
		if _, err := s.db.Exec(q.sql, q.id); err != nil {
			t.Fatal(err)
		}
	}
	o, err := s.Overview("")
	if err != nil {
		t.Fatal(err)
	}
	if o.Range != "30d" || o.Signups != 4 || o.SignupsPrev != 2 || o.Funnel != (Funnel{SignedUp: 4, Verified: 3, Onboarded: 1}) {
		t.Fatalf("overview = %+v", o)
	}
	if len(o.Attention) != 2 || o.Attention[0].Email != "two@example.com" || o.Attention[1].Email != "one@example.com" ||
		o.Attention[0].Kind != "free_ending" || o.Attention[0].Detail != "Pro · free time ends" || o.Attention[1].Detail != "Live · free time ends" ||
		o.Attention[0].At != *h(24) || o.Attention[0].UserID != two.UserID {
		t.Fatalf("attention = %+v", o.Attention)
	}
	if n, err := s.Attention(); err != nil || n != 2 {
		t.Fatalf("Attention() = %d %v", n, err)
	}
	if o, _ := s.Overview("12m"); o.Signups != 6 {
		t.Fatalf("12m signups = %d, want 6", o.Signups)
	}
	if _, err := s.Overview("1w"); errKey(err) != "field:range" {
		t.Fatalf("range 1w: %v", err)
	}
	clk.advance(25 * time.Hour) // two's free time ended (left out); three now ends within 48 h (in)
	if n, _ := s.Attention(); n != 2 {
		t.Fatalf("after two's end: %d, want 2 (one, three)", n)
	}
}

func TestOverview_DeletedAccountsLeftOut(t *testing.T) {
	s, clk, _ := newTestService(t)
	testActor(t, s)
	clk.advance(40 * 24 * time.Hour)
	now := s.nowMs()
	end := now + 24*3_600_000
	keep, _ := mustUser(t, s, "keep@example.com", RoleUser)
	gone, _ := mustUser(t, s, "gone@example.com", RoleUser)
	setPlanForTest(t, s, keep.UserID, "pro", &end)
	setPlanForTest(t, s, gone.UserID, "pro", &end)
	if _, err := s.db.Exec(`UPDATE users SET onboarded_at = 1 WHERE id IN (?, ?)`, keep.UserID, gone.UserID); err != nil {
		t.Fatal(err)
	}
	before, err := s.Overview("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE users SET deleted_at = ? WHERE id = ?`, now, gone.UserID); err != nil {
		t.Fatal(err)
	}
	o, err := s.Overview("")
	if err != nil {
		t.Fatal(err)
	}
	if o.Signups != before.Signups-1 || o.Funnel.Verified != before.Funnel.Verified-1 || o.Funnel.Onboarded != 1 {
		t.Fatalf("deleted user counted: before %+v, after %+v", before, o)
	}
	if len(before.Attention) != 2 || len(o.Attention) != 1 || o.Attention[0].Email != "keep@example.com" {
		t.Fatalf("attention before %+v after %+v", before.Attention, o.Attention)
	}
}

// A user created exactly at From counts as a signup of this range, not of the previous one.
func TestOverview_RangeEdge(t *testing.T) {
	s, clk, _ := newTestService(t)
	clk.advance(100 * 24 * time.Hour)
	mustUser(t, s, "edge@example.com", RoleUser)
	from, err := overviewFrom("30d", s.nowMs())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE users SET created_at = ?`, from); err != nil {
		t.Fatal(err)
	}
	o, err := s.Overview("30d")
	if err != nil {
		t.Fatal(err)
	}
	if o.From != from || o.Signups != 1 || o.SignupsPrev != 0 {
		t.Fatalf("overview = %+v, want 1 signup, 0 previous", o)
	}
}

func TestOverview_HTTP(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	_, cust := staffUser(t, s, "cust@example.com", "")
	for i, c := range []struct {
		path string
		hdr  map[string]string
		want int
	}{
		{"/api/admin/attention", support, 200},
		{"/api/admin/overview?range=90d", support, 200},
		{"/api/admin/overview?range=bad", support, 400},
		{"/api/admin/attention", cust, 403},
		{"/api/admin/overview", nil, 401},
	} {
		if code, b := a.call(newClient(), "GET", c.path, nil, c.hdr); code != c.want {
			t.Fatalf("case %d %s: %d %s, want %d", i, c.path, code, b, c.want)
		}
	}
	if _, b := a.call(newClient(), "GET", "/api/admin/attention", nil, support); obj(t, b)["count"] != float64(0) {
		t.Fatalf("attention body %s", b)
	}
}

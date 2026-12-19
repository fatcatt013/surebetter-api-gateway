package accounts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMaskIP(t *testing.T) {
	for in, want := range map[string]string{
		"185.62.40.17":          "185.62.40.xx",
		" 10.0.0.1 ":            "10.0.0.xx",
		"2001:db8:1234:5678::1": "2001:db8:1234::xx",
		"::ffff:192.0.2.9":      "192.0.2.xx",
		"":                      "",
		"not an ip":             "",
	} {
		if got := maskIP(in); got != want {
			t.Errorf("maskIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestActorOf(t *testing.T) {
	s, _, _ := newTestService(t)
	id, hdr := staffUser(t, s, "admin@example.com", StaffAdmin)
	srv := httptest.NewServer(s.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ActorOf(r))
	})))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest("GET", srv.URL, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var a Actor
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		t.Fatal(err)
	}
	if a != (Actor{ID: id, Email: "admin@example.com", Role: StaffAdmin, IP: "185.62.40.xx"}) {
		t.Fatalf("actor %+v", a)
	}
}
func auditActions(rows []AuditRow) string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Action)
	}
	return fmt.Sprint(out)
}

func TestAudit_Query(t *testing.T) {
	s, clk, _ := newTestService(t)
	api := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	_, cust := staffUser(t, s, "cust@example.com", "")
	start := clk.now().UnixMilli()
	for _, e := range []AuditEntry{
		{ActorKind: ActorStaff, ActorID: 1, ActorEmail: "lucie@example.com", Action: "user.password_reset_sent", TargetKind: "user", TargetID: 7, TargetLabel: "petr@example.com"},
		{ActorKind: ActorSystem, Action: "subscription.expired", TargetKind: "user", TargetID: 7, TargetLabel: "petr@example.com", Detail: "Free time ended"},
		{ActorKind: ActorWebhook, Action: "payment.failed", TargetKind: "user", TargetID: 8, TargetLabel: "jana@example.com", Detail: "Card declined"},
		{ActorKind: ActorStaff, ActorID: 1, ActorEmail: "lucie@example.com", Action: "plan.updated", TargetKind: "plan", TargetID: 3, TargetLabel: "Pro"},
		{ActorKind: ActorStaff, ActorID: 1, ActorEmail: "lucie@example.com", Action: "settings.updated", TargetKind: "settings", TargetLabel: "Grace period"},
	} {
		clk.advance(time.Minute)
		if err := s.writeAudit(s.db, e); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		f    AuditQuery
		want string
	}{
		{AuditQuery{}, "[settings.updated plan.updated payment.failed subscription.expired user.password_reset_sent]"},
		{AuditQuery{Group: "accounts"}, "[user.password_reset_sent]"},
		{AuditQuery{Group: "settings"}, "[settings.updated]"},
		{AuditQuery{Actor: ActorSystem}, "[subscription.expired]"},
		{AuditQuery{Target: 7}, "[subscription.expired user.password_reset_sent]"},
		{AuditQuery{Q: "DECLINED"}, "[payment.failed]"},
		{AuditQuery{From: start + 2*60_000, To: start + 4*60_000}, "[payment.failed subscription.expired]"},
		{AuditQuery{Limit: 2}, "[settings.updated plan.updated]"},
	} {
		rows, err := s.QueryAudit(c.f)
		if err != nil || auditActions(rows) != c.want {
			t.Errorf("%+v: %s %v, want %s", c.f, auditActions(rows), err, c.want)
		}
	}
	code, b := api.call(newClient(), "GET", "/api/admin/audit?limit=2", nil, support)
	var page struct {
		Rows       []AuditRow `json:"rows"`
		NextBefore int64      `json:"next_before"`
	}
	if code != 200 || json.Unmarshal(b, &page) != nil || len(page.Rows) != 2 || page.NextBefore != page.Rows[1].ID {
		t.Fatalf("page 1: %d %s", code, b)
	}
	code, b = api.call(newClient(), "GET", fmt.Sprintf("/api/admin/audit?limit=2&before=%d", page.NextBefore), nil, support)
	if json.Unmarshal(b, &page); code != 200 || auditActions(page.Rows) != "[payment.failed subscription.expired]" {
		t.Fatalf("page 2: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "GET", "/api/admin/audit?group=money", nil, support); code != 400 || obj(t, b)["field"] != "group" {
		t.Fatalf("bad group: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "GET", "/api/admin/audit?from=yesterday", nil, support); code != 400 || obj(t, b)["error"] != "bad_query" {
		t.Fatalf("bad from: %d %s", code, b)
	}
	for _, qs := range []string{"limit=0", "limit=-3", "from=200&to=100"} {
		if code, b := api.call(newClient(), "GET", "/api/admin/audit?"+qs, nil, support); code != 400 || obj(t, b)["error"] != "bad_query" {
			t.Fatalf("%s: %d %s", qs, code, b)
		}
	}
	// Exactly the last page: 5 rows in pages of 5 have no next_before; 4 in pages of 4 have one.
	code, b = api.call(newClient(), "GET", "/api/admin/audit?limit=5", nil, support)
	if json.Unmarshal(b, &page); code != 200 || len(page.Rows) != 5 || page.NextBefore != 0 {
		t.Fatalf("exact page: %d %s", code, b)
	}
	code, b = api.call(newClient(), "GET", "/api/admin/audit?limit=999", nil, support)
	if json.Unmarshal(b, &page); code != 200 || len(page.Rows) != 5 || page.NextBefore != 0 {
		t.Fatalf("clamped: %d %s", code, b)
	}
	if code, _ := api.call(newClient(), "GET", "/api/admin/audit", nil, cust); code != 403 {
		t.Fatalf("customer: %d", code)
	}
}

func TestAudit_Total(t *testing.T) {
	s, clk, _ := newTestService(t)
	api := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	for i := 0; i < 5; i++ {
		clk.advance(time.Minute)
		e := AuditEntry{ActorKind: ActorSystem, Action: "subscription.expired", TargetKind: "user", TargetID: int64(7 + i%2), TargetLabel: "petr@example.com"}
		if err := s.writeAudit(s.db, e); err != nil {
			t.Fatal(err)
		}
	}
	var page struct {
		Rows       []AuditRow `json:"rows"`
		NextBefore int64      `json:"next_before"`
		Total      int        `json:"total"`
	}
	code, b := api.call(newClient(), "GET", "/api/admin/audit?actor=system&limit=2", nil, support)
	if code != 200 || json.Unmarshal(b, &page) != nil || len(page.Rows) != 2 || page.Total != 5 {
		t.Fatalf("page 1: %d %s", code, b)
	}
	// total ignores before: every matching row, on every page
	code, b = api.call(newClient(), "GET", fmt.Sprintf("/api/admin/audit?actor=system&limit=2&before=%d", page.NextBefore), nil, support)
	if json.Unmarshal(b, &page); code != 200 || len(page.Rows) != 2 || page.Total != 5 {
		t.Fatalf("page 2: %d %s", code, b)
	}
	code, b = api.call(newClient(), "GET", "/api/admin/audit?actor=system&target=7", nil, support)
	if json.Unmarshal(b, &page); code != 200 || len(page.Rows) != 3 || page.Total != 3 {
		t.Fatalf("target: %d %s", code, b)
	}
	if n, err := s.CountAudit(AuditQuery{Actor: ActorWebhook}); err != nil || n != 0 {
		t.Fatalf("webhook count: %d %v", n, err)
	}
	if _, err := s.CountAudit(AuditQuery{Group: "money"}); err == nil {
		t.Fatal("bad group must fail")
	}
}

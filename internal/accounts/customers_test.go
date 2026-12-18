package accounts

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// customerRows is the list as "email:plan:status".
func customerRows(list []CustomerRow) []string {
	var out []string
	for _, c := range list {
		out = append(out, fmt.Sprintf("%s:%s:%s", c.Email, c.PlanName, c.Status))
	}
	return out
}

func TestCustomers_ListWithStatus(t *testing.T) {
	s, clk, _ := newTestService(t)
	api := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	clk.advance(time.Minute)
	live, _ := mustUser(t, s, "live@example.com", RoleUser)
	end := clk.now().Add(time.Hour).UnixMilli()
	setPlanForTest(t, s, live.UserID, "live", &end)
	clk.advance(time.Minute)
	gone, _ := mustUser(t, s, "gone@example.com", RoleUser)
	setPlanForTest(t, s, gone.UserID, "", nil)
	clk.advance(time.Minute)
	if _, err := s.db.Exec(`INSERT INTO users (email, password_hash, role, created_at) VALUES ('raw@example.com', 'x', 'user', ?)`, clk.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListCustomers("", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"raw@example.com::none", "gone@example.com::expired", "live@example.com:Live:free", "support@example.com:Pro:free"}
	if got := customerRows(list); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("list %v\nwant %v", got, want)
	}
	if list[3].StaffRole != StaffSupport || list[2].CurrentPeriodEnd == nil || *list[2].CurrentPeriodEnd != end {
		t.Fatalf("rows: %+v", list)
	}
	clk.advance(2 * time.Hour) // live's free time is over, not yet swept
	code, b := api.call(newClient(), "GET", "/api/admin/customers?q=LIVE&status=expired", nil, support)
	if code != 200 || json.Unmarshal(b, &list) != nil || fmt.Sprint(customerRows(list)) != "[live@example.com:Live:expired]" {
		t.Fatalf("filtered: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "GET", "/api/admin/customers?status=sleeping", nil, support); code != 400 || obj(t, b)["field"] != "status" {
		t.Fatalf("bad status: %d %s", code, b)
	}
}

func TestCustomers_Notes(t *testing.T) {
	s, clk, _ := newTestService(t)
	api := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	custID, cust := staffUser(t, s, "cust@example.com", "")
	path := "/api/admin/customers/" + itoa(custID) + "/notes"
	if code, _ := api.call(newClient(), "POST", path, map[string]any{"body": "x"}, cust); code != 403 {
		t.Fatalf("customer: %d", code)
	}
	if code, b := api.call(newClient(), "POST", path, map[string]any{"body": "  "}, support); code != 400 || obj(t, b)["field"] != "body" {
		t.Fatalf("empty: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "POST", path, map[string]any{"body": strings.Repeat("x", 2001)}, support); code != 400 {
		t.Fatalf("too long: %d %s", code, b)
	}
	code, b := api.call(newClient(), "POST", path, map[string]any{"body": "Called about a refund"}, support)
	if m := obj(t, b); code != 201 || m["author_email"] != "support@example.com" || m["body"] != "Called about a refund" {
		t.Fatalf("note: %d %s", code, b)
	}
	clk.advance(time.Minute)
	api.call(newClient(), "POST", path, map[string]any{"body": "Second"}, support)
	notes, err := s.notes(custID)
	if err != nil || len(notes) != 2 || notes[0].Body != "Second" {
		t.Fatalf("notes newest first: %+v %v", notes, err)
	}
	if got := staffAudit(t, s); !strings.HasPrefix(got, "support@example.com:note.added:cust@example.com:Called about a refund:185.62.40.xx") {
		t.Fatalf("audit: %s", got)
	}
	// A staff member's notes follow the one rule: only an Owner writes on staff.
	adminID, _ := staffUser(t, s, "admin@example.com", StaffAdmin)
	if code, _ := api.call(newClient(), "POST", "/api/admin/customers/"+itoa(adminID)+"/notes", map[string]any{"body": "x"}, support); code != 403 {
		t.Fatalf("note on staff by support: %d", code)
	}
}

func TestCustomers_Detail(t *testing.T) {
	s, _, _ := newTestService(t)
	api := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	a := testActor(t, s)
	custID, _ := staffUser(t, s, "cust@example.com", "")
	if _, err := s.CreateCode(custID, "Laptop", KindExtension); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangePlan(a, custID, planID(t, s, "live"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote(a, custID, "VIP"); err != nil {
		t.Fatal(err)
	}
	code, b := api.call(newClient(), "GET", "/api/admin/customers/"+itoa(custID), nil, support)
	var d CustomerDetail
	if code != 200 || json.Unmarshal(b, &d) != nil {
		t.Fatalf("detail: %d %s", code, b)
	}
	if d.Email != "cust@example.com" || d.Status != StateFree || d.Subscription == nil || d.Subscription.PlanName != "Live" {
		t.Fatalf("head: %+v", d)
	}
	var kinds []string
	for _, e := range d.Timeline {
		kinds = append(kinds, e.Kind+":"+e.ActorEmail)
	}
	if fmt.Sprint(kinds) != "[plan_changed:admin@example.com created:]" {
		t.Fatalf("timeline: %v", kinds)
	}
	if len(d.Sessions) != 1 || len(d.Codes) != 1 || d.Codes[0].Name != "Laptop" || d.BotAgents != 0 || len(d.Terms) != 0 {
		t.Fatalf("sessions %d codes %+v agents %d terms %d", len(d.Sessions), d.Codes, d.BotAgents, len(d.Terms))
	}
	if len(d.Notes) != 1 || d.Notes[0].Body != "VIP" || auditActions(d.Activity) != "[note.added subscription.plan_changed]" {
		t.Fatalf("notes %+v activity %s", d.Notes, auditActions(d.Activity))
	}
	if code, _ := api.call(newClient(), "GET", "/api/admin/customers/999", nil, support); code != 404 {
		t.Fatalf("unknown: %d", code)
	}
}

package accounts

import (
	"encoding/json"
	"fmt"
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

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
	pg, err := s.ListCustomers(CustomerFilter{})
	if err != nil {
		t.Fatal(err)
	}
	list := pg.Rows
	want := []string{"raw@example.com::none", "gone@example.com::expired", "live@example.com:Live:free", "support@example.com:Pro:free"}
	if got := customerRows(list); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("list %v\nwant %v", got, want)
	}
	if list[3].StaffRole != StaffSupport || list[2].CurrentPeriodEnd == nil || *list[2].CurrentPeriodEnd != end {
		t.Fatalf("rows: %+v", list)
	}
	clk.advance(2 * time.Hour) // live's free time is over, not yet swept
	code, b := api.call(newClient(), "GET", "/api/admin/customers?q=LIVE&status=expired", nil, support)
	var page CustomerPage
	if code != 200 || json.Unmarshal(b, &page) != nil || fmt.Sprint(customerRows(page.Rows)) != "[live@example.com:Live:expired]" || page.Total != 1 {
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

func TestCustomers_PagingCountsFilters(t *testing.T) {
	s, clk, _ := newTestService(t)
	api := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	var ids []int64
	for _, e := range []string{"a@example.com", "b@example.com", "c@example.com", "d@example.com"} {
		clk.advance(time.Minute)
		u, _ := mustUser(t, s, e, RoleUser)
		ids = append(ids, u.UserID)
	}
	end := clk.now().Add(time.Hour).UnixMilli()
	setPlanForTest(t, s, ids[0], "live", &end)
	setPlanForTest(t, s, ids[1], "live", &end)
	setPlanForTest(t, s, ids[2], "", nil)
	// a pays 500 per month, b 1000 per quarter, d 400 per month.
	setPlanForTest(t, s, ids[3], "live", &end)
	setPlanForTest(t, s, ids[0], "pro", &end)
	for _, p := range []struct {
		id     int64
		period string
		price  int64
	}{{ids[0], "monthly", 500}, {ids[1], "quarterly", 1000}, {ids[3], "monthly", 400}} {
		if _, err := s.db.Exec(`UPDATE subscriptions SET state = 'active', period = ?, price = ?, current_period_end = ? WHERE user_id = ? AND ended_at IS NULL`,
			p.period, p.price, clk.now().Add(24*time.Hour).UnixMilli(), p.id); err != nil {
			t.Fatal(err)
		}
	}
	get := func(qs string) CustomerPage {
		t.Helper()
		code, b := api.call(newClient(), "GET", "/api/admin/customers"+qs, nil, support)
		var pg CustomerPage
		if code != 200 || json.Unmarshal(b, &pg) != nil {
			t.Fatalf("%s: %d %s", qs, code, b)
		}
		return pg
	}
	pg := get("?limit=2")
	if len(pg.Rows) != 2 || pg.Total < 5 || !pg.Truncated || pg.Rows[0].Email != "d@example.com" {
		t.Fatalf("page 1: %+v", pg)
	}
	if pg.Counts["all"] != pg.Total || pg.Counts[StateActive] != 3 || pg.Counts[StateExpired] != 1 {
		t.Fatalf("counts: %v", pg.Counts)
	}
	if rows := get("?limit=2&offset=2").Rows; len(rows) != 2 || rows[0].Email != "b@example.com" {
		t.Fatalf("page 2: %+v", rows)
	}
	last := get("?limit=200&offset=" + itoa(int64(pg.Total-1)))
	if len(last.Rows) != 1 || last.Truncated {
		t.Fatalf("last: %+v", last)
	}
	// MRR: 500, ROUND(1000 / 3) = 333, 400 (the shared rule), none for the expired one.
	byMail := map[string]int64{}
	for _, c := range get("").Rows {
		byMail[c.Email] = c.MRR
	}
	if byMail["a@example.com"] != 500 || byMail["b@example.com"] != 333 || byMail["d@example.com"] != 400 || byMail["c@example.com"] != 0 {
		t.Fatalf("mrr: %v", byMail)
	}
	// Status filter narrows the rows and total, the counts stay for the chips.
	pg = get("?status=active&limit=1")
	if pg.Total != 3 || len(pg.Rows) != 1 || pg.Counts[StateExpired] != 1 {
		t.Fatalf("status: %+v", pg)
	}
	if pg = get("?period=quarterly"); pg.Total != 1 || pg.Rows[0].Email != "b@example.com" {
		t.Fatalf("period: %+v", pg)
	}
	if pg = get("?plan_id=" + itoa(planID(t, s, "live"))); pg.Total != 2 {
		t.Fatalf("plan: %+v", pg)
	}
	// A whole number also matches the user id.
	if pg = get("?q=" + itoa(ids[2])); len(pg.Rows) == 0 || pg.Rows[0].ID != ids[2] && pg.Rows[len(pg.Rows)-1].ID != ids[2] {
		t.Fatalf("id: %+v", pg)
	}
	for _, qs := range []string{"?limit=0", "?limit=-1", "?limit=x", "?offset=-1", "?plan_id=x"} {
		if code, b := api.call(newClient(), "GET", "/api/admin/customers"+qs, nil, support); code != 400 || obj(t, b)["error"] != "bad_query" {
			t.Fatalf("%s: %d %s", qs, code, b)
		}
	}
	if code, b := api.call(newClient(), "GET", "/api/admin/customers?period=weekly", nil, support); code != 400 || obj(t, b)["field"] != "period" {
		t.Fatalf("period: %d %s", code, b)
	}
}

func TestCustomers_DetailPlanNamesAndLiveSessions(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := testActor(t, s)
	custID, _ := staffUser(t, s, "cust@example.com", "")
	if _, err := s.db.Exec(`INSERT INTO sessions (token_hash, user_id, created_at, last_seen_at, expires_at) VALUES ('dead', ?, 1, 1, ?)`,
		custID, clk.now().UnixMilli()-1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangePlan(a, custID, planID(t, s, "live"), ""); err != nil {
		t.Fatal(err)
	}
	d, err := s.Customer(custID)
	if err != nil {
		t.Fatal(err)
	}
	var det map[string]any
	if json.Unmarshal(d.Timeline[0].Detail, &det) != nil || d.Timeline[0].Kind != "plan_changed" || det["from_name"] != "Pro" || det["to_name"] != "Live" {
		t.Fatalf("timeline: %+v %v", d.Timeline[0], det)
	}
	if len(d.Sessions) != 1 {
		t.Fatalf("expired session listed: %+v", d.Sessions)
	}
}

func TestCustomers_SortByLastSeenAndCreatedPlanName(t *testing.T) {
	s, clk, _ := newTestService(t)
	pa, _ := mustUser(t, s, "a@example.com", RoleUser)
	clk.advance(time.Minute)
	pb, _ := mustUser(t, s, "b@example.com", RoleUser)
	clk.advance(time.Minute)
	mustUser(t, s, "c@example.com", RoleUser)
	if _, err := s.db.Exec(`UPDATE users SET last_seen_at = NULL WHERE id = ?`, pb.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE users SET last_seen_at = ? WHERE id = ?`, s.nowMs()+3_600_000, pa.UserID); err != nil {
		t.Fatal(err)
	}
	emails := func(f CustomerFilter) string {
		t.Helper()
		page, err := s.ListCustomers(f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range page.Rows {
			out = append(out, r.Email)
		}
		return strings.Join(out, ",")
	}
	if got := emails(CustomerFilter{Sort: "last_seen"}); got != "a@example.com,c@example.com,b@example.com" {
		t.Fatalf("last_seen order = %s", got)
	}
	if got := emails(CustomerFilter{}); got != "c@example.com,b@example.com,a@example.com" {
		t.Fatalf("default order = %s", got)
	}
	if got := emails(CustomerFilter{Sort: "created"}); got != "c@example.com,b@example.com,a@example.com" {
		t.Fatalf("created order = %s", got)
	}
	if _, err := s.ListCustomers(CustomerFilter{Sort: "email"}); errKey(err) != "field:sort" {
		t.Fatalf("sort=email: %v", err)
	}
	d, err := s.Customer(pa.UserID)
	if err != nil {
		t.Fatal(err)
	}
	var created string
	for _, e := range d.Timeline {
		if e.Kind == "created" {
			created = string(e.Detail)
		}
	}
	if !strings.Contains(created, `"plan_name":"Pro"`) {
		t.Fatalf("created detail = %s, want plan_name Pro", created)
	}
}

func TestCustomer_BotsPause(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "b@example.com", RoleUser)
	if d, err := s.Customer(p.UserID); err != nil || d.BotsPaused || d.BotsPausedReason != "" {
		t.Fatalf("no bot settings: %+v %v", d.BotsPaused, err)
	}
	if _, err := s.db.Exec(`INSERT INTO bot_settings (user_id, paused, paused_reason, updated_at) VALUES (?, 1, 'Plan ended', 1)`, p.UserID); err != nil {
		t.Fatal(err)
	}
	if d, err := s.Customer(p.UserID); err != nil || !d.BotsPaused || d.BotsPausedReason != "Plan ended" {
		t.Fatalf("paused: %+v %q %v", d.BotsPaused, d.BotsPausedReason, err)
	}
}

package accounts

import (
	"encoding/json"
	"fmt"
	"testing"
)

// planRow is a plan as "slug:sort:popular:monthly:quarterly:subscribers:trialing:mrr:entitlements".
func planRow(p PlanView) string {
	q := "-"
	if p.PriceQuarterly != nil {
		q = fmt.Sprint(*p.PriceQuarterly)
	}
	return fmt.Sprintf("%s:%d:%v:%d:%s:%d:%d:%d:%v", p.Slug, p.SortOrder, p.MostPopular, p.PriceMonthly, q, p.Subscribers, p.Trialing, p.MRR, p.Entitlements.Keys())
}

func TestPlans_ListWithCounts(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := newAPI(t, s)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	_, cust := staffUser(t, s, "cust@example.com", "")
	paid, _ := mustUser(t, s, "paid@example.com", RoleUser)
	setPlanForTest(t, s, paid.UserID, "", nil)
	if _, err := s.db.Exec(`INSERT INTO subscriptions (user_id, plan_id, period, price, state, source, started_at, current_period_end, updated_at)
		SELECT ?, id, 'quarterly', 5070, 'active', 'self', 1, ?, 1 FROM plans WHERE slug = 'live'`, paid.UserID, clk.now().AddDate(0, 3, 0).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	code, b := a.call(newClient(), "GET", "/api/admin/plans", nil, support)
	var list []PlanView
	if code != 200 || json.Unmarshal(b, &list) != nil || len(list) != 3 {
		t.Fatalf("plans: %d %s", code, b)
	}
	want := []string{
		"prematch:1:false:990:2520:0:0:0:[arbs_prematch value_bets extension telegram_alerts]",
		"live:2:true:1990:5070:1:0:1690:[arbs_prematch arbs_live value_bets extension telegram_alerts]",
		"pro:3:false:3990:10170:2:0:0:[arbs_prematch arbs_live value_bets extension telegram_alerts bots statistics]",
	}
	for i, p := range list {
		if got := planRow(p); got != want[i] {
			t.Errorf("plan %d: %s\nwant      %s", i, got, want[i])
		}
	}
	if list[0].TrialDays != 8 || list[0].TrialPrice != 99 || list[0].Visibility != "public" || list[0].Name != "Prematch" {
		t.Errorf("prematch trial/visibility: %+v", list[0])
	}
	if code, _ := a.call(newClient(), "GET", "/api/admin/plans", nil, cust); code != 403 {
		t.Fatalf("customer: %d", code)
	}
}

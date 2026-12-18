package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

func weekendInput() PlanInput {
	q := int64(1500)
	return PlanInput{Name: "Weekend Pro", PriceMonthly: 590, PriceQuarterly: &q, TrialDays: 10, TrialPrice: 49,
		Entitlements: []string{"arbs_prematch", "bots"}}
}

func TestPlans_CreateValidatesAndMakesSlugs(t *testing.T) {
	s, _, _ := newTestService(t)
	ownerID, _ := staffUser(t, s, "owner@example.com", StaffOwner)
	a := Actor{ID: ownerID, Email: "owner@example.com", Role: StaffOwner, IP: "10.0.0.xx"}
	for field, edit := range map[string]func(*PlanInput){
		"name":            func(in *PlanInput) { in.Name = "  " },
		"visibility":      func(in *PlanInput) { in.Visibility = "secret" },
		"price_monthly":   func(in *PlanInput) { in.PriceMonthly = 0 },
		"price_quarterly": func(in *PlanInput) { z := int64(0); in.PriceQuarterly = &z },
		"trial_days":      func(in *PlanInput) { in.TrialDays = 7 },
		"trial_price":     func(in *PlanInput) { in.TrialPrice = 591 },
		"entitlements":    func(in *PlanInput) { in.Entitlements = []string{"everything"} },
	} {
		in := weekendInput()
		edit(&in)
		var fe *FieldError
		if _, err := s.CreatePlan(a, in); !errors.As(err, &fe) || fe.Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	p, err := s.CreatePlan(a, weekendInput())
	if err != nil {
		t.Fatal(err)
	}
	if got := planRow(p); got != "weekend-pro:4:false:590:1500:0:0:0:[arbs_prematch bots]" || p.Visibility != "public" || p.TrialDays != 10 {
		t.Fatalf("created %s %+v", got, p)
	}
	in := weekendInput()
	in.MostPopular = true
	p2, err := s.CreatePlan(a, in)
	if err != nil || p2.Slug != "weekend-pro-2" || !p2.MostPopular {
		t.Fatalf("second: %+v %v", p2, err)
	}
	list, _ := s.ListPlans()
	var popular []string
	for _, p := range list {
		if p.MostPopular {
			popular = append(popular, p.Slug)
		}
	}
	if !slices.Equal(popular, []string{"weekend-pro-2"}) {
		t.Fatalf("most popular: %v", popular)
	}
	if got := staffAudit(t, s); got != "owner@example.com:plan.created:Weekend Pro:590 Kč/month · 1500 Kč/quarter · trial 10 days for 49 Kč · arbs_prematch, bots:10.0.0.xx | "+
		"owner@example.com:plan.created:Weekend Pro:590 Kč/month · 1500 Kč/quarter · trial 10 days for 49 Kč · most popular · arbs_prematch, bots:10.0.0.xx" {
		t.Fatalf("audit: %s", got)
	}
}

func TestSlugify_FoldsCzechLetters(t *testing.T) {
	for in, want := range map[string]string{"Živě": "zive", "Předplatné Pro": "predplatne-pro", "Weekend Pro": "weekend-pro", "!!!": "plan"} {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPlans_EditAppliesEntitlementsToSubscribers(t *testing.T) {
	s, _, rec := newTestService(t)
	api := newAPI(t, s)
	_, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	_, support := staffUser(t, s, "support@example.com", StaffSupport)
	sub, _ := mustUser(t, s, "sub@example.com", RoleUser) // Free Pro since Register
	proID, _ := planIDBySlug(s.db, "pro")
	body := map[string]any{"name": "Pro", "price_monthly": 4490, "price_quarterly": nil, "entitlements": []string{"arbs_prematch", "arbs_live"}}
	if code, _ := api.call(newClient(), "PUT", "/api/admin/plans/"+itoa(proID), body, support); code != 403 {
		t.Fatalf("support edit: %d", code)
	}
	code, b := api.call(newClient(), "PUT", "/api/admin/plans/"+itoa(proID), body, admin)
	var p PlanView
	if code != 200 || json.Unmarshal(b, &p) != nil || planRow(p) != "pro:3:false:4490:-:3:0:0:[arbs_prematch arbs_live]" {
		t.Fatalf("edit: %d %s", code, b)
	}
	if ent, _ := s.Entitlements(sub.UserID); ent != EntArbsPrematch|EntArbsLive {
		t.Fatalf("subscriber entitlements: %v", ent.Keys())
	}
	rec.mu.Lock()
	access := slices.Clone(rec.access)
	rec.mu.Unlock()
	if !slices.Contains(access, sub.UserID) {
		t.Fatalf("AccessChanged not called for the subscriber: %v", access)
	}
	if code, b := api.call(newClient(), "POST", "/api/admin/plans", map[string]any{"name": "X", "price_monthly": 1, "entitlements": []string{"bots"}}, admin); code != 201 || obj(t, b)["slug"] != "x" {
		t.Fatalf("create over HTTP: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "PUT", "/api/admin/plans/999", body, admin); code != 404 {
		t.Fatalf("unknown plan: %d %s", code, b)
	}
}

func TestPlans_ArchiveRestoreReorder(t *testing.T) {
	s, _, _ := newTestService(t)
	api := newAPI(t, s)
	_, admin := staffUser(t, s, "admin@example.com", StaffAdmin)
	ids := map[string]int64{}
	for _, slug := range []string{"prematch", "live", "pro"} {
		ids[slug], _ = planIDBySlug(s.db, slug)
	}
	code, b := api.call(newClient(), "POST", "/api/admin/plans/"+itoa(ids["live"])+"/archive", map[string]any{}, admin)
	if code != 200 || obj(t, b)["archived_at"] == nil || obj(t, b)["most_popular"] != false {
		t.Fatalf("archive: %d %s", code, b)
	}
	list, _ := s.ListPlans()
	if list[2].Slug != "live" {
		t.Fatalf("archived plan not last: %v", list)
	}
	if code, _ := api.call(newClient(), "PUT", "/api/admin/plans/"+itoa(ids["live"]), map[string]any{"name": "Live", "price_monthly": 1, "entitlements": []string{"bots"}}, admin); code != 409 {
		t.Fatalf("edit archived: %d", code)
	}
	order := []int64{ids["pro"], ids["prematch"]}
	if code, b := api.call(newClient(), "PUT", "/api/admin/plans/order", map[string]any{"ids": []int64{ids["pro"]}}, admin); code != 400 || obj(t, b)["field"] != "ids" {
		t.Fatalf("partial order: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "PUT", "/api/admin/plans/order", map[string]any{"ids": order}, admin); code != 204 {
		t.Fatalf("order: %d %s", code, b)
	}
	if code, b := api.call(newClient(), "POST", "/api/admin/plans/"+itoa(ids["live"])+"/restore", map[string]any{}, admin); code != 200 || obj(t, b)["archived_at"] != nil {
		t.Fatalf("restore: %d %s", code, b)
	}
	list, _ = s.ListPlans()
	var got []string
	for _, p := range list {
		got = append(got, p.Slug)
	}
	if !slices.Equal(got, []string{"pro", "prematch", "live"}) {
		t.Fatalf("order after restore: %v", got)
	}
	var actions string
	s.db.QueryRow(`SELECT group_concat(action, ' ') FROM (SELECT action FROM audit_log WHERE actor_kind = 'staff' ORDER BY id)`).Scan(&actions)
	if actions != "plan.archived plan.reordered plan.restored" {
		t.Fatalf("audit: %s", actions)
	}
}

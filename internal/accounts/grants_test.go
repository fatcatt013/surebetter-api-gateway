package accounts

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func testActor(t *testing.T, s *Service) Actor {
	t.Helper()
	id, _ := staffUser(t, s, "admin@example.com", StaffAdmin)
	return Actor{ID: id, Email: "admin@example.com", Role: StaffAdmin, IP: "185.62.40.xx"}
}

func planID(t *testing.T, s *Service, slug string) int64 {
	t.Helper()
	id, err := planIDBySlug(s.db, slug)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestGrant_ExtendsFreeTime(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := testActor(t, s)
	p, _ := mustUser(t, s, "cust@example.com", RoleUser)
	if _, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "1m"}); !errors.Is(err, ErrNothingToGrant) {
		t.Fatalf("free without end: %v", err)
	}
	end := clk.now().Add(time.Hour).UnixMilli()
	setPlanForTest(t, s, p.UserID, "live", &end)
	if _, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "1m", PlanID: planID(t, s, "pro")}); !errors.Is(err, ErrPlanDiffers) {
		t.Fatalf("other plan: %v", err)
	}
	var fe *FieldError
	if _, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "2w"}); !errors.As(err, &fe) || fe.Field != "duration" {
		t.Fatalf("bad duration: %v", err)
	}
	sub, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "1m", Note: "Promo"})
	want := time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC).UnixMilli()
	if err != nil || sub.State != StateFree || sub.PlanName != "Live" || sub.CurrentPeriodEnd == nil || *sub.CurrentPeriodEnd != want {
		t.Fatalf("extended: %+v %v", sub, err)
	}
	sub, err = s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "forever"})
	if err != nil || sub.CurrentPeriodEnd != nil {
		t.Fatalf("forever: %+v %v", sub, err)
	}
	if got := staffAudit(t, s); got != "admin@example.com:subscription.granted:cust@example.com:Live · 1 month free · until 2026-12-11 · Promo:185.62.40.xx | "+
		"admin@example.com:subscription.granted:cust@example.com:Live · free without end:185.62.40.xx" {
		t.Fatalf("audit: %s", got)
	}
	var kinds string
	s.db.QueryRow(`SELECT group_concat(kind, ' ') FROM (SELECT kind FROM subscription_events WHERE user_id = ? ORDER BY id)`, p.UserID).Scan(&kinds)
	if kinds != "created created extended extended" {
		t.Fatalf("timeline: %s", kinds)
	}
}

func TestGrant_StartsFreeTimeWithoutAPlan(t *testing.T) {
	s, clk, rec := newTestService(t)
	a := testActor(t, s)
	p, _ := mustUser(t, s, "cust@example.com", RoleUser)
	setPlanForTest(t, s, p.UserID, "", nil)
	var fe *FieldError
	if _, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "7d"}); !errors.As(err, &fe) || fe.Field != "plan_id" {
		t.Fatalf("no plan id: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE plans SET archived_at = 1 WHERE slug = 'prematch'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "7d", PlanID: planID(t, s, "prematch")}); !errors.Is(err, ErrPlanArchived) {
		t.Fatalf("archived plan: %v", err)
	}
	sub, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "7d", PlanID: planID(t, s, "live")})
	if err != nil || sub.Source != SourceAdminGrant || *sub.CurrentPeriodEnd != clk.now().AddDate(0, 0, 7).UnixMilli() {
		t.Fatalf("started: %+v %v", sub, err)
	}
	if ent, _ := s.Entitlements(p.UserID); !ent.Has(EntArbsLive) || ent.Has(EntBots) {
		t.Fatalf("entitlements: %v", ent.Keys())
	}
	rec.mu.Lock()
	access := slices.Clone(rec.access)
	rec.mu.Unlock()
	if !slices.Contains(access, p.UserID) {
		t.Fatalf("AccessChanged: %v", access)
	}
	// An expired, not yet swept subscription is replaced.
	clk.advance(8 * 24 * time.Hour)
	if sub, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "3m", PlanID: planID(t, s, "pro")}); err != nil || sub.PlanName != "Pro" {
		t.Fatalf("after expiry: %+v %v", sub, err)
	}
	var ended int
	s.db.QueryRow(`SELECT COUNT(*) FROM subscriptions WHERE user_id = ? AND ended_at IS NOT NULL`, p.UserID).Scan(&ended)
	if ended != 2 { // Register's Free Pro, the 7-day Live grant
		t.Fatalf("ended rows: %d", ended)
	}
}

func TestGrant_RefusesPaidSubscriptions(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := testActor(t, s)
	p, _ := mustUser(t, s, "cust@example.com", RoleUser)
	setPlanForTest(t, s, p.UserID, "", nil)
	if _, err := s.db.Exec(`INSERT INTO subscriptions (user_id, plan_id, period, price, state, source, started_at, current_period_end, updated_at)
		SELECT ?, id, 'monthly', 1990, 'active', 'self', 1, ?, 1 FROM plans WHERE slug = 'live'`, p.UserID, clk.now().AddDate(0, 1, 0).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantFreeTime(a, p.UserID, GrantInput{Duration: "7d"}); !errors.Is(err, ErrPaidSubscription) {
		t.Fatalf("paid: %v", err)
	}
	if _, err := s.GrantFreeTime(a, 999, GrantInput{Duration: "7d"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
}

func TestGrant_RemoveFreeTimeAndChangePlan(t *testing.T) {
	s, _, _ := newTestService(t)
	a := testActor(t, s)
	p, _ := mustUser(t, s, "cust@example.com", RoleUser) // Free Pro
	if _, err := s.ChangePlan(a, p.UserID, planID(t, s, "pro"), ""); !errors.Is(err, ErrSamePlan) {
		t.Fatalf("same plan: %v", err)
	}
	sub, err := s.ChangePlan(a, p.UserID, planID(t, s, "live"), "Asked for less")
	if err != nil || sub.PlanName != "Live" || sub.State != StateFree {
		t.Fatalf("change: %+v %v", sub, err)
	}
	if ent, _ := s.Entitlements(p.UserID); ent.Has(EntBots) {
		t.Fatal("bots kept after the change to Live")
	}
	if err := s.RemoveFreeTime(a, p.UserID, ""); err != nil {
		t.Fatal(err)
	}
	if sub, _ := s.Subscription(p.UserID); sub != nil {
		t.Fatalf("subscription after removal: %+v", sub)
	}
	if err := s.RemoveFreeTime(a, p.UserID, ""); !errors.Is(err, ErrNoSubscription) {
		t.Fatalf("second removal: %v", err)
	}
	if _, err := s.ChangePlan(a, p.UserID, planID(t, s, "pro"), ""); !errors.Is(err, ErrNoSubscription) {
		t.Fatalf("change without a subscription: %v", err)
	}
	if got := staffAudit(t, s); got != "admin@example.com:subscription.plan_changed:cust@example.com:Pro → Live · Asked for less:185.62.40.xx | "+
		"admin@example.com:subscription.free_removed:cust@example.com:Live:185.62.40.xx" {
		t.Fatalf("audit: %s", got)
	}
}

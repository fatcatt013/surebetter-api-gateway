package accounts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPublicPlans(t *testing.T) {
	s, _, _ := newTestService(t)
	if _, err := s.db.Exec(`UPDATE plans SET visibility = 'hidden' WHERE slug = 'pro'`); err != nil {
		t.Fatal(err)
	}
	s.PublishTerms(Actor{Email: "o@example.com"}, "terms", "3", "https://surebetter.example/terms-v3")
	srv := httptest.NewServer(s.PublicHandler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/public/plans")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out PublicPlans
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != 200 {
		t.Fatalf("%d %v", resp.StatusCode, err)
	}
	if out.SignupMode != "invite_only" || len(out.Plans) != 2 || out.Plans[0].Slug != "prematch" || out.Plans[1].Slug != "live" {
		t.Fatalf("plans: %+v", out)
	}
	pre, live := out.Plans[0], out.Plans[1]
	if pre.TrialDays != 8 || pre.TrialPrice != 99 || pre.PriceMonthly != 990 || pre.PriceQuarterly == nil || *pre.PriceQuarterly != 2520 ||
		pre.QuarterlyDiscountPct != 15 || !live.MostPopular || !live.Entitlements.Has(EntArbsLive) {
		t.Fatalf("plan fields: %+v %+v", pre, live)
	}
	if out.Legal.Terms == nil || out.Legal.Terms.Version != "3" || out.Legal.Privacy != nil {
		t.Fatalf("legal: %+v", out.Legal)
	}
}

// M6: /api/public/plans is served from a 30 s cache that plan and settings writes clear at once.
func TestPublicPlans_CachedThirtySecondsClearedByWrites(t *testing.T) {
	s, clk, _ := newTestService(t)
	count := func() int {
		t.Helper()
		out, err := s.PublicPlans()
		if err != nil {
			t.Fatal(err)
		}
		return len(out.Plans)
	}
	if n := count(); n != 3 {
		t.Fatalf("plans: %d", n)
	}
	if _, err := s.db.Exec(`UPDATE plans SET visibility = 'hidden' WHERE slug = 'pro'`); err != nil { // behind the service's back
		t.Fatal(err)
	}
	if n := count(); n != 3 {
		t.Fatalf("within 30 s the cached answer: %d plans", n)
	}
	clk.advance(31 * time.Second)
	if n := count(); n != 2 {
		t.Fatalf("after 30 s: %d plans", n)
	}
	owner := Actor{Email: "o@example.com", Role: StaffOwner}
	id, err := planIDBySlug(s.db, "live")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPlanArchived(owner, id, true); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Fatalf("after archiving a plan: %d plans", n)
	}
	if _, err := s.PublishTerms(owner, "privacy", "2", ""); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.PublicPlans(); out.Legal.Privacy == nil {
		t.Fatal("a published Privacy notice is not shown at once")
	}
}

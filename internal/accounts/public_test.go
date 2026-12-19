package accounts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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

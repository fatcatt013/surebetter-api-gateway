package accounts

import (
	"testing"
)

func TestMe_PlanTrialAndSignupPlan(t *testing.T) {
	s, _, _ := newTestService(t)
	a := newAPI(t, s)
	p, tok := mustUser(t, s, "m@example.com", RoleUser) // an invite: Free · Pro without end
	m, err := s.Me(p)
	if err != nil || !m.EmailVerified || m.CreatedAt == 0 || m.Plan == nil || m.Plan.Slug != "pro" || m.Plan.State != StateFree ||
		m.Plan.Source != SourceInvite || m.Plan.CurrentPeriodEnd != nil || m.Plan.EndedAt != nil || !m.TrialEligible || m.SignupPlan != nil {
		t.Fatalf("invite account: %+v %+v %v", m, m.Plan, err)
	}
	setPlanForTest(t, s, p.UserID, "", nil) // ended
	if m, _ = s.Me(p); m.Plan == nil || m.Plan.State != StateExpired || m.Plan.EndedAt == nil {
		t.Fatalf("ended plan: %+v", m.Plan)
	}
	s.db.Exec(`UPDATE subscriptions SET price = 990 WHERE user_id = ?`, p.UserID)
	if m, _ = s.Me(p); m.TrialEligible {
		t.Fatal("trial offered after a paid plan")
	}

	openSignups(t, s)
	in := validSignup("n@example.com")
	in.Plan, in.Period = "live", "quarterly"
	s.Signup("1.1.1.1", in)
	pv, _, err := s.VerifyEmail(ClientInfo{IP: "1.1.1.1"}, "n@example.com", lastCode(t, s, "n@example.com"), testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if m, err = s.Me(pv); err != nil || m.Plan != nil || m.SignupPlan == nil || m.SignupPlan.Slug != "live" ||
		m.SignupPlan.Period != "quarterly" || !m.TrialEligible || !m.EmailVerified {
		t.Fatalf("self sign-up: %+v %v", m, err)
	}

	code, b := a.call(newClient(), "GET", "/api/auth/me", nil, map[string]string{"Cookie": CookieName + "=" + tok})
	o := obj(t, b)
	if _, has := o["plan"]; code != 200 || o["email"] != "m@example.com" || o["email_verified"] != true || o["entitlements"] == nil || !has {
		t.Fatalf("me: %d %s", code, b)
	}
}

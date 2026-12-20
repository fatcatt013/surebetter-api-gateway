package accounts

import (
	"errors"
	"testing"
)

func TestOffers_SetAndRead(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	o, err := e.s.offerFor(e.s.db, e.planID(t, "pro"), "trial")
	if err != nil || o.FormID != 103 || o.FormPath != "pro-trial" || o.ItemCode != "PRO-T" {
		t.Fatalf("offer = %+v, %v", o, err)
	}
	if _, err := e.s.offerFor(e.s.db, e.planID(t, "live"), "quarterly"); !errors.Is(err, ErrNotSellable) {
		t.Fatalf("unmapped offer: %v, want ErrNotSellable", err)
	}
	pp, _ := e.s.PublicPlans()
	for _, p := range pp.Plans {
		if p.Slug == "pro" && (!p.Sellable.Monthly || !p.Sellable.Quarterly || !p.Sellable.Trial) {
			t.Fatalf("pro sellable = %+v", p.Sellable)
		}
		if p.Slug == "live" && (!p.Sellable.Monthly || p.Sellable.Quarterly || p.Sellable.Trial) {
			t.Fatalf("live sellable = %+v", p.Sellable)
		}
	}
	plans, _ := e.s.ListPlans()
	for _, p := range plans {
		if p.Slug == "pro" && len(p.Offers) != 3 {
			t.Fatalf("admin pro offers = %+v", p.Offers)
		}
	}
	var n int
	e.s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'plan.offers_changed'`).Scan(&n)
	if n != 2 {
		t.Fatalf("audit rows = %d, want 2", n)
	}
}

func TestOffers_ReplaceAndValidate(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	a := Actor{Email: "owner@example.com", Role: StaffOwner}
	pro := e.planID(t, "pro")
	if _, err := e.s.SetPlanOffers(a, pro, []OfferInput{{Kind: "monthly", FormID: 111, FormPath: "pro-m2", ItemCode: "PRO-M"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.offerFor(e.s.db, pro, "trial"); !errors.Is(err, ErrNotSellable) {
		t.Fatal("offers are replaced as a whole: the trial mapping must be gone")
	}
	for _, bad := range []OfferInput{
		{Kind: "yearly", FormID: 1, FormPath: "x"},
		{Kind: "monthly", FormID: 0, FormPath: "x"},
		{Kind: "monthly", FormID: 1, FormPath: "../x"},
		{Kind: "monthly", FormID: 1, FormPath: "x", ItemCode: string(make([]byte, 65))},
	} {
		var fe *FieldError
		if _, err := e.s.SetPlanOffers(a, pro, []OfferInput{bad}); !errors.As(err, &fe) {
			t.Fatalf("%+v accepted: %v", bad, err)
		}
	}
	if _, err := e.s.SetPlanOffers(a, pro, []OfferInput{{Kind: "monthly", FormID: 1, FormPath: "a"}, {Kind: "monthly", FormID: 2, FormPath: "b"}}); err == nil {
		t.Fatal("two monthly offers accepted")
	}
}

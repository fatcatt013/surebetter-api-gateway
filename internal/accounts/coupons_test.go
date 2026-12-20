package accounts

import (
	"errors"
	"testing"
	"time"
)

var owner = Actor{Email: "owner@example.com", Role: StaffOwner}

func i64(v int64) *int64 { return &v }

func TestCoupons_CreateMirrorsToFAPI(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	c, err := e.s.CreateCoupon(owner, CouponInput{Code: "vanoce26", Kind: "percent", Value: 20, Duration: "first",
		PlanIDs: []int64{e.planID(t, "live")}, MaxUses: i64(200)})
	if err != nil {
		t.Fatal(err)
	}
	if c.Code != "VANOCE26" || !c.Active || c.Redemptions != 0 {
		t.Fatalf("coupon = %+v", c)
	}
	var provider int64
	e.s.db.QueryRow(`SELECT provider_id FROM coupons WHERE id = ?`, c.ID).Scan(&provider)
	if provider == 0 {
		t.Fatal("no FAPI discount code id stored")
	}
	if _, err := e.s.CreateCoupon(owner, CouponInput{Code: "VANOCE26", Kind: "percent", Value: 10, Duration: "first"}); err == nil {
		t.Fatal("duplicate code accepted")
	}
	for _, bad := range []CouponInput{
		{Code: "A", Kind: "percent", Value: 10, Duration: "first"},
		{Code: "OK10", Kind: "percent", Value: 101, Duration: "first"},
		{Code: "OK10", Kind: "percent", Value: 100, Duration: "first"}, // never a free order
		{Code: "OK10", Kind: "free", Value: 10, Duration: "first"},
		{Code: "OK10", Kind: "amount", Value: 0, Duration: "first"},
		{Code: "OK10", Kind: "amount", Value: 100, Duration: "forever"},
	} {
		var fe *FieldError
		if _, err := e.s.CreateCoupon(owner, bad); !errors.As(err, &fe) {
			t.Fatalf("%+v: %v, want a FieldError", bad, err)
		}
	}
}

func TestCoupons_CheckReasons(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	live, pro := e.planID(t, "live"), e.planID(t, "pro")
	e.s.CreateCoupon(owner, CouponInput{Code: "LIVE20", Kind: "percent", Value: 20, Duration: "first", PlanIDs: []int64{live}, MaxUses: i64(1)})
	e.s.CreateCoupon(owner, CouponInput{Code: "OLD", Kind: "amount", Value: 100, Duration: "first", ExpiresAt: i64(e.s.nowMs() + 3600_000)})
	e.clk.advance(2 * time.Hour) // OLD is created valid (CreateCoupon refuses a past expiry), then expires
	p := e.customer(t, "c@example.com")
	reason := func(code string, plan int64, trial bool) string {
		_, err := e.s.checkCoupon(e.s.db, code, p.UserID, plan, trial)
		var ce *CouponError
		if errors.As(err, &ce) {
			return ce.Reason
		}
		if err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if r := reason("live20", live, false); r != "" {
		t.Fatalf("valid coupon: %q", r)
	}
	for _, c := range []struct {
		code  string
		plan  int64
		trial bool
		want  string
	}{
		{"NOPE", live, false, "unknown"},
		{"LIVE20", pro, false, "not_for_plan"},
		{"LIVE20", live, true, "not_for_trial"},
		{"OLD", live, false, "expired"},
	} {
		if r := reason(c.code, c.plan, c.trial); r != c.want {
			t.Fatalf("%s: reason %q, want %q", c.code, r, c.want)
		}
	}
	// Used up and already used are counted from redemptions (written when a checkout is paid, Task 13).
	var cid int64
	e.s.db.QueryRow(`SELECT id FROM coupons WHERE code = 'LIVE20'`).Scan(&cid)
	e.s.db.Exec(`INSERT INTO coupon_redemptions (coupon_id, user_id, checkout_id, at) VALUES (?, ?, 1, 1)`, cid, p.UserID)
	if r := reason("LIVE20", live, false); r != "already_used" {
		t.Fatalf("own redemption: %q", r)
	}
	q := e.customer(t, "d@example.com")
	if _, err := e.s.checkCoupon(e.s.db, "LIVE20", q.UserID, live, false); err == nil || err.(*CouponError).Reason != "used_up" {
		t.Fatalf("limit 1 reached: %v", err)
	}
}

func TestCoupons_DeactivateQueuesDelete(t *testing.T) {
	e := newBillingEnv(t)
	e.mapOffers(t)
	c, _ := e.s.CreateCoupon(owner, CouponInput{Code: "OFF10", Kind: "percent", Value: 10, Duration: "every"})
	if _, err := e.s.SetCouponActive(owner, c.ID, false); err != nil {
		t.Fatal(err)
	}
	p := e.customer(t, "x@example.com")
	if _, err := e.s.checkCoupon(e.s.db, "OFF10", p.UserID, e.planID(t, "pro"), false); err == nil || err.(*CouponError).Reason != "inactive" {
		t.Fatalf("inactive coupon: %v", err)
	}
	if n := e.s.RunTasksOnce(); n != 1 {
		t.Fatalf("delete_discount_code tasks run = %d", n)
	}
	if _, err := e.s.SetCouponActive(owner, c.ID, true); err != nil {
		t.Fatal(err)
	}
	list, _ := e.s.ListCoupons()
	if len(list) != 1 || !list[0].Active {
		t.Fatalf("list = %+v", list)
	}
}

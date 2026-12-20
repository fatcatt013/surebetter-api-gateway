package accounts

import (
	"testing"
	"time"
)

func pragueMs(y int, m time.Month, d, h int) int64 {
	return time.Date(y, m, d, h, 0, 0, 0, prague).UnixMilli()
}

func eodMs(y int, m time.Month, d int) int64 {
	return time.Date(y, m, d, 23, 59, 59, 999_000_000, prague).UnixMilli()
}

func TestPeriodEnd(t *testing.T) {
	from := pragueMs(2026, time.January, 31, 10)
	if got := periodEnd(from, PeriodMonthly); got != eodMs(2026, time.February, 28) {
		t.Fatalf("monthly from 31 Jan = %v", time.UnixMilli(got).In(prague))
	}
	if got := periodEnd(pragueMs(2026, time.November, 18, 9), PeriodQuarterly); got != eodMs(2027, time.February, 18) {
		t.Fatalf("quarterly = %v", time.UnixMilli(got).In(prague))
	}
	if got := trialEnd(pragueMs(2026, time.December, 18, 12), 8); got != eodMs(2026, time.December, 26) {
		t.Fatalf("8-day trial = %v", time.UnixMilli(got).In(prague))
	}
}

// Renewals are anchored to the first period start: no drift through a short month (review I3).
func TestRenewEnd_NoDrift(t *testing.T) {
	anchor := pragueMs(2026, time.January, 31, 14)
	end := periodEnd(anchor, PeriodMonthly) // 28 Feb
	want := []int64{eodMs(2026, time.March, 31), eodMs(2026, time.April, 30), eodMs(2026, time.May, 31)}
	for i, w := range want {
		end = renewEnd(anchor, end, PeriodMonthly)
		if end != w {
			t.Fatalf("renewal %d ends %v, want %v", i+1, time.UnixMilli(end).In(prague), time.UnixMilli(w).In(prague))
		}
	}
	if got := renewEnd(anchor, eodMs(2026, time.April, 30), PeriodQuarterly); got != eodMs(2026, time.July, 31) {
		t.Fatalf("monthly to quarterly = %v", time.UnixMilli(got).In(prague))
	}
}

func TestDaysBetween(t *testing.T) {
	if n := daysBetween(pragueMs(2026, time.December, 12, 8), pragueMs(2027, time.January, 12, 8)); n != 31 {
		t.Fatalf("12 Dec → 12 Jan = %d days, want 31", n)
	}
	// Over the October DST change a day is 25 h: still 1 day.
	if n := daysBetween(pragueMs(2026, time.October, 24, 12), pragueMs(2026, time.October, 25, 12)); n != 1 {
		t.Fatalf("DST day = %d", n)
	}
	if n := daysBetween(pragueMs(2026, time.December, 18, 23), pragueMs(2026, time.December, 18, 1)); n != 0 {
		t.Fatalf("negative span = %d, want 0", n)
	}
}

// The mockup's #c-acc-change: Live 1 990 → Pro 3 990, 25 of 31 days left: 3 218 − 1 605 = 1 613.
func TestProration_MockupNumbers(t *testing.T) {
	q := proration(1990, 3990, 25, 31)
	if q.NewPart != 3218 || q.Credit != 1605 || q.Due != 1613 {
		t.Fatalf("proration = %+v, want new 3218 credit 1605 due 1613", q)
	}
	if q := proration(3990, 1990, 25, 31); q.Due >= 0 {
		t.Fatalf("a downgrade must not be due now: %+v", q)
	}
	if q := proration(990, 1990, 0, 31); q.Due != 0 {
		t.Fatalf("no days left: %+v", q)
	}
}

// The mockup's #c-acc-withdraw: paid 1 990 today, 0 of 31 days used → refund 1 990; and 10 days used.
func TestWithdrawalRefund(t *testing.T) {
	if r := withdrawalRefund(1990, 0, 31); r != 1990 {
		t.Fatalf("0 days used: %d", r)
	}
	if r := withdrawalRefund(1990, 10, 31); r != 1990-642 {
		t.Fatalf("10 days used: %d, want %d", r, 1990-642)
	}
	if r := withdrawalRefund(1990, 40, 31); r != 0 {
		t.Fatalf("past the period: %d", r)
	}
}

// #c-payment-coupon: VANOCE26 −20 % on 1 990 = −398, due 1 592. Amount coupons never go below the gateway minimum.
func TestCouponDiscount(t *testing.T) {
	if d := couponDiscount("percent", 99, 20); d != 20-minCharge {
		t.Fatalf("a percent coupon must leave minCharge to pay: %d", d)
	}
	if d := couponDiscount("percent", 20, 1990); d != 398 {
		t.Fatalf("20 %% of 1990 = %d", d)
	}
	if d := couponDiscount("amount", 500, 990); d != 500 {
		t.Fatalf("500 Kč off 990 = %d", d)
	}
	if d := couponDiscount("amount", 2000, 990); d != 990-minCharge {
		t.Fatalf("amount above the price = %d, want price − %d", d, minCharge)
	}
}

func TestRoundKc(t *testing.T) {
	for _, c := range []struct {
		num, den, want int64
	}{{5, 2, 3}, {4, 2, 2}, {1990 * 25, 31, 1605}, {7, 3, 2}} {
		if got := roundDiv(c.num, c.den); got != c.want {
			t.Fatalf("roundDiv(%d, %d) = %d, want %d", c.num, c.den, got, c.want)
		}
	}
}

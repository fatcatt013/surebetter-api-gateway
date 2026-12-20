package accounts

import "time"

// Billing periods (plan_prices.period, subscriptions.period).
const (
	PeriodMonthly   = "monthly"
	PeriodQuarterly = "quarterly"
)

// minCharge is the smallest amount a card gateway takes (Stripe 15 Kč; Comgate less): an upgrade difference below it
// switches without a charge, and an amount coupon never brings a payment below it.
const minCharge int64 = 15

// periodMonths is a period's length in months.
func periodMonths(period string) int {
	if period == PeriodQuarterly {
		return 3
	}
	return 1
}

// endOfDay is the last millisecond of t's Prague calendar day (a period ends with the day of the charge date).
func endOfDay(t time.Time) int64 {
	y, m, d := t.In(prague).Date()
	return time.Date(y, m, d, 23, 59, 59, 999_000_000, prague).UnixMilli()
}

// pragueDate is t's Prague calendar date as a UTC midnight (the shape addMonths works on).
func pragueDate(ms int64) time.Time {
	y, m, d := time.UnixMilli(ms).In(prague).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func endOfDayOf(d time.Time) int64 {
	return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 999_000_000, prague).UnixMilli()
}

// periodEnd is the end of the Prague day that is one period after from's day, by calendar months (31 Jan + 1 month =
// 28 Feb, addMonths).
func periodEnd(from int64, period string) int64 {
	return endOfDayOf(addMonths(pragueDate(from), periodMonths(period)))
}

// renewEnd is the end of the period after prevEnd, anchored to the first period start so the day of the month does
// not drift (31 Jan, 28 Feb, 31 Mar, not 28 Mar): the months from anchor's day to prevEnd's day are counted and one
// period is added to that, always from the anchor.
func renewEnd(anchor, prevEnd int64, period string) int64 {
	a, p := pragueDate(anchor), pragueDate(prevEnd)
	m := (p.Year()-a.Year())*12 + int(p.Month()) - int(a.Month())
	if m < 0 {
		m = 0
	}
	return endOfDayOf(addMonths(a, m+periodMonths(period)))
}

// trialEnd is the end of the Prague day days after from's day (a trial ends with its last day, not at the paid time).
func trialEnd(from int64, days int) int64 {
	return endOfDayOf(pragueDate(from).AddDate(0, 0, days))
}

// daysBetween is the number of whole Prague calendar days from a to b (0 when b is before a).
func daysBetween(a, b int64) int64 {
	if b <= a {
		return 0
	}
	ta, tb := time.UnixMilli(a).In(prague), time.UnixMilli(b).In(prague)
	da := time.Date(ta.Year(), ta.Month(), ta.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(tb.Year(), tb.Month(), tb.Day(), 0, 0, 0, 0, time.UTC)
	n := int64(db.Sub(da).Hours() / 24)
	if n > 0 && tb.Sub(ta.AddDate(0, 0, int(n))) < 0 { // b's clock time is before a's: the last day is not complete
		n--
	}
	return n
}

// roundDiv is num / den rounded half up (num, den ≥ 0, den > 0).
func roundDiv(num, den int64) int64 { return (2*num + den) / (2 * den) }

// Proration is an upgrade now: the new plan for the days left, minus the unused days of the current one.
type Proration struct {
	NewPart int64 `json:"new_part"` // the new price for the days left
	Credit  int64 `json:"credit"`   // the current price for the days left (unused credit)
	Due     int64 `json:"due"`      // NewPart − Credit; ≤ 0 = not an upgrade
	Left    int64 `json:"days_left"`
	Len     int64 `json:"days_total"`
}

// proration of oldPrice → newPrice with left of total days remaining (#c-acc-change).
func proration(oldPrice, newPrice, left, total int64) Proration {
	if total <= 0 || left <= 0 {
		return Proration{Left: max(left, 0), Len: total}
	}
	if left > total {
		left = total
	}
	np, cr := roundDiv(newPrice*left, total), roundDiv(oldPrice*left, total)
	return Proration{NewPart: np, Credit: cr, Due: np - cr, Left: left, Len: total}
}

// withdrawalRefund is paid minus the used days' share (#c-acc-withdraw), never negative.
func withdrawalRefund(paid, used, total int64) int64 {
	if total <= 0 || used >= total {
		return 0
	}
	return paid - roundDiv(paid*used, total)
}

// couponDiscount is what coupon (kind percent|amount, value) takes off price, in whole Kč. Either kind leaves at
// least minCharge to pay (no 0 Kč card orders). The fake FAPI rounds a code's discount the same way.
func couponDiscount(kind string, value, price int64) int64 {
	d := value
	if kind == "percent" {
		d = roundDiv(price*value, 100)
	}
	if price-d < minCharge {
		return max(price-minCharge, 0)
	}
	return d
}

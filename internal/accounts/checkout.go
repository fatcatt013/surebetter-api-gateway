package accounts

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// BillingDetails are the invoice details the checkout collects (users.billing_json), prefilled into FAPI's form.
type BillingDetails struct {
	Name     string `json:"name"`
	Company  string `json:"company"`
	ICO      string `json:"ico"`
	DIC      string `json:"dic"`
	Street   string `json:"street"`
	City     string `json:"city"`
	Postcode string `json:"postcode"`
	Country  string `json:"country"` // ISO 3166-1 alpha-2, default CZ
}

var (
	icoRe     = regexp.MustCompile(`^[0-9]{8}$`)
	dicRe     = regexp.MustCompile(`^[A-Z]{2}[0-9A-Z]{8,12}$`)
	countryRe = regexp.MustCompile(`^[A-Z]{2}$`)
)

// check trims and validates b.
func (b *BillingDetails) check() error {
	for _, f := range []*string{&b.Name, &b.Company, &b.ICO, &b.DIC, &b.Street, &b.City, &b.Postcode, &b.Country} {
		*f = strings.TrimSpace(*f)
	}
	b.DIC, b.Country = strings.ToUpper(strings.ReplaceAll(b.DIC, " ", "")), strings.ToUpper(b.Country)
	b.ICO = strings.ReplaceAll(b.ICO, " ", "")
	if b.Country == "" {
		b.Country = "CZ"
	}
	switch {
	case b.Name == "" || len(b.Name) > 100:
		return &FieldError{Field: "name"}
	case len(b.Company) > 150:
		return &FieldError{Field: "company"}
	case b.ICO != "" && !icoRe.MatchString(b.ICO):
		return &FieldError{Field: "ico"}
	case b.DIC != "" && !dicRe.MatchString(b.DIC):
		return &FieldError{Field: "dic"}
	case b.Street == "" || len(b.Street) > 150:
		return &FieldError{Field: "street"}
	case b.City == "" || len(b.City) > 100:
		return &FieldError{Field: "city"}
	case b.Postcode == "" || len(b.Postcode) > 12:
		return &FieldError{Field: "postcode"}
	case !countryRe.MatchString(b.Country):
		return &FieldError{Field: "country"}
	}
	return nil
}

// CheckoutInput is POST /api/me/checkout/quote and POST /api/me/checkout.
type CheckoutInput struct {
	Plan    string          `json:"plan"`   // slug
	Period  string          `json:"period"` // monthly, quarterly (a trial converts to monthly)
	Trial   bool            `json:"trial"`
	Coupon  string          `json:"coupon"`
	Billing *BillingDetails `json:"billing"` // checkout only
	Consent bool            `json:"consent"` // checkout only: "Start my subscription now…" (#c-payment)
}

// QuoteCoupon is the applied coupon line (#c-payment-coupon).
type QuoteCoupon struct {
	Code     string `json:"code"`
	Label    string `json:"label"` // "−20 % · first payment"
	Duration string `json:"duration"`
}

// Quote is what the checkout screen prints.
type Quote struct {
	Plan          string       `json:"plan"`
	PlanName      string       `json:"plan_name"`
	Period        string       `json:"period"`
	Trial         bool         `json:"trial"`
	TrialDays     int          `json:"trial_days"`
	TrialEligible bool         `json:"trial_eligible"` // trialEligible (Decision 29): offer the trial switch at all
	Price         int64        `json:"price"`          // list price of the period (the trial: the monthly price)
	Discount      int64        `json:"discount"`       // off today's amount
	Coupon        *QuoteCoupon `json:"coupon"`
	DueToday      int64        `json:"due_today"`
	Then          int64        `json:"then"`      // each renewal
	ThenFrom      int64        `json:"then_from"` // first renewal, Unix ms
	Renews        string       `json:"renews"`    // the renewal period
	planID        int64
	offer         PlanOffer
	couponID      int64
	couponEvery   bool
}

// quote computes in for p (q: a connection or transaction).
func (s *Service) quote(q rowsQuerier, p Principal, in CheckoutInput) (Quote, error) {
	var out Quote
	if in.Period != PeriodMonthly && in.Period != PeriodQuarterly {
		return out, &FieldError{Field: "period"}
	}
	var plan PlanView
	err := func() error {
		row := q.QueryRow(planSelect+` WHERE p.slug = ? AND p.archived_at IS NULL AND p.visibility <> 'invite_only'`, in.Plan)
		var err error
		plan, err = scanPlan(row)
		return err
	}()
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	} else if err != nil {
		return out, err
	}
	eligible, err := s.trialEligible(q, p.UserID, p.Email)
	if err != nil {
		return out, err
	}
	out = Quote{Plan: plan.Slug, PlanName: plan.Name, Period: in.Period, TrialEligible: eligible && plan.TrialDays > 0, planID: plan.ID}
	if cur, ok, err := s.currentSub(q, p.UserID); err != nil {
		return out, err
	} else if ok {
		var price sql.NullInt64
		if err := q.QueryRow(`SELECT price FROM subscriptions WHERE id = ?`, cur.id).Scan(&price); err != nil {
			return out, err
		}
		grace, err := s.grace(q)
		if err != nil {
			return out, err
		}
		if price.Valid && cur.entitled(s.nowMs(), grace) {
			return out, ErrAlreadySubscribed
		}
	}
	now := s.nowMs()
	if in.Trial {
		if !out.TrialEligible {
			return out, ErrTrialNotAvailable
		}
		out.Trial, out.TrialDays, out.Period = true, plan.TrialDays, PeriodMonthly
		out.Price, out.DueToday, out.Then = plan.PriceMonthly, plan.TrialPrice, plan.PriceMonthly
		out.ThenFrom, out.Renews = trialEnd(now, plan.TrialDays), PeriodMonthly
	} else {
		out.Price = plan.PriceMonthly
		if in.Period == PeriodQuarterly {
			if plan.PriceQuarterly == nil {
				return out, ErrNotSellable
			}
			out.Price = *plan.PriceQuarterly
		}
		out.DueToday, out.Then, out.ThenFrom, out.Renews = out.Price, out.Price, periodEnd(now, in.Period), in.Period
	}
	kind := in.Period
	if in.Trial {
		kind = "trial"
	}
	if out.offer, err = s.offerFor(q, plan.ID, kind); err != nil {
		return out, err
	}
	if strings.TrimSpace(in.Coupon) != "" {
		c, err := s.checkCoupon(q, in.Coupon, p.UserID, plan.ID, in.Trial)
		if err != nil {
			return out, err
		}
		out.Discount = couponDiscount(c.kind, c.value, out.Price)
		out.DueToday = out.Price - out.Discount
		out.couponID, out.couponEvery = c.id, c.duration == "every"
		if out.couponEvery {
			out.Then = out.DueToday
		}
		out.Coupon = &QuoteCoupon{Code: c.code, Duration: c.duration,
			Label: couponLabel(CouponView{Kind: c.kind, Value: c.value, Duration: c.duration})}
	}
	return out, nil
}

// QuoteCheckout is POST /api/me/checkout/quote.
func (s *Service) QuoteCheckout(p Principal, in CheckoutInput) (Quote, error) {
	if err := s.requirePayments(true); err != nil {
		return Quote{}, err
	}
	return s.quote(s.db, p, in)
}

// CheckoutStart is the answer of POST /api/me/checkout: where the app embeds FAPI's form.
type CheckoutStart struct {
	Token     string `json:"token"`
	ScriptURL string `json:"script_url"` // FAPI's form script for the offer
	PayPath   string `json:"pay_path"`   // app path with the fapi-form-* parameters (FAPI reads them from the page URL)
	Quote     Quote  `json:"quote"`
}

func newCheckoutToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// CreateCheckout stores the billing details and a pending checkout, expires the account's older pending one, and
// answers the form handoff (Decision 3).
func (s *Service) CreateCheckout(p Principal, in CheckoutInput) (CheckoutStart, error) {
	if err := s.requirePayments(true); err != nil {
		return CheckoutStart{}, err
	}
	if !in.Consent {
		return CheckoutStart{}, ErrConsentRequired
	}
	if in.Billing == nil {
		return CheckoutStart{}, &FieldError{Field: "billing"}
	}
	if err := in.Billing.check(); err != nil {
		return CheckoutStart{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return CheckoutStart{}, err
	}
	defer tx.Rollback()
	q, err := s.quote(tx, p, in)
	if err != nil {
		return CheckoutStart{}, err
	}
	billing, _ := json.Marshal(in.Billing)
	now := s.nowMs()
	if _, err := tx.Exec(`UPDATE users SET billing_json = ? WHERE id = ?`, string(billing), p.UserID); err != nil {
		return CheckoutStart{}, err
	}
	if _, err := tx.Exec(`UPDATE checkouts SET status = 'expired', updated_at = ? WHERE user_id = ? AND status = 'pending' AND kind = 'new'`,
		now, p.UserID); err != nil {
		return CheckoutStart{}, err
	}
	token := newCheckoutToken()
	if _, err := tx.Exec(`INSERT INTO checkouts (token, user_id, kind, plan_id, period, trial, coupon_id, amount_due, then_amount, status,
			created_at, updated_at) VALUES (?, ?, 'new', ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		token, p.UserID, q.planID, q.Period, q.Trial, nullID(q.couponID), q.DueToday, q.Then, now, now); err != nil {
		return CheckoutStart{}, err
	}
	if err := tx.Commit(); err != nil {
		return CheckoutStart{}, err
	}
	return CheckoutStart{Token: token, ScriptURL: s.pay.cfg.FormURL + "/script.php?id=" + url.QueryEscape(q.offer.FormPath),
		PayPath: s.payPath(token, q, p.Email, *in.Billing, in.Coupon), Quote: q}, nil
}

// payPath is /checkout/pay with our token, the form path and FAPI's prefill parameters (FAPI help 46).
func (s *Service) payPath(token string, q Quote, email string, b BillingDetails, coupon string) string {
	first, last := b.Name, ""
	if i := strings.LastIndex(b.Name, " "); i > 0 {
		first, last = b.Name[:i], b.Name[i+1:]
	}
	v := url.Values{"token": {token}, "form": {q.offer.FormPath}, "fapi-form-email": {email}, "fapi-form-name": {first},
		"fapi-form-surname": {last}, "fapi-form-street": {b.Street}, "fapi-form-city": {b.City}, "fapi-form-postcode": {b.Postcode},
		"fapi-form-state": {b.Country}}
	for k, val := range map[string]string{"fapi-form-company": b.Company, "fapi-form-ic": b.ICO, "fapi-form-dic": b.DIC} {
		if val != "" {
			v.Set(k, val)
		}
	}
	if q.Coupon != nil {
		v.Set("fapi-form-discountCode", q.Coupon.Code)
	}
	v.Set(fmt.Sprintf("fapi-form-customField-%d", s.pay.cfg.CheckoutFieldID), token)
	return "/checkout/pay?" + v.Encode()
}

// CheckoutView is GET /api/me/checkout/{token} (the return page and the upgrade / repay polling).
type CheckoutView struct {
	Token        string `json:"token"`
	Kind         string `json:"kind"`   // new, upgrade
	Status       string `json:"status"` // pending, paid, failed, expired
	Plan         string `json:"plan"`   // slug ("Try another card" goes back to this plan's checkout)
	PlanName     string `json:"plan_name"`
	Period       string `json:"period"`
	Trial        bool   `json:"trial"`
	AmountDue    int64  `json:"amount_due"`
	Then         int64  `json:"then"`
	OrderNo      string `json:"order_no"`       // FAPI invoice number once known ("Order SB-O-…" in the mockup)
	InvoiceNo    string `json:"invoice_no"`     // the tax document, once paid
	NextChargeAt *int64 `json:"next_charge_at"` // paid: the subscription's period end
	PayURL       string `json:"pay_url"`        // upgrade: the FAPI order page to pay on
	Failure      string `json:"failure"`
	CreatedAt    int64  `json:"created_at"`
}

// CheckoutStatus reads p's checkout token.
func (s *Service) CheckoutStatus(p Principal, token string) (CheckoutView, error) {
	var v CheckoutView
	var subID sql.NullInt64
	err := s.db.QueryRow(`SELECT c.token, c.kind, c.status, pl.slug, pl.name, c.period, c.trial, c.amount_due, c.then_amount, c.pay_url,
			c.failure, c.created_at, c.subscription_id,
			COALESCE((SELECT invoice_no FROM payments WHERE checkout_id = c.id), ''),
			COALESCE((SELECT CAST(provider_invoice_id AS TEXT) FROM payments WHERE checkout_id = c.id), '')
		FROM checkouts c JOIN plans pl ON pl.id = c.plan_id WHERE c.token = ? AND c.user_id = ?`, token, p.UserID).
		Scan(&v.Token, &v.Kind, &v.Status, &v.Plan, &v.PlanName, &v.Period, &v.Trial, &v.AmountDue, &v.Then, &v.PayURL, &v.Failure,
			&v.CreatedAt, &subID, &v.InvoiceNo, &v.OrderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, err
	}
	if v.Status == "paid" && subID.Valid {
		var end sql.NullInt64
		if err := s.db.QueryRow(`SELECT current_period_end FROM subscriptions WHERE id = ? AND ended_at IS NULL`, subID.Int64).
			Scan(&end); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return v, err
		}
		v.NextChargeAt = nullable(end)
	}
	return v, nil
}

func (s *Service) handleQuote(w http.ResponseWriter, r *http.Request) {
	var in CheckoutInput
	if !decodeJSON(w, r, &in, 4<<10) {
		return
	}
	q, err := s.QuoteCheckout(principal(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *Service) handleCreateCheckout(w http.ResponseWriter, r *http.Request) {
	var in CheckoutInput
	if !decodeJSON(w, r, &in, 8<<10) {
		return
	}
	st, err := s.CreateCheckout(principal(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, st)
}

func (s *Service) handleCheckoutStatus(w http.ResponseWriter, r *http.Request) {
	if err := s.requirePayments(false); err != nil {
		writeServiceError(w, err)
		return
	}
	v, err := s.CheckoutStatus(principal(r), r.PathValue("token"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) handleCheckoutReturn(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path string `json:"path"`
	}
	if !decodeJSON(w, r, &in, 1<<10) {
		return
	}
	v, err := s.ReturnCheckout(principal(r), r.PathValue("token"), in.Path)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

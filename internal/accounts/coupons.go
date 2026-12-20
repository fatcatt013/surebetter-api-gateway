package accounts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rs/zerolog/log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// CouponView is one row of the admin coupons table (#a-coupons).
type CouponView struct {
	ID          int64   `json:"id"`
	Code        string  `json:"code"`
	Kind        string  `json:"kind"`     // percent, amount
	Value       int64   `json:"value"`    // percent or whole Kč
	Duration    string  `json:"duration"` // first, every
	PlanIDs     []int64 `json:"plan_ids"` // empty = every plan
	MaxUses     *int64  `json:"max_uses"`
	Redemptions int     `json:"redemptions"`
	ExpiresAt   *int64  `json:"expires_at"`
	Active      bool    `json:"active"`
	CreatedAt   int64   `json:"created_at"`
}

// CouponInput creates a coupon.
type CouponInput struct {
	Code      string  `json:"code"`
	Kind      string  `json:"kind"`
	Value     int64   `json:"value"`
	Duration  string  `json:"duration"`
	PlanIDs   []int64 `json:"plan_ids"`
	MaxUses   *int64  `json:"max_uses"`
	ExpiresAt *int64  `json:"expires_at"`
}

// CouponError: the code cannot be used; Reason is unknown, inactive, expired, used_up, already_used, not_for_plan or
// not_for_trial. Answered 400 {"error":"coupon_invalid","reason":…}.
type CouponError struct{ Reason string }

func (e *CouponError) Error() string { return "coupon_invalid: " + e.Reason }

var couponCodeRe = regexp.MustCompile(`^[A-Z0-9_-]{3,32}$`)

// couponRow is a usable coupon.
type couponRow struct {
	id, value, providerID int64
	code, kind, duration  string
}

const couponSelect = `SELECT c.id, c.code, c.kind, c.value, c.duration, c.plan_ids, c.max_uses, c.expires_at, c.active, c.created_at,
	(SELECT COUNT(*) FROM coupon_redemptions r WHERE r.coupon_id = c.id) FROM coupons c`

func scanCoupon(sc scanner) (CouponView, error) {
	var c CouponView
	var plans string
	var maxUses, expires sql.NullInt64
	if err := sc.Scan(&c.ID, &c.Code, &c.Kind, &c.Value, &c.Duration, &plans, &maxUses, &expires, &c.Active, &c.CreatedAt, &c.Redemptions); err != nil {
		return c, err
	}
	c.PlanIDs = []int64{}
	json.Unmarshal([]byte(plans), &c.PlanIDs)
	c.MaxUses, c.ExpiresAt = nullable(maxUses), nullable(expires)
	return c, nil
}

// ListCoupons lists every coupon, newest first.
func (s *Service) ListCoupons() ([]CouponView, error) {
	rows, err := s.db.Query(couponSelect + ` ORDER BY c.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CouponView{}
	for rows.Next() {
		c, err := scanCoupon(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) coupon(q querier, id int64) (CouponView, error) {
	c, err := scanCoupon(q.QueryRow(couponSelect+` WHERE c.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// couponForms is the FAPI form ids a coupon applies to: the paid offers (not trials) of its plans, or of every plan.
func couponForms(q rowsQuerier, planIDs []int64) ([]int64, error) {
	rows, err := q.Query(`SELECT plan_id, form_id FROM plan_offers WHERE kind <> 'trial' ORDER BY form_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := map[int64]bool{}
	for _, id := range planIDs {
		want[id] = true
	}
	out := []int64{}
	for rows.Next() {
		var plan, form int64
		if err := rows.Scan(&plan, &form); err != nil {
			return nil, err
		}
		if len(want) == 0 || want[plan] {
			out = append(out, form)
		}
	}
	return out, rows.Err()
}

// mirrorCoupon creates c's FAPI discount code (no transaction may be open).
func (s *Service) mirrorCoupon(c CouponView) (int64, error) {
	forms, err := couponForms(s.db, c.PlanIDs)
	if err != nil {
		return 0, err
	}
	in := fapi.NewDiscountCode{Code: c.Code, MaxUses: c.MaxUses, FormIDs: forms}
	if c.Kind == "percent" {
		in.Percent = c.Value
	} else {
		in.AmountKc = c.Value
	}
	if c.ExpiresAt != nil {
		in.EndDate = time.UnixMilli(*c.ExpiresAt).In(prague).Format("2006-01-02")
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	dc, err := s.pay.fapi.CreateDiscountCode(ctx, in)
	if err != nil {
		return 0, providerErr("create discount code", err)
	}
	return dc.ID, nil
}

// CreateCoupon validates in, creates the FAPI discount code, then stores the coupon (a FAPI failure stores nothing).
func (s *Service) CreateCoupon(a Actor, in CouponInput) (CouponView, error) {
	if err := s.requirePayments(false); err != nil {
		return CouponView{}, err
	}
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	switch {
	case !couponCodeRe.MatchString(in.Code):
		return CouponView{}, &FieldError{Field: "code"}
	case in.Kind != "percent" && in.Kind != "amount":
		return CouponView{}, &FieldError{Field: "kind"}
	case in.Value <= 0 || (in.Kind == "percent" && in.Value > 99) || in.Value > 1_000_000:
		return CouponView{}, &FieldError{Field: "value"}
	case in.Duration != "first" && in.Duration != "every":
		return CouponView{}, &FieldError{Field: "duration"}
	case in.MaxUses != nil && *in.MaxUses <= 0:
		return CouponView{}, &FieldError{Field: "max_uses"}
	case in.ExpiresAt != nil && *in.ExpiresAt <= s.nowMs():
		return CouponView{}, &FieldError{Field: "expires_at"}
	}
	var taken bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM coupons WHERE code = ?)`, in.Code).Scan(&taken); err != nil {
		return CouponView{}, err
	} else if taken {
		return CouponView{}, &FieldError{Field: "code"}
	}
	if in.PlanIDs == nil {
		in.PlanIDs = []int64{}
	}
	c := CouponView{Code: in.Code, Kind: in.Kind, Value: in.Value, Duration: in.Duration, PlanIDs: in.PlanIDs,
		MaxUses: in.MaxUses, ExpiresAt: in.ExpiresAt, Active: true}
	providerID, err := s.mirrorCoupon(c)
	if err != nil {
		return c, err
	}
	stored := false
	defer func() { // review 2, minor 11: a coupon we failed to store leaves no FAPI discount code behind
		if !stored {
			if err := s.queueTask(s.db, "delete_discount_code", 0, map[string]any{"provider_id": providerID}); err != nil {
				log.Error().Err(err).Int64("provider_id", providerID).Msg("billing: FAPI discount code left behind")
			}
			s.nudgeTasks()
		}
	}()
	plans, _ := json.Marshal(in.PlanIDs)
	tx, err := s.db.Begin()
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	now := s.nowMs()
	res, err := tx.Exec(`INSERT INTO coupons (code, kind, value, duration, plan_ids, max_uses, expires_at, active, provider_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`, in.Code, in.Kind, in.Value, in.Duration, string(plans), nullTime(in.MaxUses),
		nullTime(in.ExpiresAt), providerID, now, now)
	if err != nil {
		if isUnique(err) {
			return c, &FieldError{Field: "code"}
		}
		return c, err
	}
	c.ID, _ = res.LastInsertId()
	if err := s.writeAudit(tx, a.entry("coupon.created", "coupon", c.ID, c.Code, couponLabel(c))); err != nil {
		return c, err
	}
	if err := tx.Commit(); err != nil {
		return c, err
	}
	stored = true
	return s.coupon(s.db, c.ID)
}

// couponLabel is "−20 % · first payment" (audit detail, admin table).
func couponLabel(c CouponView) string {
	v := fmt.Sprintf("−%d %%", c.Value)
	if c.Kind == "amount" {
		v = fmt.Sprintf("−%d Kč", c.Value)
	}
	if c.Duration == "first" {
		return v + " · first payment"
	}
	return v + " · every payment"
}

// SetCouponActive switches a coupon off (the FAPI code is deleted by a task) or on again (a new FAPI code, now).
func (s *Service) SetCouponActive(a Actor, id int64, active bool) (CouponView, error) {
	if err := s.requirePayments(false); err != nil {
		return CouponView{}, err
	}
	c, err := s.coupon(s.db, id)
	if err != nil || c.Active == active {
		return c, err
	}
	var providerID int64
	if active {
		if providerID, err = s.mirrorCoupon(c); err != nil {
			return c, err
		}
	}
	stored := !active
	defer func() { // the new FAPI code is deleted again when we fail to store it (review 2, minor 11)
		if !stored {
			if err := s.queueTask(s.db, "delete_discount_code", 0, map[string]any{"provider_id": providerID}); err != nil {
				log.Error().Err(err).Int64("provider_id", providerID).Msg("billing: FAPI discount code left behind")
			}
			s.nudgeTasks()
		}
	}()
	tx, err := s.db.Begin()
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	var old sql.NullInt64
	if err := tx.QueryRow(`SELECT provider_id FROM coupons WHERE id = ?`, id).Scan(&old); err != nil {
		return c, err
	}
	if _, err := tx.Exec(`UPDATE coupons SET active = ?, provider_id = ?, updated_at = ? WHERE id = ?`,
		active, nullID(providerID), s.nowMs(), id); err != nil {
		return c, err
	}
	if !active && old.Valid {
		if err := s.queueTask(tx, "delete_discount_code", 0, map[string]any{"provider_id": old.Int64}); err != nil {
			return c, err
		}
	}
	action := "coupon.deactivated"
	if active {
		action = "coupon.activated"
	}
	if err := s.writeAudit(tx, a.entry(action, "coupon", id, c.Code, "")); err != nil {
		return c, err
	}
	if err := tx.Commit(); err != nil {
		return c, err
	}
	stored = true
	return s.coupon(s.db, id)
}

// checkCoupon finds code and checks it for userID buying planID (trial: a trial checkout).
func (s *Service) checkCoupon(q querier, code string, userID, planID int64, trial bool) (couponRow, error) {
	var r couponRow
	var plans string
	var maxUses, expires, provider sql.NullInt64
	var active bool
	var used, mine int
	err := q.QueryRow(`SELECT c.id, c.code, c.kind, c.value, c.duration, c.plan_ids, c.max_uses, c.expires_at, c.active, c.provider_id,
			(SELECT COUNT(*) FROM coupon_redemptions WHERE coupon_id = c.id),
			(SELECT COUNT(*) FROM coupon_redemptions WHERE coupon_id = c.id AND user_id = ?)
		FROM coupons c WHERE c.code = ?`, userID, strings.ToUpper(strings.TrimSpace(code))).
		Scan(&r.id, &r.code, &r.kind, &r.value, &r.duration, &plans, &maxUses, &expires, &active, &provider, &used, &mine)
	if errors.Is(err, sql.ErrNoRows) {
		return r, &CouponError{Reason: "unknown"}
	}
	if err != nil {
		return r, err
	}
	r.providerID = provider.Int64
	var ids []int64
	json.Unmarshal([]byte(plans), &ids)
	inPlans := len(ids) == 0
	for _, id := range ids {
		inPlans = inPlans || id == planID
	}
	switch {
	case !active:
		return r, &CouponError{Reason: "inactive"}
	case expires.Valid && expires.Int64 <= s.nowMs():
		return r, &CouponError{Reason: "expired"}
	case mine > 0:
		return r, &CouponError{Reason: "already_used"}
	case maxUses.Valid && int64(used) >= maxUses.Int64:
		return r, &CouponError{Reason: "used_up"}
	case !inPlans:
		return r, &CouponError{Reason: "not_for_plan"}
	case trial:
		return r, &CouponError{Reason: "not_for_trial"}
	}
	return r, nil
}

func (s *Service) handleListCoupons(w http.ResponseWriter, r *http.Request) {
	list, err := s.ListCoupons()
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"coupons": list})
}

func (s *Service) handleCreateCoupon(w http.ResponseWriter, r *http.Request) {
	var in CouponInput
	if !decodeJSON(w, r, &in, 4<<10) {
		return
	}
	c, err := s.CreateCoupon(ActorOf(r), in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Service) handleUpdateCoupon(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Active *bool `json:"active"`
	}
	if !decodeJSON(w, r, &in, 1<<10) {
		return
	}
	if in.Active == nil {
		writeServiceError(w, &FieldError{Field: "active"})
		return
	}
	c, err := s.SetCouponActive(ActorOf(r), id, *in.Active)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

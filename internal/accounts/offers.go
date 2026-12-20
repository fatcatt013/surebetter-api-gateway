package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// PlanOffer maps one offer of a plan to its FAPI sales form (Decision 4).
type PlanOffer struct {
	Kind     string `json:"kind"`      // monthly, quarterly, trial
	FormID   int64  `json:"form_id"`   // FAPI form id (discount codes are assigned to it)
	FormPath string `json:"form_path"` // FAPI form path (the embed script's ?id=)
	ItemCode string `json:"item_code"` // the form item's code: required, unique among the plan's offers (grant check, matching)
}

// OfferInput is one mapping in PUT /api/admin/plans/{id}/offers.
type OfferInput = PlanOffer

// Sellable says which offers of a public plan can be bought now.
type Sellable struct {
	Monthly   bool `json:"monthly"`
	Quarterly bool `json:"quarterly"`
	Trial     bool `json:"trial"`
}

var formPathRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// offerFor is the mapping of planID's offer kind; ErrNotSellable when it has none or it has no item code (review 2,
// I10: what was bought could not be proven).
func (s *Service) offerFor(q querier, planID int64, kind string) (PlanOffer, error) {
	o := PlanOffer{Kind: kind}
	err := q.QueryRow(`SELECT form_id, form_path, item_code FROM plan_offers WHERE plan_id = ? AND kind = ?`, planID, kind).
		Scan(&o.FormID, &o.FormPath, &o.ItemCode)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && strings.TrimSpace(o.ItemCode) == "") {
		return o, ErrNotSellable
	}
	return o, err
}

// planOffers lists planID's mappings (kind order monthly, quarterly, trial).
func planOffers(q rowsQuerier, planID int64) ([]PlanOffer, error) {
	rows, err := q.Query(`SELECT kind, form_id, form_path, item_code FROM plan_offers WHERE plan_id = ?
		ORDER BY CASE kind WHEN 'monthly' THEN 0 WHEN 'quarterly' THEN 1 ELSE 2 END`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlanOffer{}
	for rows.Next() {
		var o PlanOffer
		if err := rows.Scan(&o.Kind, &o.FormID, &o.FormPath, &o.ItemCode); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// SetPlanOffers replaces planID's offer mappings. Each needs an item code, unique among all plans' offers (review 2 I10,
// review 3 minor 3).
func (s *Service) SetPlanOffers(a Actor, planID int64, in []OfferInput) ([]PlanOffer, error) {
	defer s.clearPublicPlans()
	seen, codes := map[string]bool{}, map[string]bool{}
	for i := range in {
		o := &in[i]
		o.FormPath, o.ItemCode = strings.TrimSpace(o.FormPath), strings.TrimSpace(o.ItemCode)
		switch {
		case o.Kind != "monthly" && o.Kind != "quarterly" && o.Kind != "trial", seen[o.Kind]:
			return nil, &FieldError{Field: "kind"}
		case o.FormID <= 0:
			return nil, &FieldError{Field: "form_id"}
		case !formPathRe.MatchString(o.FormPath):
			return nil, &FieldError{Field: "form_path"}
		case o.ItemCode == "", len(o.ItemCode) > 64, codes[o.ItemCode]:
			return nil, &FieldError{Field: "item_code"}
		}
		seen[o.Kind], codes[o.ItemCode] = true, true
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	name, err := planName(tx, planID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	for _, o := range in { // unique across every plan's offers too (review 3, minor 3): the code tells what was bought
		var taken bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM plan_offers WHERE plan_id <> ? AND item_code = ?)`, planID, o.ItemCode).Scan(&taken); err != nil {
			return nil, err
		} else if taken {
			return nil, &FieldError{Field: "item_code"}
		}
	}
	if _, err := tx.Exec(`DELETE FROM plan_offers WHERE plan_id = ?`, planID); err != nil {
		return nil, err
	}
	var parts []string
	for _, o := range in {
		if _, err := tx.Exec(`INSERT INTO plan_offers (plan_id, kind, form_id, form_path, item_code) VALUES (?, ?, ?, ?, ?)`,
			planID, o.Kind, o.FormID, o.FormPath, o.ItemCode); err != nil {
			return nil, err
		}
		parts = append(parts, fmt.Sprintf("%s → form %d", o.Kind, o.FormID))
	}
	if err := s.writeAudit(tx, a.entry("plan.offers_changed", "plan", planID, name, strings.Join(parts, " · "))); err != nil {
		return nil, err
	}
	out, err := planOffers(tx, planID)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func (s *Service) handleSetPlanOffers(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Offers []OfferInput `json:"offers"`
	}
	if !decodeJSON(w, r, &in, 8<<10) {
		return
	}
	out, err := s.SetPlanOffers(ActorOf(r), id, in.Offers)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"offers": out})
}

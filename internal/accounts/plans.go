package accounts

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// PlanView is a plan as the admin Plans screen shows it.
type PlanView struct {
	ID             int64        `json:"id"`
	Slug           string       `json:"slug"`
	Name           string       `json:"name"`
	Visibility     string       `json:"visibility"` // public, hidden, invite_only
	SortOrder      int          `json:"sort_order"`
	MostPopular    bool         `json:"most_popular"`
	TrialDays      int          `json:"trial_days"`  // 0 = no trial
	TrialPrice     int64        `json:"trial_price"` // whole Kč
	PriceMonthly   int64        `json:"price_monthly"`
	PriceQuarterly *int64       `json:"price_quarterly"` // null = not sold quarterly
	Entitlements   Entitlements `json:"entitlements"`
	Offers         []PlanOffer  `json:"offers"` // FAPI form mappings (admin only; Phase 4)
	ArchivedAt     *int64       `json:"archived_at"`
	Subscribers    int          `json:"subscribers"` // current subscriptions (trialing, active, past due, free)
	Trialing       int          `json:"trialing"`
	MRR            int64        `json:"mrr"` // whole Kč a month: active and past due, quarterly / 3
}

const planSelect = `SELECT p.id, p.slug, p.name, p.visibility, p.sort_order, p.most_popular, p.trial_days, p.trial_price,
	(SELECT amount FROM plan_prices WHERE plan_id = p.id AND period = 'monthly'),
	(SELECT amount FROM plan_prices WHERE plan_id = p.id AND period = 'quarterly'),
	(SELECT group_concat(key) FROM plan_entitlements WHERE plan_id = p.id),
	p.archived_at
	FROM plans p`

type scanner interface{ Scan(dest ...any) error }

func scanPlan(sc scanner) (PlanView, error) {
	var p PlanView
	var monthly, quarterly, archived sql.NullInt64
	var keys sql.NullString
	if err := sc.Scan(&p.ID, &p.Slug, &p.Name, &p.Visibility, &p.SortOrder, &p.MostPopular, &p.TrialDays, &p.TrialPrice,
		&monthly, &quarterly, &keys, &archived); err != nil {
		return p, err
	}
	p.PriceMonthly = monthly.Int64
	p.PriceQuarterly = nullable(quarterly)
	p.Entitlements = parseEntitlements(keys.String)
	p.ArchivedAt = nullable(archived)
	return p, nil
}

// ListPlans returns every plan: the offered ones in their order, then the archived ones.
func (s *Service) ListPlans() ([]PlanView, error) {
	rows, err := s.db.Query(planSelect + ` ORDER BY p.archived_at IS NOT NULL, p.sort_order, p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlanView{}
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	counts, err := s.planCounts(s.db, s.nowMs())
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Offers, err = planOffers(s.db, out[i].ID); err != nil {
			return nil, err
		}
		counts.apply(&out[i])
	}
	return out, nil
}

// rowsQuerier is a *sql.DB or *sql.Tx that can also read several rows.
type rowsQuerier interface {
	querier
	Query(query string, args ...any) (*sql.Rows, error)
}

type planTally struct {
	subscribers, trialing int
	mrr                   int64
}

type planTallies map[int64]planTally

func (t planTallies) apply(p *PlanView) {
	c := t[p.ID]
	p.Subscribers, p.Trialing, p.MRR = c.subscribers, c.trialing, c.mrr
}

// planCounts tallies every plan's current subscriptions by their EFFECTIVE state (the one definition access uses, with
// the grace graceFor gives, not the raw grace_days setting): subscribers = entitled states (trialing, active, past due, cancels, free); trialing
// apart; MRR = active, past due and cancels at the monthly price (quarterly: ROUND(price / 3)), never trials or Free.
func (s *Service) planCounts(q rowsQuerier, now int64) (planTallies, error) {
	var grace sql.NullString
	if err := q.QueryRow(`SELECT value FROM settings WHERE key = 'grace_days'`).Scan(&grace); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	g := s.graceFor(grace.String) // the effective grace: at least 7 days while payments are on
	rows, err := q.Query(`SELECT plan_id, state, period, price, current_period_end, cancel_at FROM subscriptions WHERE ended_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := planTallies{}
	for rows.Next() {
		var planID int64
		var state string
		var period sql.NullString
		var price, end, cancel sql.NullInt64
		if err := rows.Scan(&planID, &state, &period, &price, &end, &cancel); err != nil {
			return nil, err
		}
		eff := effectiveState(state, end, cancel, now, g)
		if !entitledState(eff) {
			continue
		}
		c := out[planID]
		c.subscribers++
		switch eff {
		case StateTrialing:
			c.trialing++
		default:
			c.mrr += monthlyAmount(eff, period.String, price.Int64)
		}
		out[planID] = c
	}
	return out, rows.Err()
}

// monthlyAmount is the monthly amount a subscription in effective state eff contributes to MRR: active, past due and
// cancels at the monthly price (quarterly: ROUND(price / 3)), never trials or Free. planCounts and the customers list
// share it.
func monthlyAmount(eff, period string, price int64) int64 {
	switch eff {
	case StateActive, StatePastDue, StateCancels:
	default:
		return 0
	}
	switch period {
	case "monthly":
		return price
	case "quarterly":
		return int64(math.Round(float64(price) / 3))
	}
	return 0
}

// planByID is one plan (ErrNotFound when there is none).
func (s *Service) planByID(q rowsQuerier, id int64) (PlanView, error) {
	p, err := scanPlan(q.QueryRow(planSelect+` WHERE p.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	counts, err := s.planCounts(q, s.nowMs())
	if err != nil {
		return p, err
	}
	counts.apply(&p)
	if p.Offers, err = planOffers(q, p.ID); err != nil {
		return p, err
	}
	return p, nil
}

// maxPlanPrice caps a plan price (whole Kč).
const maxPlanPrice = 1_000_000

// PlanInput is a plan as the admin plan editor sends it.
type PlanInput struct {
	Name           string   `json:"name"`
	Visibility     string   `json:"visibility"` // "" = public
	PriceMonthly   int64    `json:"price_monthly"`
	PriceQuarterly *int64   `json:"price_quarterly"` // null = not sold quarterly
	TrialDays      int      `json:"trial_days"`      // 0, or 8–90 (a trial outlasts the 7-day withdrawal period)
	TrialPrice     int64    `json:"trial_price"`     // 0 when there is no trial; at most the monthly price
	MostPopular    bool     `json:"most_popular"`
	Entitlements   []string `json:"entitlements"`
}

// check normalises in and returns its entitlements; a FieldError names the first bad field.
func (in *PlanInput) check() (Entitlements, error) {
	in.Name = strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(in.Name); n < 1 || n > 40 {
		return 0, &FieldError{Field: "name"}
	}
	if in.Visibility == "" {
		in.Visibility = "public"
	}
	switch in.Visibility {
	case "public", "hidden", "invite_only":
	default:
		return 0, &FieldError{Field: "visibility"}
	}
	if in.PriceMonthly <= 0 || in.PriceMonthly > maxPlanPrice {
		return 0, &FieldError{Field: "price_monthly"}
	}
	if in.PriceQuarterly != nil && (*in.PriceQuarterly <= 0 || *in.PriceQuarterly > maxPlanPrice) {
		return 0, &FieldError{Field: "price_quarterly"}
	}
	if in.TrialDays != 0 && (in.TrialDays < 8 || in.TrialDays > 90) {
		return 0, &FieldError{Field: "trial_days"}
	}
	if in.TrialPrice < 0 || in.TrialPrice > in.PriceMonthly || (in.TrialDays == 0 && in.TrialPrice != 0) {
		return 0, &FieldError{Field: "trial_price"}
	}
	var ents Entitlements
	for _, k := range in.Entitlements {
		bit, ok := EntitlementOf(k)
		if !ok {
			return 0, &FieldError{Field: "entitlements"}
		}
		ents |= bit
	}
	if ents == 0 {
		return 0, &FieldError{Field: "entitlements"}
	}
	return ents, nil
}

// planSummary is a plan's audit detail: "590 Kč/month · 1500 Kč/quarter · trial 10 days for 49 Kč · arbs_prematch, bots".
func planSummary(in PlanInput, ents Entitlements) string {
	parts := []string{fmt.Sprintf("%d Kč/month", in.PriceMonthly)}
	if in.PriceQuarterly != nil {
		parts = append(parts, fmt.Sprintf("%d Kč/quarter", *in.PriceQuarterly))
	}
	if in.TrialDays > 0 {
		parts = append(parts, fmt.Sprintf("trial %d days for %d Kč", in.TrialDays, in.TrialPrice))
	}
	if in.Visibility != "public" {
		parts = append(parts, in.Visibility)
	}
	if in.MostPopular {
		parts = append(parts, "most popular")
	}
	return strings.Join(append(parts, strings.Join(ents.Keys(), ", ")), " · ")
}

// slugFold maps Czech and Slovak letters to ASCII so "Živě" becomes "zive", not "iv".
var slugFold = map[rune]rune{
	'á': 'a', 'ä': 'a', 'č': 'c', 'ď': 'd', 'é': 'e', 'ě': 'e', 'í': 'i', 'ĺ': 'l', 'ľ': 'l', 'ň': 'n',
	'ó': 'o', 'ô': 'o', 'ŕ': 'r', 'ř': 'r', 'š': 's', 'ť': 't', 'ú': 'u', 'ů': 'u', 'ý': 'y', 'ž': 'z',
}

// slugify makes a plan slug from its name: lower-case ASCII letters and digits (Czech letters folded), other runs
// as one dash.
func slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if f, ok := slugFold[r]; ok {
			r = f
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	if out := strings.TrimSuffix(b.String(), "-"); out != "" {
		return out
	}
	return "plan"
}

// uniqueSlug is base, or base-2, base-3… when taken.
func uniqueSlug(q querier, base string) (string, error) {
	for i := 1; ; i++ {
		slug := base
		if i > 1 {
			slug = fmt.Sprintf("%s-%d", base, i)
		}
		var n int
		if err := q.QueryRow(`SELECT COUNT(*) FROM plans WHERE slug = ?`, slug).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return slug, nil
		}
	}
}

// writePlanDetails sets plan id's prices (a provider item id already stored stays) and entitlements.
func writePlanDetails(q querier, id int64, in PlanInput, ents Entitlements) error {
	upsert := `INSERT INTO plan_prices (plan_id, period, amount) VALUES (?, ?, ?)
		ON CONFLICT (plan_id, period) DO UPDATE SET amount = excluded.amount`
	if _, err := q.Exec(upsert, id, "monthly", in.PriceMonthly); err != nil {
		return err
	}
	if in.PriceQuarterly != nil {
		if _, err := q.Exec(upsert, id, "quarterly", *in.PriceQuarterly); err != nil {
			return err
		}
	} else {
		// Not sold quarterly. plan_prices has no "not sold" flag, so a quarterly row the payment provider already
		// knows (provider_item_id set) cannot be dropped without losing that link: refuse, the plan is archived
		// instead (FieldError "price_quarterly"). A row without a provider item is just deleted.
		var item string
		err := q.QueryRow(`SELECT provider_item_id FROM plan_prices WHERE plan_id = ? AND period = 'quarterly'`, id).Scan(&item)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if item != "" {
			return &FieldError{Field: "price_quarterly"}
		}
		if _, err := q.Exec(`DELETE FROM plan_prices WHERE plan_id = ? AND period = 'quarterly'`, id); err != nil {
			return err
		}
	}
	if _, err := q.Exec(`DELETE FROM plan_entitlements WHERE plan_id = ?`, id); err != nil {
		return err
	}
	for _, k := range ents.Keys() {
		if _, err := q.Exec(`INSERT INTO plan_entitlements (plan_id, key) VALUES (?, ?)`, id, k); err != nil {
			return err
		}
	}
	return nil
}

// CreatePlan adds a plan at the end of the order, audited (plan.created). Most popular moves to it when set.
func (s *Service) CreatePlan(a Actor, in PlanInput) (PlanView, error) {
	defer s.clearPublicPlans()
	ents, err := in.check()
	if err != nil {
		return PlanView{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return PlanView{}, err
	}
	defer tx.Rollback()
	slug, err := uniqueSlug(tx, slugify(in.Name))
	if err != nil {
		return PlanView{}, err
	}
	var order int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) + 1 FROM plans`).Scan(&order); err != nil {
		return PlanView{}, err
	}
	if in.MostPopular {
		if _, err := tx.Exec(`UPDATE plans SET most_popular = 0 WHERE most_popular = 1`); err != nil {
			return PlanView{}, err
		}
	}
	now := s.nowMs()
	res, err := tx.Exec(`INSERT INTO plans (slug, name, visibility, sort_order, most_popular, trial_days, trial_price, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, slug, in.Name, in.Visibility, order, in.MostPopular, in.TrialDays, in.TrialPrice, now, now)
	if err != nil {
		return PlanView{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return PlanView{}, err
	}
	if err := writePlanDetails(tx, id, in, ents); err != nil {
		return PlanView{}, err
	}
	if err := s.writeAudit(tx, a.entry("plan.created", "plan", id, in.Name, planSummary(in, ents))); err != nil {
		return PlanView{}, err
	}
	if err := tx.Commit(); err != nil {
		return PlanView{}, err
	}
	return s.planByID(s.db, id)
}

// UpdatePlan replaces plan id's name, visibility, trial, prices and entitlements (slug and order stay), audited
// (plan.updated). New prices apply to new subscriptions only (a subscription keeps its locked price); new entitlements
// apply to every current subscriber at once. An archived plan is refused (restore it first).
func (s *Service) UpdatePlan(a Actor, id int64, in PlanInput) (PlanView, error) {
	defer s.clearPublicPlans()
	ents, err := in.check()
	if err != nil {
		return PlanView{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return PlanView{}, err
	}
	defer tx.Rollback()
	var archived sql.NullInt64
	var oldKeys sql.NullString
	err = tx.QueryRow(`SELECT archived_at, (SELECT group_concat(key) FROM plan_entitlements WHERE plan_id = plans.id)
		FROM plans WHERE id = ?`, id).Scan(&archived, &oldKeys)
	if errors.Is(err, sql.ErrNoRows) {
		return PlanView{}, ErrNotFound
	}
	if err != nil {
		return PlanView{}, err
	}
	if archived.Valid {
		return PlanView{}, ErrPlanArchived
	}
	if in.MostPopular {
		if _, err := tx.Exec(`UPDATE plans SET most_popular = 0 WHERE most_popular = 1 AND id != ?`, id); err != nil {
			return PlanView{}, err
		}
	}
	if _, err := tx.Exec(`UPDATE plans SET name = ?, visibility = ?, most_popular = ?, trial_days = ?, trial_price = ?, updated_at = ?
		WHERE id = ?`, in.Name, in.Visibility, in.MostPopular, in.TrialDays, in.TrialPrice, s.nowMs(), id); err != nil {
		return PlanView{}, err
	}
	if err := writePlanDetails(tx, id, in, ents); err != nil {
		return PlanView{}, err
	}
	if err := s.writeAudit(tx, a.entry("plan.updated", "plan", id, in.Name, planSummary(in, ents))); err != nil {
		return PlanView{}, err
	}
	// The subscribers are read before the commit (one connection: never s.db inside the transaction).
	var users []int64
	if parseEntitlements(oldKeys.String) != ents {
		if users, err = planSubscribers(tx, id); err != nil {
			return PlanView{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PlanView{}, err
	}
	// The edit is committed: whatever fails from here on is logged, never returned, and the subscribers are told.
	for _, u := range users {
		s.conns.AccessChanged(u)
	}
	p, err := s.planByID(s.db, id)
	if err != nil {
		log.Error().Err(err).Int64("plan", id).Msg("plan edited, reading it back failed")
		return PlanView{ID: id, Name: in.Name}, nil
	}
	return p, nil
}

// planSubscribers is the users with a current subscription on plan id.
func planSubscribers(q rowsQuerier, id int64) ([]int64, error) {
	rows, err := q.Query(`SELECT user_id FROM subscriptions WHERE plan_id = ? AND ended_at IS NULL`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var u int64
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetPlanArchived archives (hidden from sign-up, no longer most popular, its subscribers keep it) or restores (at the
// end of the order) plan id, audited (plan.archived / plan.restored). Archiving an archived plan or restoring an
// offered one changes nothing.
func (s *Service) SetPlanArchived(a Actor, id int64, archive bool) (PlanView, error) {
	defer s.clearPublicPlans()
	tx, err := s.db.Begin()
	if err != nil {
		return PlanView{}, err
	}
	defer tx.Rollback()
	var name string
	var archived sql.NullInt64
	err = tx.QueryRow(`SELECT name, archived_at FROM plans WHERE id = ?`, id).Scan(&name, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return PlanView{}, ErrNotFound
	}
	if err != nil {
		return PlanView{}, err
	}
	if archived.Valid == archive {
		return s.planByID(tx, id)
	}
	now := s.nowMs()
	action := "plan.archived"
	if archive {
		_, err = tx.Exec(`UPDATE plans SET archived_at = ?, most_popular = 0, updated_at = ? WHERE id = ?`, now, now, id)
	} else {
		action = "plan.restored"
		_, err = tx.Exec(`UPDATE plans SET archived_at = NULL, updated_at = ?,
			sort_order = (SELECT COALESCE(MAX(sort_order), 0) + 1 FROM plans WHERE archived_at IS NULL) WHERE id = ?`, now, id)
	}
	if err != nil {
		return PlanView{}, err
	}
	if err := s.writeAudit(tx, a.entry(action, "plan", id, name, "")); err != nil {
		return PlanView{}, err
	}
	if err := tx.Commit(); err != nil {
		return PlanView{}, err
	}
	return s.planByID(s.db, id)
}

// ReorderPlans sets the order of the offered (not archived) plans: ids must list each of them once (FieldError "ids"
// otherwise). Audited (plan.reordered, the names in their new order).
func (s *Service) ReorderPlans(a Actor, ids []int64) error {
	defer s.clearPublicPlans()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id, name FROM plans WHERE archived_at IS NULL`)
	if err != nil {
		return err
	}
	names := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		names[id] = name
	}
	if err := rows.Close(); err != nil {
		return err
	}
	seen := map[int64]bool{}
	var ordered []string
	for _, id := range ids {
		if _, ok := names[id]; !ok || seen[id] {
			return &FieldError{Field: "ids"}
		}
		seen[id] = true
		ordered = append(ordered, names[id])
	}
	if len(ids) != len(names) {
		return &FieldError{Field: "ids"}
	}
	for i, id := range ids {
		if _, err := tx.Exec(`UPDATE plans SET sort_order = ? WHERE id = ?`, i+1, id); err != nil {
			return err
		}
	}
	if err := s.writeAudit(tx, a.entry("plan.reordered", "plan", 0, "Plans", strings.Join(ordered, " · "))); err != nil {
		return err
	}
	return tx.Commit()
}

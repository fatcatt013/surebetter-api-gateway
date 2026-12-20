package accounts

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// PublicPlan is one plan as guests see it on /plans.
type PublicPlan struct {
	Slug                 string       `json:"slug"`
	Name                 string       `json:"name"`
	MostPopular          bool         `json:"most_popular"`
	TrialDays            int          `json:"trial_days"`  // 0 = no trial
	TrialPrice           int64        `json:"trial_price"` // whole Kč
	PriceMonthly         int64        `json:"price_monthly"`
	PriceQuarterly       *int64       `json:"price_quarterly"`        // null = not sold quarterly
	QuarterlyDiscountPct int          `json:"quarterly_discount_pct"` // against three months, rounded; 0 without quarterly
	Entitlements         Entitlements `json:"entitlements"`
	Sellable             Sellable     `json:"sellable"` // offers with a FAPI form; all false while payments are off
}

// LegalDoc is the current version of a legal document.
type LegalDoc struct {
	Version string `json:"version"`
	URL     string `json:"url"`
}

// PublicLegal is the current Terms, Privacy notice and withdrawal form (null = none published).
type PublicLegal struct {
	Terms      *LegalDoc `json:"terms"`
	Privacy    *LegalDoc `json:"privacy"`
	Withdrawal *LegalDoc `json:"withdrawal"`
}

// PublicPlans is GET /api/public/plans.
type PublicPlans struct {
	SignupMode   string       `json:"signup_mode"`        // open, invite_only
	EmailEnabled bool         `json:"email_enabled"`      // false only with EMAIL_PROVIDER=off: sign-up needs no code
	Payments     string       `json:"payments"`           // off (no provider), paused (Settings › Disconnect) or on
	FormURL      string       `json:"form_url,omitempty"` // FAPI's form host while payments are not off: the app loads the form script only from here
	Plans        []PublicPlan `json:"plans"`
	Legal        PublicLegal  `json:"legal"`
	Issuer       Issuer       `json:"issuer"` // the company on documents and in the legal texts (Settings › Issuer)
}

// publicPlansTTL is how long GET /api/public/plans is served from memory (an unauthenticated route: the cache keeps a
// flood of guests off SQLite). Plan, settings and Terms writes clear it at once.
const publicPlansTTL = 30 * time.Second

// publicCache holds the last PublicPlans answer. gen grows at each clear, so a read that started before a write is never
// stored after it.
type publicCache struct {
	mu  sync.Mutex
	gen uint64
	at  time.Time
	val *PublicPlans
}

// clearPublicPlans drops the cached /api/public/plans answer (deferred by every plan, settings and Terms write, so it
// runs after the commit).
func (s *Service) clearPublicPlans() {
	s.public.mu.Lock()
	s.public.gen++
	s.public.val = nil
	s.public.mu.Unlock()
}

// PublicPlans is the guests' plan list, from the 30 s cache when it is fresh.
func (s *Service) PublicPlans() (PublicPlans, error) {
	c := &s.public
	c.mu.Lock()
	if c.val != nil && s.now().Sub(c.at) < publicPlansTTL {
		v := *c.val
		c.mu.Unlock()
		return v, nil
	}
	gen := c.gen
	c.mu.Unlock()
	v, err := s.readPublicPlans()
	if err != nil {
		return v, err
	}
	c.mu.Lock()
	if c.gen == gen {
		c.val, c.at = &v, s.now()
	}
	c.mu.Unlock()
	return v, nil
}

// readPublicPlans lists the plans a guest may choose: public, not archived, with a monthly price, in their order.
func (s *Service) readPublicPlans() (PublicPlans, error) {
	set, err := s.readSettings(s.db)
	if err != nil {
		return PublicPlans{}, err
	}
	out := PublicPlans{SignupMode: set.SignupMode, EmailEnabled: s.EmailEnabled(), Plans: []PublicPlan{}, Legal: legalOf(set)}
	if err := settingJSON(s.db, "issuer", &out.Issuer); err != nil {
		return out, fmt.Errorf("setting issuer: %w", err)
	}
	if out.Payments, err = s.paymentsMode(s.db); err != nil {
		return out, err
	}
	if out.Payments != "off" {
		out.FormURL = s.pay.cfg.FormURL
	}
	rows, err := s.db.Query(planSelect + ` WHERE p.visibility = 'public' AND p.archived_at IS NULL ORDER BY p.sort_order, p.id`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var planIDs []int64
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return out, err
		}
		if p.PriceMonthly <= 0 {
			continue
		}
		pp := PublicPlan{Slug: p.Slug, Name: p.Name, MostPopular: p.MostPopular, TrialDays: p.TrialDays, TrialPrice: p.TrialPrice,
			PriceMonthly: p.PriceMonthly, PriceQuarterly: p.PriceQuarterly, Entitlements: p.Entitlements}
		if p.PriceQuarterly != nil {
			pp.QuarterlyDiscountPct = int(math.Round((1 - float64(*p.PriceQuarterly)/float64(p.PriceMonthly*3)) * 100))
		}
		out.Plans = append(out.Plans, pp)
		planIDs = append(planIDs, p.ID)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	if out.Payments == "off" {
		return out, nil
	}
	for i := range out.Plans {
		offers, err := planOffers(s.db, planIDs[i])
		if err != nil {
			return out, err
		}
		for _, o := range offers {
			if strings.TrimSpace(o.ItemCode) == "" { // not sellable without an item code (review 2, I10)
				continue
			}
			switch o.Kind {
			case "monthly":
				out.Plans[i].Sellable.Monthly = true
			case "quarterly":
				out.Plans[i].Sellable.Quarterly = out.Plans[i].PriceQuarterly != nil
			case "trial":
				out.Plans[i].Sellable.Trial = out.Plans[i].TrialDays > 0
			}
		}
	}
	return out, nil
}

// legalOf picks the current version of each legal document from the settings.
func legalOf(set AdminSettings) PublicLegal {
	var out PublicLegal
	for _, v := range set.TermsVersions {
		if !v.Current {
			continue
		}
		d := &LegalDoc{Version: v.Version, URL: v.URL}
		switch v.Kind {
		case "terms":
			out.Terms = d
		case "privacy":
			out.Privacy = d
		case "withdrawal":
			out.Withdrawal = d
		}
	}
	return out
}

// PublicHandler serves /api/public/*: read-only, no credential. Mount it on /api/public/.
func (s *Service) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/public/plans", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.PublicPlans()
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	return mux
}

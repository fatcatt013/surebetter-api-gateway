package accounts

import (
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// reconcileEvery is how often RunBilling reconciles with FAPI.
const reconcileEvery = 10 * time.Minute

// providerEventsKeep is how long webhook deliveries and applied alert ids are kept (review 2, minor 13).
const providerEventsKeep = 180 * 86_400_000

// pruneProviderEvents deletes provider events, applied alert ids and settled provider tasks (done, skipped) older than
// providerEventsKeep.
func (s *Service) pruneProviderEvents() {
	cut := s.nowMs() - providerEventsKeep
	if _, err := s.db.Exec(`DELETE FROM provider_events WHERE at < ?`, cut); err != nil {
		log.Warn().Err(err).Msg("billing: prune provider events")
	}
	if _, err := s.db.Exec(`DELETE FROM provider_alerts WHERE at < ?`, cut); err != nil {
		log.Warn().Err(err).Msg("billing: prune provider alerts")
	}
	// settled FAPI tasks (review 4, M3); queued, running and failed ones stay
	if _, err := s.db.Exec(`DELETE FROM provider_tasks WHERE status IN ('done', 'skipped') AND updated_at < ?`, cut); err != nil {
		log.Warn().Err(err).Msg("billing: prune provider tasks")
	}
}

// ReconcileOnce catches what a lost webhook missed (Decisions 27, 28): pending checkouts older than 24 h expire (an
// upgrade's unpaid invoice is cancelled at FAPI); a pending checkout older than 2 min whose customer has a paid FAPI
// invoice gets it processed; a subscription past its period end gets its periodic invoice's paid invoices processed;
// a paid payment without its tax document gets it. Each call runs FAPI reads outside every transaction.
func (s *Service) ReconcileOnce() {
	s.pruneProviderEvents()
	if s.pay == nil {
		return
	}
	now := s.nowMs()
	s.expireCheckouts(now)
	process := func(ids []int64) {
		for _, id := range ids {
			out, err := s.processInvoice(id)
			if err != nil {
				log.Warn().Err(err).Int64("invoice", id).Msg("billing: reconcile")
				continue
			}
			if out == "applied" || out == "flagged" || out == "updated" {
				s.recordProviderEvent("reconcile", strconv.FormatInt(id, 10), 200, out, nil)
			}
		}
	}
	ctx, cancel := fapiCtx()
	defer cancel()
	known := func(id int64) bool {
		var ok bool
		s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM payments WHERE provider_invoice_id = ? AND status NOT IN ('failed', 'cancelled'))`, id).Scan(&ok)
		return ok
	}
	var todo []int64
	for _, email := range s.queryStrings(`SELECT DISTINCT u.email FROM checkouts c JOIN users u ON u.id = c.user_id
		WHERE c.status = 'pending' AND c.kind = 'new' AND c.created_at <= ?`, now-2*60_000) {
		list, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{ClientEmail: email, Status: "paid", Limit: 5})
		if err != nil {
			log.Warn().Err(err).Msg("billing: reconcile by email")
			return
		}
		for _, inv := range list {
			if !known(inv.ID) {
				todo = append(todo, inv.ID)
			}
		}
	}
	for _, ref := range s.queryStrings(`SELECT provider_ref FROM subscriptions WHERE ended_at IS NULL AND provider_ref <> ''
		AND current_period_end <= ?`, now) {
		pid, _ := strconv.ParseInt(ref, 10, 64)
		list, err := s.pay.fapi.ListInvoices(ctx, fapi.InvoiceQuery{PeriodicInvoice: pid, Status: "paid", Limit: 3})
		if err != nil {
			log.Warn().Err(err).Msg("billing: reconcile renewals")
			return
		}
		for _, inv := range list {
			if !known(inv.ID) {
				todo = append(todo, inv.ID)
			}
		}
	}
	for _, id := range s.queryInts(`SELECT provider_invoice_id FROM payments WHERE status IN ('paid', 'partially_refunded', 'refunded')
		AND invoice_no = '' LIMIT 20`) {
		todo = append(todo, id)
	}
	cancel()
	process(todo)
	s.reconcileStops() // Task 17
}

// expireCheckouts expires pending checkouts older than 24 h and queues the cancel of an upgrade's unpaid invoice.
func (s *Service) expireCheckouts(now int64) {
	tx, err := s.db.Begin()
	if err != nil {
		log.Error().Err(err).Msg("billing: expire checkouts")
		return
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id, COALESCE(provider_invoice_id, 0), kind FROM checkouts WHERE status = 'pending' AND created_at <= ?`,
		now-24*3_600_000)
	if err != nil {
		log.Error().Err(err).Msg("billing: expire checkouts")
		return
	}
	type exp struct {
		id, inv int64
		kind    string
	}
	var list []exp
	for rows.Next() {
		var e exp
		if rows.Scan(&e.id, &e.inv, &e.kind) == nil {
			list = append(list, e)
		}
	}
	rows.Close()
	for _, e := range list {
		if _, err := tx.Exec(`UPDATE checkouts SET status = 'expired', updated_at = ? WHERE id = ?`, now, e.id); err != nil {
			log.Error().Err(err).Msg("billing: expire checkout")
			return
		}
		if e.kind == "upgrade" && e.inv != 0 {
			if err := s.queueTask(tx, "cancel_invoice", 0, map[string]any{"invoice": e.inv, "reason": "Upgrade not paid"}); err != nil {
				log.Error().Err(err).Msg("billing: queue cancel")
				return
			}
		}
	}
	if err := tx.Commit(); err != nil {
		log.Error().Err(err).Msg("billing: expire checkouts commit")
	}
}

// queryStrings / queryInts read one column (errors logged, empty result).
func (s *Service) queryStrings(q string, args ...any) []string {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		log.Error().Err(err).Msg("billing: query")
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if rows.Scan(&v) == nil {
			out = append(out, v)
		}
	}
	return out
}

func (s *Service) queryInts(q string, args ...any) []int64 {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		log.Error().Err(err).Msg("billing: query")
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		if rows.Scan(&v) == nil {
			out = append(out, v)
		}
	}
	return out
}

// reconcileStops finds FAPI-side stops whose form action was lost: open, not cancelled subscriptions renewing within
// 2 days whose periodic invoice FAPI reports suspended. A subscription with an unsettled activate (a resume FAPI has
// not got yet) is left alone (review 4, M5).
func (s *Service) reconcileStops() {
	now := s.nowMs()
	rows, err := s.db.Query(`SELECT `+subCols+` FROM subscriptions s WHERE ended_at IS NULL AND cancel_at IS NULL AND provider_ref <> ''
		AND current_period_end <= ? AND NOT EXISTS (SELECT 1 FROM provider_tasks t WHERE t.subscription_id = s.id AND t.kind = 'activate'
			AND t.status IN ('queued', 'running', 'failed'))`, now+2*86_400_000)
	if err != nil {
		log.Error().Err(err).Msg("billing: reconcile stops")
		return
	}
	var subs []subRow
	for rows.Next() {
		if r, err := scanSub(rows); err == nil {
			subs = append(subs, r)
		}
	}
	rows.Close()
	for _, sub := range subs {
		if sub.periodicID() == 0 {
			continue
		}
		st, err := s.providerStatus(sub)
		if err != nil || st != "suspended" {
			continue
		}
		if out, err := s.applyProviderStop(sub); err != nil {
			log.Error().Err(err).Msg("billing: reconcile stop")
		} else {
			s.recordProviderEvent("reconcile", "stop:"+strconv.FormatInt(sub.periodicID(), 10), 200, out, nil)
		}
	}
}

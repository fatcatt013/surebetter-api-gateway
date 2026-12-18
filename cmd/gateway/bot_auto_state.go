package main

import (
	"encoding/json"
	"regexp"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// Auto mode's memory of the user's orders (contract §5.4): today's orders as small records, rebuilt from bot_orders
// at the first use of the Prague day and kept current by the scheduler's transitions (autoTrackLocked); and the auto
// pause triggers (§6). Everything here is guarded by botHub.mu.

// autoRec is one of the user's orders of the day as auto mode reads it (app and auto, any state).
type autoRec struct {
	id, source, eventID, arbKey string
	dry                         bool   // class dry (dry_run)
	state                       string // waiting, running, placed, stopped, outcome_unknown or cashed_out
	stake                       int64  // as bot_orders.stake: the ordered stakes while open, then the counted stake
	legs                        []storedLeg
	accepted                    bool           // the agent accepted it (read back from a row: it has a flow or a leg step)
	stuck                       bool           // its flow went stuck
	firstSeen                   int64          // the arb's first_detected_at (auto orders); 0 = unknown
	created, sent, ended        int64          // Unix ms; 0 = not yet
	ledger                      map[int]string // the legs' ledger results (bot_ledger_legs.result) by leg; nil = none
}

func (r *autoRec) open() bool { return r.state == orderWaiting || r.state == orderRunning }

// oneSided: an ended order with exactly one leg reported placed, or cashed out (contract §1).
func (r *autoRec) oneSided() bool {
	return r.state == "cashed_out" || (!r.open() && placedLegs(r.legs) == 1)
}

// mayHavePlaced: a leg of the order may be on a bookmaker. A leg's ledger result decides when it has one (not_placed:
// it never reached the bookmaker, set by the owner or proven by the agent); else the agent's report (not reported
// counts as may). An order without legs may.
func (r *autoRec) mayHavePlaced() bool {
	if len(r.legs) == 0 {
		return true
	}
	for i, l := range r.legs {
		if res, ok := r.ledger[i]; ok {
			if res != notPlaced {
				return true
			}
		} else if l.Placed == nil || *l.Placed {
			return true
		}
	}
	return false
}

func placedLegs(legs []storedLeg) int {
	n := 0
	for _, l := range legs {
		if l.Placed != nil && *l.Placed {
			n++
		}
	}
	return n
}

// legCounts: the leg's stake counts for its bookmaker's day (book_day_stake): while its order is open, on
// outcome_unknown, or when the leg was placed (reported, else the order placed or cashed out).
func (r *autoRec) legCounts(l storedLeg) bool {
	switch {
	case r.open(), r.state == "outcome_unknown":
		return true
	case l.Placed != nil:
		return *l.Placed
	}
	return r.state == "placed" || r.state == "cashed_out"
}

// autoDay is a user's orders created in one Prague day [from, to) (Unix ms), and in prev those created in the hour
// before it (only the gap and the cool-down read them: they reach over midnight).
type autoDay struct {
	from, to int64
	recs     map[string]*autoRec
	prev     map[string]*autoRec
}

// autoCarry is how far before the day the gap (at most 3600 s) and the cool-down (2 min) look.
const autoCarry = time.Hour

// autoDayFrom is the start of the current Prague day (Unix ms): the skip-log counts' day.
func (b *botHub) autoDayFrom() int64 {
	from, _ := pragueDayOf(b.now())
	return from.UnixMilli()
}

// autoDayLocked is userID's orders of today, rebuilt from bot_orders when the day is not loaded or is over. The
// rebuild runs fx's queued writes first and reads under b.dbMu, as overDayLocked does, so it sees every earlier
// change; the open orders' memory (accepted, stuck) wins over their rows. b.mu must be held.
func (b *botHub) autoDayLocked(userID int64, fx *effects) (*autoDay, error) {
	from, to := pragueDayOf(b.now())
	if d := b.auto.days[userID]; d != nil && d.from == from.UnixMilli() {
		return d, nil
	}
	d := &autoDay{from: from.UnixMilli(), to: to.UnixMilli(), recs: map[string]*autoRec{}, prev: map[string]*autoRec{}}
	if b.acc != nil {
		b.dbMu.Lock()
		for _, w := range fx.writes {
			if err := w(); err != nil {
				log.Error().Err(err).Msg("bot database write failed")
			}
		}
		fx.writes = nil
		rows, err := b.acc.BotOrdersOfDay(userID, d.from-autoCarry.Milliseconds(), d.to)
		var ledger map[string]map[int]string
		if err == nil {
			ledger, err = b.acc.BotLedgerResultsOfDay(userID, d.from-autoCarry.Milliseconds(), d.to)
		}
		b.dbMu.Unlock()
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			r := recOfRow(row)
			r.ledger = ledger[row.ID]
			d.recsOf(row.CreatedAt)[row.ID] = r
		}
	}
	b.auto.days[userID] = d
	for _, o := range b.orders {
		if o.userID == userID {
			b.autoTrackLocked(o, o.state)
		}
	}
	return d, nil
}

// forgetAutoDayLocked drops userID's loaded day: the next pass rebuilds it from bot_orders and the ledger (after a
// leg's result was set). b.mu must be held.
func (b *botHub) forgetAutoDayLocked(userID int64) {
	delete(b.auto.days, userID)
}

// replaceRec puts an order's record (r, read again after a late change) in d, keeping the ledger results it had.
func (d *autoDay) replaceRec(createdAt int64, r *autoRec) {
	recs := d.recsOf(createdAt)
	if recs == nil {
		return
	}
	if old := recs[r.id]; old != nil {
		r.ledger = old.ledger
	}
	recs[r.id] = r
}

// recsOf is the map an order created at created (Unix ms) belongs in: recs (the day), prev (the hour before) or nil.
func (d *autoDay) recsOf(created int64) map[string]*autoRec {
	switch {
	case created >= d.from && created < d.to:
		return d.recs
	case created >= d.from-autoCarry.Milliseconds() && created < d.from:
		return d.prev
	}
	return nil
}

// recOfRow is a stored order as a record.
func recOfRow(r accounts.BotOrderRow) *autoRec {
	var legs []storedLeg
	var info orderInfo
	json.Unmarshal([]byte(r.LegsJSON), &legs) // written by the hub; unreadable → none
	json.Unmarshal([]byte(r.InfoJSON), &info)
	stepped := slices.ContainsFunc(legs, func(l storedLeg) bool { return l.StepAt > 0 })
	return &autoRec{id: r.ID, source: rowSource(r.Source), eventID: r.EventID, arbKey: r.ArbKey, dry: r.DryRun, state: r.State,
		stake: r.Stake, legs: legs, accepted: r.SentAt > 0 && (r.FlowJSON != "" || stepped), stuck: flowIsStuck(r.FlowJSON),
		firstSeen: info.FirstDetectedAt, created: r.CreatedAt, sent: r.SentAt, ended: r.EndedAt}
}

// autoTrackLocked copies o, now in state, into its user's day when that day is loaded and o was created in it (or
// in the hour before). b.mu must be held.
func (b *botHub) autoTrackLocked(o *botOrder, state string) {
	d := b.auto.days[o.userID]
	created := o.created.UnixMilli()
	if d == nil {
		return
	}
	recs := d.recsOf(created)
	if recs == nil {
		return
	}
	r := recs[o.id]
	if r == nil {
		r = &autoRec{id: o.id}
		recs[o.id] = r
	}
	r.source, r.eventID, r.arbKey, r.dry, r.state = o.sourceOrApp(), o.eventID, o.arbKey, o.dryRun, state
	r.legs = slices.Clone(o.legs)
	r.accepted = o.accepted
	r.stuck = flowIsStuck(o.flow) // the stored flow, as after a rebuild (contract §1)
	r.firstSeen, r.created = o.info.FirstDetectedAt, created
	if !o.sent.IsZero() {
		r.sent = o.sent.UnixMilli()
	}
	r.stake = o.stake
	if botEvents[state] { // final
		r.stake = o.countedStake(state)
		r.ended = b.now().UnixMilli()
	}
}

// lastRec is the newest record that keep accepts (by creation, then id); nil = none.
func (d *autoDay) lastRec(keep func(*autoRec) bool) *autoRec {
	var last *autoRec
	for _, r := range d.recs {
		if keep(r) && (last == nil || r.created > last.created || (r.created == last.created && r.id > last.id)) {
			last = r
		}
	}
	return last
}

// ── auto pause (contract §6) ──────────────────────────────────────────────────

// autoStreakStops is how many auto orders in a row may end stopped after accepted before auto pauses.
const autoStreakStops = 5

// reMarketStop matches a stop the market caused, not the bot (owner, 2026-12-15, after 5 such stops paused auto at
// 19:36): the agent's "<Book> <step>: odds dropped 2.37 → 2.30 · …" and "<Book> rejected the ticket: odds changed
// 1.54 → 1.35 · …". Such a stop neither counts toward autoStreakStops nor resets the count.
var reMarketStop = regexp.MustCompile(`(: odds dropped|rejected the ticket: odds changed) [0-9]+(\.[0-9]+)? → [0-9]+(\.[0-9]+)?`)

// marketStop says reason is a stop the market caused (reMarketStop).
func marketStop(reason string) bool { return reMarketStop.MatchString(reason) }

// autoOrderEndedLocked applies the auto pause triggers of o ending in state: outcome_unknown, a one-sided result, and
// the stop streak of auto orders (a placed auto order resets it; a stop the market caused, marketStop, is not counted). A confirmed cashout (cashed_out: the agent ends it so
// only once the site confirmed the cashout) leaves no bet open, so it never pauses; with its amount known
// (cashoutSettled) it also lifts the "Stuck order" pause this order raised (autoUnpauseStuckLocked). b.mu must be held.
func (b *botHub) autoOrderEndedLocked(o *botOrder, state, reason string, fx *effects) {
	rec := autoRec{state: state, legs: o.legs}
	switch {
	case state == "outcome_unknown":
		b.autoPauseLocked(o.userID, unknownPauseReason(o.id), o.id, o.codeID, o.dryRun, fx)
	case state == "cashed_out":
		if o.cashoutSettled(state) {
			b.autoUnpauseStuckLocked(o, fx)
		}
	case rec.oneSided():
		b.autoPauseLocked(o.userID, "One leg placed · order "+shortID(o.id), o.id, o.codeID, o.dryRun, fx)
	}
	if !o.isAuto() {
		return
	}
	switch {
	case state == "placed":
		b.auto.streak[o.userID] = 0
	case state == "stopped" && o.accepted && !marketStop(reason):
		b.auto.streak[o.userID]++
		if b.auto.streak[o.userID] >= autoStreakStops {
			b.auto.streak[o.userID] = 0
			b.autoPauseLocked(o.userID, "5 orders in a row stopped", "", 0, o.dryRun, fx)
		}
	}
}

// autoStuckLocked applies the stuck trigger: o's first flow with stuck not null. b.mu must be held.
func (b *botHub) autoStuckLocked(o *botOrder, fx *effects) {
	b.autoPauseLocked(o.userID, stuckPauseReason(o.id), o.id, o.codeID, o.dryRun, fx)
}

// stuckPauseReason is the auto pause reason of order id's stuck trigger.
func stuckPauseReason(id string) string { return "Stuck order · order " + shortID(id) }

// unknownPauseReason is the auto pause reason of order id's outcome_unknown trigger.
func unknownPauseReason(id string) string { return "Outcome unknown · order " + shortID(id) }

// autoUnpauseStuckLocked ends the auto pause that o's own stuck mode raised, now that o ended in a confirmed cashout
// with its amount (owner 2026-12-13, order 196aa0a6): autoUnpauseOwnLocked with o's stuck trigger. b.mu must be held.
func (b *botHub) autoUnpauseStuckLocked(o *botOrder, fx *effects) {
	b.autoUnpauseOwnLocked(o, []string{stuckPauseReason(o.id)}, "the stuck order's cashout is confirmed", fx)
}

// autoUnpauseOwnLocked ends the auto pause that o alone raised, now that o left nothing open (a confirmed stuck
// cashout; a lone pressed leg proven not placed, owner 2026-12-18 after order 0154f503): only when the pause's reason is
// one of o's own triggers (reasons) and o is the only order that paused it. Another order's pause, or one another order
// joined since, stays for the owner's Resume. As Resume: the reason and ids are cleared, the open "Auto paused" alerts
// resolved, {"type":"bot"} sent. why: the log's. b.mu must be held.
func (b *botHub) autoUnpauseOwnLocked(o *botOrder, reasons []string, why string, fx *effects) {
	st, ok := b.settings[o.userID]
	if !ok || !slices.Contains(reasons, st.AutoPausedReason) || !slices.Equal(pausedOrdersOf(st.AutoPausedOrders), []string{o.id}) {
		return
	}
	st.AutoPausedReason, st.AutoPausedOrders = "", "[]"
	b.saveSettingsLocked(o.userID, st, fx)
	fx.notify(o.userID)
	log.Info().Int64("user", o.userID).Str("order_id", o.id).Msg("bot auto resumed: " + why)
	if b.acc == nil {
		return
	}
	userID, at := o.userID, b.now().UnixMilli()
	var rows []accounts.BotAlertRow
	fx.write(func() error {
		var err error
		rows, err = b.acc.ResolveBotAlertsTitled(userID, titleAutoPaused, at)
		return err
	})
	fx.later = append(fx.later, func() {
		for _, row := range rows {
			b.reg.sendUser(userID, alertMessage(alertOfRow(row)))
		}
	})
}

// autoPauseLocked pauses userID's auto mode with reason, for orderID ("" = the streak) of agent codeID, unless the
// mode is off or the settings are not loaded. Already paused: the order id joins pausedOrders (at most 20, the oldest
// dropped) and the reason stays. A new pause raises the "Auto paused" attention alert (dry runs too, "· Dry run"
// added). b.mu must be held.
func (b *botHub) autoPauseLocked(userID int64, reason, orderID string, codeID int64, dry bool, fx *effects) {
	st, ok := b.settings[userID]
	if !ok {
		log.Error().Int64("user", userID).Str("reason", reason).Msg("bot auto pause not applied: settings unreadable (auto evaluates nothing for the user meanwhile)")
		return
	}
	if _, mode := b.autoModeLocked(userID); mode == autoOff {
		return
	}
	ids := pausedOrdersOf(st.AutoPausedOrders)
	if st.AutoPausedReason != "" {
		if orderID == "" || slices.Contains(ids, orderID) {
			return
		}
		ids = append(ids, orderID)
		if len(ids) > maxPausedOrders {
			ids = ids[len(ids)-maxPausedOrders:]
		}
		st.AutoPausedOrders = mustJSON(ids)
		b.saveSettingsLocked(userID, st, fx)
		fx.notify(userID)
		return
	}
	ids = []string{}
	if orderID != "" {
		ids = append(ids, orderID)
	}
	st.AutoPausedReason, st.AutoPausedOrders = reason, mustJSON(ids)
	b.saveSettingsLocked(userID, st, fx)
	fx.notify(userID)
	log.Warn().Int64("user", userID).Str("reason", reason).Msg("bot auto paused")
	if b.alerts == nil {
		return
	}
	detail := reason
	if dry {
		detail = joinDetail(reason, "Dry run")
	}
	b.raiseLocked(userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: codeID, OrderID: orderID,
		Title: titleAutoPaused, Detail: detail}, nil, fx)
}

// autoCooldown is how long a match rests after an auto order on it stopped after it was accepted.
const autoCooldown = 2 * time.Minute

// autoTries is the most auto orders of one class on one arb key a day.
const autoTries = 3

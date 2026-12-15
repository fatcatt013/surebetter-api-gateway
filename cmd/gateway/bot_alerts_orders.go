package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// orderResultTitles: the final states of a real order that make an info alert.
var orderResultTitles = map[string]string{"placed": "Placed", "cashed_out": "Cashed out", "stopped": "Stopped"}

// botStakeMismatchText is the text of the agent's stake-mismatch reason (bot 25ee011, STAKE_MISMATCH_TEXT in
// surebettor-bot src/worker/legRunner.ts; change both together): a confirmed leg whose confirmation shows another stake
// than the one typed adds "<Book> stake on the ticket 250 Kč, typed 25 Kč" to the final event's reason, joined with
// " · ", placed included.
const botStakeMismatchText = " stake on the ticket "

// stakeMismatchBooks returns the bookmakers named by the stake-mismatch parts of a final reason ("Fortuna"), in
// order; none when the reason carries no such part ("Confirmed late · …", "Other leg restaked …").
func stakeMismatchBooks(reason string) []string {
	var books []string
	for _, part := range strings.Split(reason, " · ") {
		if i := strings.Index(part, botStakeMismatchText); i > 0 {
			books = append(books, part[:i])
		}
	}
	return books
}

// flowIsStuck: the flow object (compactFlow's) has a non-null stuck.
func flowIsStuck(flow string) bool {
	var f struct {
		Stuck json.RawMessage `json:"stuck"`
	}
	return flow != "" && json.Unmarshal([]byte(flow), &f) == nil && len(f.Stuck) > 0 && string(f.Stuck) != "null"
}

// orderWhereLocked names o's windows and agent: "Tipsport 1, Betano 1 (Home PC)". b.mu must be held.
func (b *botHub) orderWhereLocked(o *botOrder) string {
	p := b.presenceLocked(o.userID, o.codeID)
	var wins []string
	for _, l := range o.legs {
		if l.WindowID == "" {
			continue
		}
		label := bookLabel(l.Bookmaker)
		if p != nil {
			for _, w := range p.windows {
				if w.ID == l.WindowID {
					label = windowText(w)
				}
			}
		}
		wins = append(wins, label)
	}
	name := ""
	if o.codeID != 0 {
		name = b.agentNameLocked(o.codeID)
	}
	switch {
	case len(wins) == 0:
		return name
	case name == "":
		return strings.Join(wins, ", ")
	}
	return strings.Join(wins, ", ") + " (" + name + ")"
}

// alertOrderEndLocked raises the alert of a real order that ends in state: outcome_unknown (attention; "· Bots
// paused" when this end pauses the user), placed, cashed_out, or stopped after the agent accepted it (info). A placed
// order whose reason carries the agent's stake mismatch (botStakeMismatchText) is an order alert of severity attention
// instead, "Stake differs on <Book>" with the reason in its detail; any other placed reason stays out. "Cashed out"
// stays an order alert but goes to every channel the order or the attention switches turn on (owner, 2026-12-15,
// order f7e3d96c: the "Stuck order" alert reached Telegram, its cashout and amount did not). Dry runs never alert.
// b.mu must be held.
func (b *botHub) alertOrderEndLocked(o *botOrder, state, reason string, pausing bool, fx *effects) {
	if b.alerts == nil || o.dryRun {
		return
	}
	where := b.orderWhereLocked(o)
	switch {
	case state == "outcome_unknown":
		d := joinDetail("Order "+shortID(o.id), where, reason)
		if pausing {
			d = joinDetail(d, "Bots paused")
		}
		b.raiseLocked(o.userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: o.codeID, OrderID: o.id,
			Title: titleOutcomeUnknown, Detail: d}, nil, fx)
	case state == "placed" && len(stakeMismatchBooks(reason)) > 0:
		b.raiseLocked(o.userID, botAlert{Kind: alertOrder, Severity: severityAttention, AgentID: o.codeID, OrderID: o.id,
			Title:  "Stake differs on " + strings.Join(stakeMismatchBooks(reason), " and "),
			Detail: joinDetail("Order "+shortID(o.id), o.info.Match, where, reason)}, nil, fx)
	case state == "placed" || state == "cashed_out" || (state == "stopped" && o.accepted):
		d := joinDetail("Order "+shortID(o.id), o.info.Match, where)
		switch {
		case o.cashoutSettled(state):
			d = joinDetail(d, cashoutSummary(o.legs), cashoutWhy(reason))
		case state != "placed":
			d = joinDetail(d, reason)
		}
		a := botAlert{Kind: alertOrder, Severity: severityInfo, AgentID: o.codeID, OrderID: o.id, Title: orderResultTitles[state], Detail: d}
		st := b.alertSettingsLocked(o.userID)
		ch := st.of(alertOrder)
		if state == "cashed_out" {
			ch.App = ch.App || st.Attention.App
			ch.Telegram = ch.Telegram || st.Attention.Telegram
		}
		b.raiseOnLocked(o.userID, a, ch, nil, fx)
	}
}

// kcAmount is an amount in Kč as the alerts write it: whole Kč grouped by thousands ("1 150"), else 2 decimals
// ("384.50").
func kcAmount(v float64) string {
	c := int64(math.Round(math.Abs(v) * 100))
	s := fmtKc(c / 100)
	if c%100 != 0 {
		s += fmt.Sprintf(".%02d", c%100)
	}
	return s
}

// cashoutResultText is an order's result after a cashout: "loss −16 Kč", "profit +20 Kč" or "result 0 Kč".
func cashoutResultText(r float64) string {
	switch c := math.Round(r * 100); {
	case c < 0:
		return "loss −" + kcAmount(r) + " Kč"
	case c > 0:
		return "profit +" + kcAmount(r) + " Kč"
	}
	return "result 0 Kč"
}

// cashoutSummary is the detail of an order ended in a confirmed cashout with its amount (cashoutSettled): "Tipsport
// cashed out 400 → 384 Kč · Fortuna not placed · loss −16 Kč" (rule 5's released leg is not named).
func cashoutSummary(legs []storedLeg) string {
	var parts []string
	var result float64
	for _, l := range legs {
		switch {
		case l.Placed != nil && *l.Placed && l.Cashout != nil:
			parts = append(parts, bookLabel(l.Bookmaker)+" cashed out "+kcAmount(l.Stake)+" → "+kcAmount(*l.Cashout)+" Kč")
			result += *l.Cashout - l.Stake
		case !l.Released:
			parts = append(parts, bookLabel(l.Bookmaker)+" not placed")
		}
	}
	return joinDetail(append(parts, cashoutResultText(result))...)
}

// cashoutWhy is the agent's reason of a confirmed cashout without its own cashout parts (cashoutSummary says them):
// the parts before "<first leg> cashed out" / "cashed out <amount>" (why the other leg was not placed: "Fortuna
// rejected the ticket: odds changed 2.26 → 2.19"; "Giant error"), and a stake mismatch after them.
func cashoutWhy(reason string) string {
	var kept []string
	cut := false
	for _, p := range strings.Split(reason, " · ") {
		if !cut && (strings.HasSuffix(p, " cashed out") || strings.HasPrefix(p, "cashed out ")) {
			cut = true
			continue
		}
		if !cut || strings.Contains(p, botStakeMismatchText) {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " · ")
}

// alertStuckLocked raises the attention alert of a real order that entered stuck mode. b.mu must be held.
func (b *botHub) alertStuckLocked(o *botOrder, fx *effects) {
	if b.alerts == nil {
		return
	}
	b.raiseLocked(o.userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: o.codeID, OrderID: o.id,
		Title: titleStuck, Detail: joinDetail("Order "+shortID(o.id), b.orderWhereLocked(o))}, nil, fx)
}

// alertRecoveredLocked raises the attention alert of a real order the previous gateway process left running (it ends
// outcome_unknown · "Gateway restarted"). b.mu must be held.
func (b *botHub) alertRecoveredLocked(o accounts.BotOrderRow, pausing bool, fx *effects) {
	if b.alerts == nil || o.DryRun {
		return
	}
	d := joinDetail("Order "+shortID(o.ID), o.Agent, o.Reason)
	if pausing {
		d = joinDetail(d, "Bots paused")
	}
	b.raiseLocked(o.UserID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: o.CodeID, OrderID: o.ID,
		Title: titleOutcomeUnknown, Detail: d}, nil, fx)
}

// resolveOrderAlerts resolves the open attention alerts of userID's order orderID (marked Checked) and tells the app.
// Call it without b.mu.
func (b *botHub) resolveOrderAlerts(userID int64, orderID string) {
	if b.acc == nil {
		return
	}
	rows, err := b.acc.ResolveBotOrderAlerts(userID, orderID, b.now().UnixMilli())
	if err != nil {
		log.Error().Err(err).Str("order_id", orderID).Msg("bot alerts: resolving a checked order's alerts failed")
		return
	}
	for _, row := range rows {
		b.reg.sendUser(userID, alertMessage(alertOfRow(row)))
	}
}

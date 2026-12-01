package main

import (
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
)

// The low-balance alert (contract 2026-12-01-bot-balance-alert-contract.md): a window's balance read below its
// bookmaker's limit raises one alert (kind balance, scope = the window), a read at or above the limit resolves it, and
// the next drop raises a new one. A window without a read (null, an older agent, offline) changes nothing.

// balRead is a window's latest balance read as the balance alerts keep it.
type balRead struct {
	book   string
	label  string // "Betano 1"
	amount float64
}

func balanceScope(userID, codeID int64, windowID string) alertScope {
	return alertScope{kind: alertBalance, userID: userID, codeID: codeID, windowID: windowID}
}

// bookOfWindowID is a window id's bookmaker: tipsport-2 → tipsport.
func bookOfWindowID(windowID string) string {
	if i := strings.LastIndexByte(windowID, '-'); i >= 0 {
		return windowID[:i]
	}
	return windowID
}

// balanceLimitsLocked is userID's balance limits; false when the user's switches are not known (not cached: the read
// failed or never ran), when balance reads must change nothing. b.mu must be held; b.alerts not nil.
func (b *botHub) balanceLimitsLocked(userID int64) (map[string]int64, bool) {
	st, ok := b.alerts.settings[userID]
	if !ok {
		return nil, false
	}
	return st.Balance.Limits, true
}

// alertBalancesLocked follows the windows of codeID's last status (p.windows) for the balance alerts: a window with a
// read is kept as its latest read and checked against its bookmaker's limit; a window gone from the status forgets
// its read and resolves its open balance alert. b.mu must be held.
func (b *botHub) alertBalancesLocked(userID, codeID int64, p *botPresence, fx *effects) {
	if b.alerts == nil {
		return
	}
	limits, known := b.balanceLimitsLocked(userID)
	seen := map[string]bool{}
	for _, w := range p.windows {
		seen[w.ID] = true
		if p.proto < balanceProto || w.Balance == nil || w.Balance.Null {
			continue // no read: nothing changes
		}
		sc := balanceScope(userID, codeID, w.ID)
		rd := balRead{book: w.Bookmaker, label: windowText(w), amount: w.Balance.Amount}
		b.alerts.balReads[sc] = rd
		if known {
			b.checkBalanceLocked(sc, rd, limits, fx)
		}
	}
	gone := func(sc alertScope) bool {
		return sc.kind == alertBalance && sc.userID == userID && sc.codeID == codeID && !seen[sc.windowID]
	}
	for sc := range b.alerts.balReads {
		if gone(sc) {
			delete(b.alerts.balReads, sc)
		}
	}
	var vanished []alertScope
	for sc := range b.alerts.open {
		if gone(sc) {
			vanished = append(vanished, sc)
		}
	}
	slices.SortFunc(vanished, compareScopes)
	for _, sc := range vanished {
		b.resolveLocked(sc, fx)
	}
}

// checkBalanceLocked raises sc's balance alert when rd is below its bookmaker's limit and none is open, and resolves
// the open one when it is not below (at or above the limit, or no limit). b.mu must be held; b.alerts not nil.
func (b *botHub) checkBalanceLocked(sc alertScope, rd balRead, limits map[string]int64, fx *effects) {
	limit, ok := limits[rd.book]
	if !ok || rd.amount >= float64(limit) {
		b.resolveLocked(sc, fx)
		return
	}
	if b.alerts.open[sc] != nil {
		return // one alert per drop
	}
	b.raiseLocked(sc.userID, botAlert{Kind: alertBalance, Severity: severityProblem, AgentID: sc.codeID, WindowID: sc.windowID,
		Title:  "Not enough money at " + bookLabel(rd.book) + " (" + fmtKc(floorKc(rd.amount)) + " Kč)",
		Detail: joinDetail(rd.label+" ("+b.agentNameLocked(sc.codeID)+")", "limit "+fmtKc(limit)+" Kč")}, &sc, fx)
}

// alertBalanceLimitsLocked applies userID's balance limits (just changed) to the latest reads: each window with a read
// raises or resolves as its read says; an open balance alert of a window without a read (read back after a restart)
// resolves when its bookmaker has no limit any more. b.mu must be held; b.alerts not nil.
func (b *botHub) alertBalanceLimitsLocked(userID int64, fx *effects) {
	limits, known := b.balanceLimitsLocked(userID)
	if !known {
		return
	}
	var scopes []alertScope
	for sc := range b.alerts.balReads {
		if sc.userID == userID {
			scopes = append(scopes, sc)
		}
	}
	for sc := range b.alerts.open {
		if sc.kind == alertBalance && sc.userID == userID {
			if _, ok := b.alerts.balReads[sc]; !ok {
				scopes = append(scopes, sc)
			}
		}
	}
	slices.SortFunc(scopes, compareScopes)
	for _, sc := range scopes {
		if rd, ok := b.alerts.balReads[sc]; ok {
			b.checkBalanceLocked(sc, rd, limits, fx)
		} else if _, ok := limits[bookOfWindowID(sc.windowID)]; !ok {
			b.resolveLocked(sc, fx)
		}
	}
}

// loadBalanceAlerts reads back the balance alerts the previous process left unresolved (dismissed or not), so each
// keeps its window's scope: a balance still below raises nothing new, and the next read at or above resolves it. Call
// it at start, without b.mu.
func (b *botHub) loadBalanceAlerts() {
	if b.acc == nil {
		return
	}
	rows, err := b.acc.OpenBotBalanceAlerts()
	if err != nil {
		log.Error().Err(err).Msg("bot alerts: reading the open balance alerts failed")
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.alerts == nil {
		return
	}
	for _, row := range rows {
		b.alerts.open[balanceScope(row.UserID, row.AgentCodeID, row.WindowID)] = &openAlert{alert: alertOfRow(row), stored: true}
	}
	if len(rows) > 0 {
		log.Info().Int("open", len(rows)).Msg("bot balance alerts read back")
	}
}

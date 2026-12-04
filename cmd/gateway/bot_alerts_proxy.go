package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// eventProxySafetyClose is the agent's event when it closed a proxied window's Chrome to protect the real IP
// (contract §8.9, protocol 10): a Chrome without a verified relay, or a launch-time or periodic real_ip.
const eventProxySafetyClose = "proxy_safety_close"

// alertProxySafety is the scope kind of a window's proxy safety alert. The alert itself is stored as kind attention
// with agentId and windowId set (orderId when a leg ran), titled accounts.ProxySafetyTitlePrefix + "<window> closed";
// at most one is open per (agent, window) and only the owner's dismissal ends it.
const alertProxySafety = "proxy_safety"

// maxSafetyReason is the longest proxy_safety_close reason (characters).
const maxSafetyReason = 200

func proxySafetyScope(userID, codeID int64, windowID string) alertScope {
	return alertScope{kind: alertProxySafety, userID: userID, codeID: codeID, windowID: windowID}
}

// handleProxySafetyClose is POST /api/me/bot/events with event proxy_safety_close: 204; 400 bad_event without a
// window_id (windowIDPattern, like the other window routes) or a reason (1–200 characters, no control character), 400
// unknown_order for an order_id that is not one of this user's orders; 500 when the order lookup failed (the agent
// posts it again).
func (b *botHub) handleProxySafetyClose(w http.ResponseWriter, r *http.Request, in botEventIn) {
	// Only protocol-10 agents send it (an older agent has no proxies); the gateway does not check the protocol.
	if !windowIDPattern.MatchString(in.WindowID) || strings.TrimSpace(in.Reason) == "" || runeLen(in.Reason) > maxSafetyReason || !noControl(in.Reason) || !utf8.ValidString(in.Reason) ||
		runeLen(in.OrderID) > 64 {
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
		return
	}
	p := principalOf(r)
	switch err := b.proxySafetyClose(p.UserID, p.CodeID, in); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errUnknownOrder):
		accounts.WriteError(w, http.StatusBadRequest, "unknown_order")
	default:
		log.Error().Err(err).Msg("bot proxy safety close failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
	}
}

// proxySafetyClose raises (or updates) the window's proxy safety alert at once and relays the event to the user's app
// sockets. in.OrderID, when set, must be userID's order (errUnknownOrder). Call it without b.mu.
func (b *botHub) proxySafetyClose(userID, codeID int64, in botEventIn) error {
	arbKey := ""
	if in.OrderID != "" {
		b.mu.Lock()
		o := b.orders[in.OrderID]
		live := o != nil && o.userID == userID
		if live {
			arbKey = o.arbKey
		}
		b.mu.Unlock()
		if !live {
			if b.acc == nil {
				return errUnknownOrder
			}
			row, found, err := b.acc.BotOrderByID(userID, in.OrderID)
			if err != nil {
				return err
			}
			if !found {
				return errUnknownOrder
			}
			arbKey = row.ArbKey
		}
	}
	b.loadAlertSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	b.alertProxySafetyLocked(userID, codeID, in.WindowID, in.Reason, in.OrderID, fx)
	payload, _ := json.Marshal(botEventMsg{Type: "botEvent", OrderID: in.OrderID, ArbKey: arbKey, Event: eventProxySafetyClose,
		Reason: in.Reason, WindowID: in.WindowID, AgentID: codeID}) // plain struct: cannot fail
	fx.events = append(fx.events, userMsg{userID: userID, payload: payload})
	b.release(fx)
	log.Warn().Int64("user", userID).Int64("code", codeID).Str("window", in.WindowID).Str("order_id", in.OrderID).Str("reason", in.Reason).
		Msg("bot proxy safety close")
	return nil
}

// safetyWindowLabel is the window as the other window alerts name it ("Betano 2"): from codeID's last status, else
// from its id.
func (b *botHub) safetyWindowLabelLocked(userID, codeID int64, windowID string) string {
	if p := b.presenceLocked(userID, codeID); p != nil {
		if i := slices.IndexFunc(p.windows, func(w botWindow) bool { return w.ID == windowID }); i >= 0 {
			return windowText(p.windows[i])
		}
	}
	return loginWindowLabel(windowID)
}

// alertProxySafetyLocked raises the window's proxy safety alert (kind attention, no grace), or, while one is open in
// the app, sets its detail, order and time (the row and the app; no second Telegram message). An open one that never
// reached the app ("In the app" off for attention) is dropped and raised anew, so every close reaches Telegram and a
// close after the switch is back on is stored. b.mu must be held.
//
// Known race, left as is (review of cd253ba): a close between the app's dismiss (its row written) and alertsDismissed
// updates the dismissed row and sends it with dismissedAt 0; the dismiss handler's own message follows, so the app
// ends dismissed, but that close raised no new alert.
func (b *botHub) alertProxySafetyLocked(userID, codeID int64, windowID, reason, orderID string, fx *effects) {
	if b.alerts == nil || b.alerts.revoked[codeID] {
		return
	}
	detail := reason
	if orderID != "" {
		detail = joinDetail(reason, "order "+shortID(orderID))
	}
	sc := proxySafetyScope(userID, codeID, windowID)
	if oa := b.alerts.open[sc]; oa != nil && !oa.stored {
		delete(b.alerts.open, sc)
	} else if oa != nil {
		oa.alert.Detail, oa.alert.OrderID, oa.alert.CreatedAt = detail, orderID, b.now().UnixMilli()
		if b.acc != nil {
			id, at := oa.alert.ID, oa.alert.CreatedAt
			fx.write(func() error { return b.acc.UpdateBotAlertDetail(id, orderID, detail, at) })
		}
		if oa.alert.DismissedAt == 0 {
			fx.events = append(fx.events, userMsg{userID: userID, payload: alertMessage(oa.alert)})
		}
		return
	}
	b.raiseLocked(userID, botAlert{Kind: alertAttention, Severity: severityAttention, AgentID: codeID, WindowID: windowID, OrderID: orderID,
		Title: accounts.ProxySafetyTitlePrefix + b.safetyWindowLabelLocked(userID, codeID, windowID) + " closed", Detail: detail}, &sc, fx)
}

// forgetPrunedSafetyLocked drops the open proxy safety alerts created before cutoffMs, whose rows the prune is about
// to delete (a close updates createdAt, so these saw none for the retention): the next close raises a new one instead of
// updating a deleted row. Every earlier row write is done while b.mu is held (release), so a kept entry's row has the
// same createdAt and survives the prune. b.mu must be held.
func (b *botHub) forgetPrunedSafetyLocked(cutoffMs int64) {
	if b.alerts == nil {
		return
	}
	for sc, oa := range b.alerts.open {
		if sc.kind == alertProxySafety && oa.alert.CreatedAt < cutoffMs {
			delete(b.alerts.open, sc)
		}
	}
}

// loadProxySafetyAlerts reads back the open proxy safety alerts the previous process left, so a repeat updates them.
// Call it at start, without b.mu.
func (b *botHub) loadProxySafetyAlerts() {
	if b.acc == nil {
		return
	}
	rows, err := b.acc.OpenBotProxySafetyAlerts()
	if err != nil {
		log.Error().Err(err).Msg("bot alerts: reading the open proxy safety alerts failed")
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.alerts == nil {
		return
	}
	for _, row := range rows {
		b.alerts.open[proxySafetyScope(row.UserID, row.AgentCodeID, row.WindowID)] = &openAlert{alert: alertOfRow(row), stored: true}
	}
	if len(rows) > 0 {
		log.Info().Int("open", len(rows)).Msg("bot proxy safety alerts read back")
	}
}

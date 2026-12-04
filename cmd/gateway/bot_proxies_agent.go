package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The agent's side of the bot proxies (contract 2026-12-04-bot-proxies-contract.md §4.2): its windows' proxies, the
// reveal of a login, the check results, and the grants a proxy_check command gives. The app's side is bot_proxies.go.

// revealsPerProxyDay caps the reveals of one proxy's login per Prague day.
const revealsPerProxyDay = 200

// checkGrantFor is how long a proxy_check command lets its agent reveal and report that proxy.
const checkGrantFor = 120 * time.Second

var (
	errNoProxyLogin   = errors.New("no_login")
	errTooManyProxyRv = errors.New("too_many_reveals")
)

// proxyGrantKey is a proxy_check command's grant: the agent it went to and the proxy.
type proxyGrantKey struct{ codeID, proxyID int64 }

// pruneGrantsLocked drops the grants older than checkGrantFor. b.mu must be held.
func (b *botHub) pruneGrantsLocked() {
	now := b.now()
	for k, at := range b.proxyGrants {
		if now.Sub(at) > checkGrantFor {
			delete(b.proxyGrants, k)
		}
	}
}

// proxyVisible: proxyID is assigned to one of codeID's windows, or a proxy_check command for it went to codeID in the
// last 120 s.
func (b *botHub) proxyVisible(codeID, proxyID int64) (bool, error) {
	b.mu.Lock()
	b.pruneGrantsLocked()
	_, granted := b.proxyGrants[proxyGrantKey{codeID, proxyID}]
	b.mu.Unlock()
	if granted {
		return true, nil
	}
	return b.acc.ProxyAssignedToCode(codeID, proxyID)
}

// ownProxyView is one window in GET /api/me/bot/proxies/mine: no user name, no password.
type ownProxyView struct {
	WindowID string        `json:"windowId"`
	Proxy    ownProxyEntry `json:"proxy"`
}

type ownProxyEntry struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	HasLogin  bool   `json:"hasLogin"`
	UpdatedAt int64  `json:"updatedAt"`
}

// ownProxyEntryOf is p without its login: a mine entry's proxy, and a proxy_check command's.
func ownProxyEntryOf(p accounts.BotProxyRow) ownProxyEntry {
	return ownProxyEntry{ID: p.ID, Name: p.Name, Type: p.Type, Host: p.Host, Port: p.Port, HasLogin: p.Secret != nil, UpdatedAt: p.UpdatedAt}
}

// handleOwnProxies is GET /api/me/bot/proxies/mine: every assignment of the calling agent's windows.
func (b *botHub) handleOwnProxies(w http.ResponseWriter, r *http.Request) {
	rows, err := b.acc.ListProxiesOfCode(principalOf(r).CodeID)
	if err != nil {
		log.Error().Err(err).Msg("bot own proxies list failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	out := make([]ownProxyView, 0, len(rows))
	for _, wp := range rows {
		out = append(out, ownProxyView{WindowID: wp.WindowID, Proxy: ownProxyEntryOf(wp.Proxy)})
	}
	accounts.WriteJSON(w, http.StatusOK, map[string][]ownProxyView{"windows": out})
}

// handleRevealProxy is POST /api/me/bot/proxies/{id}/reveal: the proxy's login in clear for the calling agent,
// checked in order: its bot socket attached (409 agent_offline) over TLS (403 https_required), the proxy visible to
// it (404 unknown_proxy), a login (404 no_login), under the day's cap (429 too_many_reveals), and it decrypts (409
// proxy_failing). A reveal counts in the same transaction.
func (b *botHub) handleRevealProxy(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r)
	b.mu.Lock()
	pres := b.presenceLocked(p.UserID, p.CodeID)
	attached, secure := pres != nil, pres != nil && pres.client.secure
	b.mu.Unlock()
	if !attached {
		accounts.WriteError(w, http.StatusConflict, "agent_offline")
		return
	}
	if !secure {
		accounts.WriteError(w, http.StatusForbidden, "https_required")
		return
	}
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	if visible, err := b.proxyVisible(p.CodeID, id); err != nil {
		log.Error().Err(err).Int64("proxy", id).Msg("bot proxy visibility lookup failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	} else if !visible {
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
		return
	}
	day := b.now().In(prague).Format("2006-01-02")
	var username, password string
	var updatedAt int64
	err := b.acc.RevealBotProxy(id, day, func(row accounts.BotProxyRow, today int) error {
		if row.UserID != p.UserID {
			return accounts.ErrUnknownProxy
		}
		if row.Secret == nil {
			return errNoProxyLogin
		}
		if today >= revealsPerProxyDay {
			return errTooManyProxyRv
		}
		u, pw, err := b.openStoredProxy(row)
		if err != nil {
			return err
		}
		username, password, updatedAt = u, pw, row.UpdatedAt
		return nil
	})
	switch {
	case errors.Is(err, accounts.ErrUnknownProxy):
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
	case errors.Is(err, errNoProxyLogin):
		accounts.WriteError(w, http.StatusNotFound, "no_login")
	case errors.Is(err, errTooManyProxyRv):
		accounts.WriteError(w, http.StatusTooManyRequests, "too_many_reveals")
	case errors.Is(err, errProxyFailing):
		accounts.WriteError(w, http.StatusConflict, "proxy_failing")
	case err != nil:
		log.Error().Err(err).Int64("code", p.CodeID).Int64("proxy", id).Msg("bot proxy reveal failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
	default:
		log.Info().Int64("user", p.UserID).Int64("code", p.CodeID).Int64("proxy", id).Msg("bot proxy revealed")
		accounts.WriteJSON(w, http.StatusOK, revealAnswer{Username: username, Password: password, UpdatedAt: updatedAt})
	}
}

// proxyCheckIn is the agent's check result body.
type proxyCheckIn struct {
	OK        *bool   `json:"ok"`
	Ms        *int64  `json:"ms"`
	IP        *string `json:"ip"`
	Error     *string `json:"error"`
	UpdatedAt *int64  `json:"updatedAt"`
}

// handleProxyCheckResult is the agent's POST /api/me/bot/proxies/{id}/check {"ok","ms"?,"ip"?,"error"?,"updatedAt"?}:
// 400 bad_check (ok missing, ms negative, an ip that is neither an IP nor "", error over 120 characters or with a
// control character), 404 unknown_proxy (not
// visible to the agent); a result for an older edit (updatedAt not the row's) is ignored (204); else stored with
// check_at = now and the app is told. 204.
func (b *botHub) handleProxyCheckResult(w http.ResponseWriter, r *http.Request) {
	var in proxyCheckIn
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
	if err != nil || json.Unmarshal(body, &in) != nil || in.OK == nil || (in.Ms != nil && *in.Ms < 0) ||
		(in.IP != nil && *in.IP != "" && net.ParseIP(*in.IP) == nil) || (in.Error != nil && (runeLen(*in.Error) > 120 || !noControl(*in.Error))) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_check")
		return
	}
	p := principalOf(r)
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	if visible, err := b.proxyVisible(p.CodeID, id); err != nil {
		log.Error().Err(err).Int64("proxy", id).Msg("bot proxy visibility lookup failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	} else if !visible {
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
		return
	}
	if _, found, err := b.acc.BotProxy(p.UserID, id); err != nil {
		log.Error().Err(err).Int64("proxy", id).Msg("bot proxy lookup failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	} else if !found {
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
		return
	}
	c := accounts.ProxyCheck{OK: *in.OK, At: b.now().UnixMilli()}
	if in.Ms != nil {
		c.Ms = *in.Ms
	}
	if in.IP != nil {
		c.IP = *in.IP
	}
	if in.Error != nil {
		c.Error = *in.Error
	}
	row, err := b.acc.SetBotProxyCheck(id, c, in.UpdatedAt)
	switch {
	case errors.Is(err, accounts.ErrStaleProxy):
		log.Info().Int64("user", p.UserID).Int64("code", p.CodeID).Int64("proxy", id).Int64("updated_at", *in.UpdatedAt).
			Int64("row_updated_at", row.UpdatedAt).Msg("bot proxy check ignored: the proxy was edited since")
		w.WriteHeader(http.StatusNoContent)
		return
	case errors.Is(err, accounts.ErrUnknownProxy):
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
		return
	case err != nil:
		log.Error().Err(err).Int64("proxy", id).Msg("bot proxy check save failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	b.changed(p.UserID)
	w.WriteHeader(http.StatusNoContent)
}

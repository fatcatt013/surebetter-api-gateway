package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// Bot proxies (contract 2026-12-04-bot-proxies-contract.md §4.1–§4.2): the app stores the user's named upstream
// proxies (the login sealed with the bot logins' key, additional data "proxy:<id>") and assigns one to an agent's
// window through a window command; the agent lists its own windows' proxies, reveals a login right before it starts a
// window's relay and posts its checks. Nothing here logs a request body, a user name or a password.

// proxyProto is the agent protocol that runs windows behind proxies: only such agents get {"type":"proxies"}, the
// proxy and proxy_check commands and proxyId on add.
const proxyProto = 10

// revealsPerProxyDay caps the reveals of one proxy's login per Prague day.
const revealsPerProxyDay = 200

// maxProxyBody is the largest body of a proxy POST or PUT.
const maxProxyBody = 2 << 10

// checkGrantFor is how long a proxy_check command lets its agent reveal and report that proxy.
const checkGrantFor = 120 * time.Second

var (
	proxiesMsg = []byte(`{"type":"proxies"}`)
	// proxyHostPattern is a host name (the contract's pattern without its length lookahead, checked apart: 1–253).
	proxyHostPattern  = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	proxyPortPattern  = regexp.MustCompile(`^[0-9]{1,5}$`)
	errBadProxy       = errors.New("bad_proxy")
	errProxyFailing   = errors.New("proxy_failing")
	errNoProxyLogin   = errors.New("no_login")
	errTooManyProxyRv = errors.New("too_many_reveals")
)

// proxyGrantKey is a proxy_check command's grant: the agent it went to and the proxy.
type proxyGrantKey struct{ codeID, proxyID int64 }

// proxyUserTag is a proxy user name as the app's list shows it: the first 2 and last 2 runes joined by "…" (4 runes
// or fewer: the first rune and "…"); "" for no user name.
func proxyUserTag(username string) string {
	r := []rune(username)
	switch {
	case len(r) == 0:
		return ""
	case len(r) <= 4:
		return string(r[0]) + "…"
	}
	return string(r[:2]) + "…" + string(r[len(r)-2:])
}

// proxyGate runs before every proxy route's auth: 503 proxies_unavailable without the logins key, 403 https_required
// on a request that is not secure.
func (b *botHub) proxyGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b.proxiesOpen(w, r) {
			next.ServeHTTP(w, r)
		}
	})
}

// proxiesOpen answers 503 proxies_unavailable or 403 https_required and returns false, else true.
func (b *botHub) proxiesOpen(w http.ResponseWriter, r *http.Request) bool {
	if b.logins == nil {
		accounts.WriteError(w, http.StatusServiceUnavailable, "proxies_unavailable")
		return false
	}
	if !secureRequest(r, b.loginsAllowHTTP) {
		accounts.WriteError(w, http.StatusForbidden, "https_required")
		return false
	}
	return true
}

// proxyView is one proxy in GET /api/me/bot/proxies (and the POST/PUT answers). Never a password or a full user name.
type proxyView struct {
	ID        int64           `json:"id"`
	Name      string          `json:"name"`
	Type      string          `json:"type"`
	Host      string          `json:"host"`
	Port      int             `json:"port"`
	User      *string         `json:"user"`
	UpdatedAt int64           `json:"updatedAt"`
	UsedBy    []proxyUseView  `json:"usedBy"`
	Check     *proxyCheckView `json:"check"`
}

type proxyUseView struct {
	AgentID  int64  `json:"agentId"`
	WindowID string `json:"windowId"`
}

type proxyCheckView struct {
	OK    bool   `json:"ok"`
	Ms    int64  `json:"ms"`
	IP    string `json:"ip"`
	Error string `json:"error"`
	At    int64  `json:"at"`
}

func usesView(uses []accounts.ProxyUse) []proxyUseView {
	out := make([]proxyUseView, 0, len(uses))
	for _, u := range uses {
		out = append(out, proxyUseView{AgentID: u.CodeID, WindowID: u.WindowID})
	}
	return out
}

func proxyViewOf(p accounts.BotProxyRow, uses []accounts.ProxyUse) proxyView {
	v := proxyView{ID: p.ID, Name: p.Name, Type: p.Type, Host: p.Host, Port: p.Port, UpdatedAt: p.UpdatedAt, UsedBy: usesView(uses)}
	if p.UserTag != "" {
		tag := p.UserTag
		v.User = &tag
	}
	if p.CheckOK != nil {
		v.Check = &proxyCheckView{OK: *p.CheckOK, Ms: p.CheckMs, IP: p.CheckIP, Error: p.CheckError, At: p.CheckAt}
	}
	return v
}

// proxyIn is a validated POST/PUT body. Username and Password are nil for JSON null.
type proxyIn struct {
	Name, Type, Host   string
	Port               int
	Username, Password *string
}

// proxyBodyOf reads a POST/PUT body (contract §4.1): a JSON object with exactly name, type, host, port, username and
// password; username and password strings or null. ok false: 400 bad_proxy.
func proxyBodyOf(body []byte) (in proxyIn, ok bool) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil || len(raw) != 6 || !uniqueKeys(body) {
		return proxyIn{}, false
	}
	str := func(k string, nullable bool) (*string, bool) {
		v, present := raw[k]
		if !present {
			return nil, false
		}
		if string(v) == "null" {
			return nil, nullable
		}
		if len(v) == 0 || v[0] != '"' {
			return nil, false
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return nil, false
		}
		return &s, true
	}
	name, ok1 := str("name", false)
	typ, ok2 := str("type", false)
	host, ok3 := str("host", false)
	user, ok4 := str("username", true)
	pass, ok5 := str("password", true)
	port, perr := strconv.Atoi(string(raw["port"]))
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !proxyPortPattern.Match(raw["port"]) || perr != nil || port < 1 || port > 65535 {
		return proxyIn{}, false
	}
	in = proxyIn{Name: strings.TrimSpace(*name), Type: *typ, Host: strings.TrimSpace(*host), Port: port, Password: pass}
	if n := runeLen(in.Name); n < 1 || n > 40 || !noControl(in.Name) {
		return proxyIn{}, false
	}
	if in.Type != "http" && in.Type != "socks5" {
		return proxyIn{}, false
	}
	if !validProxyHost(in.Host) {
		return proxyIn{}, false
	}
	if user != nil {
		u := strings.TrimSpace(*user)
		if runeLen(u) > 100 || !noControl(u) || strings.Contains(u, ":") {
			return proxyIn{}, false
		}
		in.Username = &u
	}
	if pass != nil && (runeLen(*pass) > 200 || !noControl(*pass)) {
		return proxyIn{}, false
	}
	if in.Username != nil && in.Password != nil && !socksFits(in.Type, *in.Username, *in.Password) {
		return proxyIn{}, false
	}
	return in, true
}

// validProxyHost: an IPv4 literal, an IPv6 literal without brackets (and without a zone), or a host name of 1–253
// characters matching proxyHostPattern.
func validProxyHost(h string) bool {
	if net.ParseIP(h) != nil {
		return true
	}
	return len(h) >= 1 && len(h) <= 253 && proxyHostPattern.MatchString(h)
}

// socksFits: a SOCKS5 login's user name and password are each at most 255 bytes (RFC 1929); any for HTTP.
func socksFits(typ, username, password string) bool {
	return typ != "socks5" || (len(username) <= 255 && len(password) <= 255)
}

// orEmpty is *s, or "" for nil.
func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// readProxyBody reads and validates a POST/PUT body; false: answered 400 bad_proxy.
func readProxyBody(w http.ResponseWriter, r *http.Request) (proxyIn, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxProxyBody))
	in, valid := proxyBodyOf(body)
	clear(body)
	if err != nil || !valid {
		accounts.WriteError(w, http.StatusBadRequest, "bad_proxy")
		return proxyIn{}, false
	}
	return in, true
}

// proxyIDParam is the path's {id}; false: answered 404 unknown_proxy.
func proxyIDParam(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
		return 0, false
	}
	return id, true
}

// handleGetProxies is GET /api/me/bot/proxies: the user's proxies by name, with the windows of non-revoked agents on
// each and the last check.
func (b *botHub) handleGetProxies(w http.ResponseWriter, r *http.Request) {
	userID := principalOf(r).UserID
	rows, err := b.acc.ListBotProxies(userID)
	if err != nil {
		log.Error().Err(err).Msg("bot proxies list failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	uses, err := b.acc.BotProxyUses(userID)
	if err != nil {
		log.Error().Err(err).Msg("bot proxy uses failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	out := make([]proxyView, 0, len(rows))
	for _, p := range rows {
		out = append(out, proxyViewOf(p, uses[p.ID]))
	}
	accounts.WriteJSON(w, http.StatusOK, map[string][]proxyView{"proxies": out})
}

// writeProxyError answers a store error of a POST/PUT/DELETE.
func writeProxyError(w http.ResponseWriter, err error, what string) {
	switch {
	case errors.Is(err, accounts.ErrProxyNameTaken):
		accounts.WriteError(w, http.StatusConflict, "proxy_name_taken")
	case errors.Is(err, accounts.ErrTooManyProxies):
		accounts.WriteError(w, http.StatusConflict, "too_many_proxies")
	case errors.Is(err, accounts.ErrUnknownProxy):
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
	case errors.Is(err, errBadProxy):
		accounts.WriteError(w, http.StatusBadRequest, "bad_proxy")
	case errors.Is(err, errProxyFailing):
		accounts.WriteError(w, http.StatusConflict, "proxy_failing")
	default:
		log.Error().Err(err).Msg(what)
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
	}
}

// handlePostProxy is POST /api/me/bot/proxies: 201 the new proxy. A null user name or password counts as "".
func (b *botHub) handlePostProxy(w http.ResponseWriter, r *http.Request) {
	in, ok := readProxyBody(w, r)
	if !ok {
		return
	}
	username, password := orEmpty(in.Username), orEmpty(in.Password)
	if username == "" && password != "" {
		accounts.WriteError(w, http.StatusBadRequest, "bad_proxy")
		return
	}
	userID := principalOf(r).UserID
	row := accounts.BotProxyRow{UserID: userID, Name: in.Name, Type: in.Type, Host: in.Host, Port: in.Port, UserTag: proxyUserTag(username),
		UpdatedAt: b.now().UnixMilli()}
	var seal func(id int64) ([]byte, string, error)
	if username != "" {
		seal = func(id int64) ([]byte, string, error) { return b.logins.sealProxy(id, username, password) }
	}
	stored, err := b.acc.CreateBotProxy(row, seal)
	if err != nil {
		writeProxyError(w, err, "bot proxy create failed")
		return
	}
	log.Info().Int64("user", userID).Int64("proxy", stored.ID).Msg("bot proxy added")
	b.changed(userID)
	accounts.WriteJSON(w, http.StatusCreated, proxyViewOf(stored, nil))
}

// handlePutProxy is PUT /api/me/bot/proxies/{id}: 200 the proxy. username null keeps the stored login (password
// ""/null); "" removes it (password ""/null); a user name with password ""/null keeps the stored password (none →
// 400); both set replace it. The check and the reveal count reset; the agents with a window on it (protocol 10) get
// {"type":"proxies"}, the app {"type":"bot"}.
func (b *botHub) handlePutProxy(w http.ResponseWriter, r *http.Request) {
	in, ok := readProxyBody(w, r)
	if !ok {
		return
	}
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	password := orEmpty(in.Password)
	if (in.Username == nil || *in.Username == "") && password != "" {
		accounts.WriteError(w, http.StatusBadRequest, "bad_proxy")
		return
	}
	userID := principalOf(r).UserID
	stored, err := b.acc.UpdateBotProxy(userID, id, func(old accounts.BotProxyRow) (accounts.BotProxyRow, error) {
		nr := old
		nr.Name, nr.Type, nr.Host, nr.Port, nr.UpdatedAt = in.Name, in.Type, in.Host, in.Port, b.now().UnixMilli()
		var u, p string
		switch {
		case in.Username == nil: // keep the login as it is
			if old.Secret == nil || in.Type != "socks5" {
				return nr, nil
			}
			ou, op, err := b.openStoredProxy(old)
			if err != nil {
				return nr, err
			}
			if !socksFits(in.Type, ou, op) {
				return nr, errBadProxy
			}
			return nr, nil
		case *in.Username == "": // remove the login
			nr.Secret, nr.KeyID, nr.UserTag = nil, "", ""
			return nr, nil
		case password == "": // a new user name, the stored password
			if old.Secret == nil {
				return nr, errBadProxy
			}
			_, op, err := b.openStoredProxy(old)
			if err != nil {
				return nr, err
			}
			u, p = *in.Username, op
		default:
			u, p = *in.Username, password
		}
		if !socksFits(in.Type, u, p) {
			return nr, errBadProxy
		}
		secret, keyID, err := b.logins.sealProxy(id, u, p)
		if err != nil {
			return nr, err
		}
		nr.Secret, nr.KeyID, nr.UserTag = secret, keyID, proxyUserTag(u)
		return nr, nil
	})
	if err != nil {
		writeProxyError(w, err, "bot proxy update failed")
		return
	}
	uses, err := b.acc.BotProxyUses(userID)
	if err != nil {
		log.Error().Err(err).Msg("bot proxy uses failed")
	}
	log.Info().Int64("user", userID).Int64("proxy", id).Msg("bot proxy saved")
	b.proxyChanged(userID, id)
	accounts.WriteJSON(w, http.StatusOK, proxyViewOf(stored, uses[id]))
}

// openStoredProxy decrypts a stored proxy login; errProxyFailing (one error line, no secret) when it does not open.
func (b *botHub) openStoredProxy(row accounts.BotProxyRow) (string, string, error) {
	u, p, err := b.logins.openProxy(row.Secret, row.KeyID, row.ID)
	if err != nil {
		log.Error().Int64("user", row.UserID).Int64("proxy", row.ID).Msg("bot proxy could not be decrypted")
		return "", "", errProxyFailing
	}
	return u, p, nil
}

// proxyChanged follows a PUT of proxy id: {"type":"proxies"} to each online protocol-10 agent with a window on it and
// {"type":"bot"} to the user's app sockets.
func (b *botHub) proxyChanged(userID, id int64) {
	codes, err := b.acc.ProxyCodes(id)
	if err != nil {
		log.Error().Err(err).Int64("proxy", id).Msg("bot proxy agents lookup failed")
	}
	b.mu.Lock()
	for _, codeID := range codes {
		b.sendProxiesLocked(userID, codeID)
	}
	b.mu.Unlock()
	b.changed(userID)
}

// sendProxiesLocked sends {"type":"proxies"} to codeID's bot socket when it is online with protocol 10 or more. b.mu
// must be held.
func (b *botHub) sendProxiesLocked(userID, codeID int64) {
	if p := b.presenceLocked(userID, codeID); p != nil && p.proto >= proxyProto {
		p.client.trySend(proxiesMsg)
	}
}

// handleDeleteProxy is DELETE /api/me/bot/proxies/{id}: 204; 409 proxy_in_use with usedBy while a window is on it.
func (b *botHub) handleDeleteProxy(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	userID := principalOf(r).UserID
	uses, err := b.acc.DeleteBotProxy(userID, id)
	if errors.Is(err, accounts.ErrProxyInUse) {
		accounts.WriteJSON(w, http.StatusConflict, map[string]any{"error": "proxy_in_use", "usedBy": usesView(uses)})
		return
	}
	if err != nil {
		writeProxyError(w, err, "bot proxy delete failed")
		return
	}
	log.Info().Int64("user", userID).Int64("proxy", id).Msg("bot proxy removed")
	b.changed(userID)
	w.WriteHeader(http.StatusNoContent)
}

// ownProxy: proxyID is one of userID's proxies; false: answered (404 unknown_proxy or 500).
func (b *botHub) ownProxy(w http.ResponseWriter, userID, proxyID int64) bool {
	_, found, err := b.acc.BotProxy(userID, proxyID)
	if err != nil {
		log.Error().Err(err).Msg("bot proxy lookup failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return false
	}
	if !found {
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
		return false
	}
	return true
}

// storeAssignment writes (proxyID set) or deletes (nil) codeID's window assignment after the agent's ok, then sends
// {"type":"proxies"} to that agent and {"type":"bot"} to the app. false: answered (404 or 500).
func (b *botHub) storeAssignment(w http.ResponseWriter, userID, codeID int64, windowID string, proxyID *int64) bool {
	var err error
	if proxyID != nil {
		err = b.acc.SetWindowProxy(userID, codeID, windowID, *proxyID)
	} else {
		_, err = b.acc.DeleteWindowProxy(codeID, windowID)
	}
	switch {
	case errors.Is(err, accounts.ErrUnknownProxy): // deleted meanwhile
		accounts.WriteError(w, http.StatusNotFound, "unknown_proxy")
		return false
	case errors.Is(err, accounts.ErrNotFound): // revoked or deleted meanwhile
		accounts.WriteError(w, http.StatusNotFound, "unknown_agent")
		return false
	case err != nil:
		log.Error().Err(err).Int64("code", codeID).Str("window", windowID).Msg("bot window proxy save failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return false
	}
	ev := log.Info().Int64("user", userID).Int64("code", codeID).Str("window", windowID)
	if proxyID != nil {
		ev = ev.Int64("proxy", *proxyID)
	}
	ev.Msg("bot window proxy set")
	b.mu.Lock()
	b.sendProxiesLocked(userID, codeID)
	b.mu.Unlock()
	b.changed(userID)
	return true
}

// handlePutWindowProxy is PUT /api/me/bot/agents/{agentId}/windows/{windowId}/proxy {"proxyId": n|null}: a proxy
// command to the agent (protocol 10); only after its ok the assignment is written or deleted. 200 {"ok":true}; the
// agent's refusal is 409 agent_refused with its message. One at a time per window (409 window_busy): the window is
// held from the send until the row is written, so rows are written in the order the agent applied the commands.
func (b *botHub) handlePutWindowProxy(w http.ResponseWriter, r *http.Request) {
	codeID, ok := agentParam(r)
	windowID := r.PathValue("windowId")
	if !ok || !windowIDPattern.MatchString(windowID) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_command")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
	var raw map[string]json.RawMessage
	if err != nil || json.Unmarshal(body, &raw) != nil || len(raw) != 1 || raw["proxyId"] == nil {
		accounts.WriteError(w, http.StatusBadRequest, "bad_proxy")
		return
	}
	var proxyID *int64
	if string(raw["proxyId"]) != "null" {
		id, err := strconv.ParseInt(string(raw["proxyId"]), 10, 64)
		if err != nil || id <= 0 {
			accounts.WriteError(w, http.StatusBadRequest, "bad_proxy")
			return
		}
		proxyID = &id
	}
	userID := principalOf(r).UserID
	if proxyID != nil && !b.ownProxy(w, userID, *proxyID) {
		return
	}
	if !b.holdProxyWindow(codeID, windowID) {
		accounts.WriteError(w, http.StatusConflict, "window_busy")
		return
	}
	defer b.releaseProxyWindow(codeID, windowID)
	cmd := botCommand{Action: "proxy", WindowID: windowID, ProxyID: json.RawMessage("null")}
	if proxyID != nil {
		cmd.ProxyID = json.RawMessage(strconv.FormatInt(*proxyID, 10))
	}
	res, answered := b.askAgent(w, r, codeID, cmd, proxyProto)
	if !answered {
		return
	}
	if !res.ok {
		accounts.WriteJSON(w, http.StatusConflict, map[string]string{"error": "agent_refused", "message": res.message})
		return
	}
	if b.storeAssignment(w, userID, codeID, windowID, proxyID) {
		accounts.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// holdProxyWindow marks codeID's window as having a proxy command in flight; false: one already is.
func (b *botHub) holdProxyWindow(codeID int64, windowID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := codeKey{codeID, windowID}
	if b.proxyBusy[k] {
		return false
	}
	b.proxyBusy[k] = true
	return true
}

// releaseProxyWindow ends holdProxyWindow.
func (b *botHub) releaseProxyWindow(codeID int64, windowID string) {
	b.mu.Lock()
	delete(b.proxyBusy, codeKey{codeID, windowID})
	b.mu.Unlock()
}

// proxyCheckRoute is POST /api/me/bot/proxies/{id}/check for both callers: a Bearer code is the agent's result
// (§4.2), anything else the app's Check (§4.1).
func (b *botHub) proxyCheckRoute(acc *accounts.Service) http.Handler {
	app := acc.RequireSession(http.HandlerFunc(b.handleCheckProxy))
	agent := acc.RequireBotCode(http.HandlerFunc(b.handleProxyCheckResult))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			agent.ServeHTTP(w, r)
		} else {
			app.ServeHTTP(w, r)
		}
	})
}

// handleCheckProxy is the app's POST /api/me/bot/proxies/{id}/check: a proxy_check command to one online
// protocol-10 agent of the user (the lowest id with a window on the proxy, else the lowest online), which may then
// reveal and report it for 120 s. 202 {"agentId"}; 409 no_agent. The result arrives by the agent's check POST.
func (b *botHub) handleCheckProxy(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	userID := principalOf(r).UserID
	if !b.ownProxy(w, userID, id) {
		return
	}
	using, err := b.acc.ProxyCodes(id)
	if err != nil {
		log.Error().Err(err).Int64("proxy", id).Msg("bot proxy agents lookup failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	cmd := botCommand{ID: newOrderID(), Action: "proxy_check", ProxyID: json.RawMessage(strconv.FormatInt(id, 10))}
	payload, _ := json.Marshal(struct {
		Type    string     `json:"type"`
		Command botCommand `json:"command"`
	}{"command", cmd})
	b.mu.Lock()
	var pick int64
	for _, codeID := range using { // ascending
		if p := b.presenceLocked(userID, codeID); p != nil && p.proto >= proxyProto {
			pick = codeID
			break
		}
	}
	if pick == 0 {
		for codeID, p := range b.agents[userID] {
			if p.proto >= proxyProto && (pick == 0 || codeID < pick) {
				pick = codeID
			}
		}
	}
	if pick == 0 || !b.agents[userID][pick].client.trySend(payload) {
		b.mu.Unlock()
		accounts.WriteError(w, http.StatusConflict, "no_agent")
		return
	}
	// The agent answers at once; nobody waits for it, so the command is forgotten after commandWait.
	b.commands[cmd.ID] = &pendingCommand{userID: userID, codeID: pick, action: cmd.Action, done: make(chan commandResult, 1)}
	if b.proxyGrants == nil {
		b.proxyGrants = map[proxyGrantKey]time.Time{}
	}
	b.proxyGrants[proxyGrantKey{pick, id}] = b.now()
	b.mu.Unlock()
	time.AfterFunc(commandWait, func() { b.forgetCommand(cmd.ID) })
	log.Info().Int64("user", userID).Int64("code", pick).Str("command", cmd.ID).Int64("proxy", id).Msg("bot proxy check sent")
	accounts.WriteJSON(w, http.StatusAccepted, map[string]int64{"agentId": pick})
}

// proxyVisible: proxyID is assigned to one of codeID's windows, or a proxy_check command for it went to codeID in the
// last 120 s.
func (b *botHub) proxyVisible(codeID, proxyID int64) (bool, error) {
	b.mu.Lock()
	now := b.now()
	for k, at := range b.proxyGrants {
		if now.Sub(at) > checkGrantFor {
			delete(b.proxyGrants, k)
		}
	}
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
		p := wp.Proxy
		out = append(out, ownProxyView{WindowID: wp.WindowID, Proxy: ownProxyEntry{ID: p.ID, Name: p.Name, Type: p.Type, Host: p.Host,
			Port: p.Port, HasLogin: p.Secret != nil, UpdatedAt: p.UpdatedAt}})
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
// 400 bad_check (ok missing, ms negative, an ip that is not an IP, error over 120 characters), 404 unknown_proxy (not
// visible to the agent); a result for an older edit (updatedAt not the row's) is ignored (204); else stored with
// check_at = now and the app is told. 204.
func (b *botHub) handleProxyCheckResult(w http.ResponseWriter, r *http.Request) {
	var in proxyCheckIn
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
	if err != nil || json.Unmarshal(body, &in) != nil || in.OK == nil || (in.Ms != nil && *in.Ms < 0) ||
		(in.IP != nil && *in.IP != "" && net.ParseIP(*in.IP) == nil) || (in.Error != nil && runeLen(*in.Error) > 120) {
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
	if _, found, err := b.acc.BotProxy(p.UserID, id); err != nil || !found {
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

// proxyRemoved deletes codeID's window assignment after the agent removed the window (its ok to a remove command).
// Call it without b.mu.
func (b *botHub) proxyRemoved(userID, codeID int64, windowID string) {
	if b.acc == nil {
		return
	}
	deleted, err := b.acc.DeleteWindowProxy(codeID, windowID)
	if err != nil {
		log.Error().Err(err).Int64("code", codeID).Str("window", windowID).Msg("bot window proxy delete after window remove failed")
		return
	}
	if deleted {
		b.changed(userID)
	}
}

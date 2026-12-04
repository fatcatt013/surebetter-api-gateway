package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// commandWait is how long an app's window command waits for the agent's answer (a var so a test
// can shorten it).
var commandWait = 10 * time.Second

// botCommand is a window command or a Try as the agent's socket receives it ({"type":"command","command":…}).
type botCommand struct {
	ID        string       `json:"id"`
	Action    string       `json:"action"`
	WindowID  string       `json:"windowId"`            // "" for add and try
	Bookmaker string       `json:"bookmaker,omitempty"` // add only
	Order     *botOrderMsg `json:"order,omitempty"`     // try only
	// ProxyID: proxy (a proxy id or null), proxy_check (a proxy id) and add with a proxy (absent = none); protocol 10.
	ProxyID json.RawMessage `json:"proxyId,omitempty"`
	// Proxy: proxy_check only, the proxy as a mine entry has it (no login), so the agent can check a proxy none of its
	// windows uses; protocol 10.
	Proxy *ownProxyEntry `json:"proxy,omitempty"`
}

// commandResult is the agent's answer to a command.
type commandResult struct {
	ok       bool
	windowID string
	err      string
	message  string
	result   json.RawMessage // try: the agent's answer (a compact JSON object)
	// proxy and add-with-proxy (applyProxyAnswer): applied is true when the gateway wrote or deleted the window's
	// assignment row, stored the write's error (nil when applied or nothing was to be written).
	applied bool
	stored  error
}

// pendingCommand is a command sent to an agent whose answer an app request is waiting for.
type pendingCommand struct {
	userID, codeID int64
	windowID       string             // "" for add and try; the scheduler does not pick this window meanwhile
	action         string             // the command's action (an ok to remove deletes the window's login)
	try            bool               // a Try: its ok answer must carry a result
	done           chan commandResult // buffered (1): the answer never blocks
	// proxy is set for proxy and add-with-proxy commands: the assignment the answer stores. It lives on the pending
	// command, so an answer that comes after the app stopped waiting (504, a closed tab) is still stored; a proxy
	// command holds its window (proxyBusy) until then or until proxyAckWait.
	proxy *proxyTarget
	// durable: a proxy command, an add with a proxy or a remove. Its answer still counts after the app stopped waiting
	// (a 504, a closed tab) until proxyAckWait, or until the agent reports another boot id than boot (the one it had
	// when the command was sent): a restarted agent never answers it.
	durable bool
	boot    string
}

// maxTryResult is the largest Try result (compact JSON) an agent may answer with.
const maxTryResult = 8 << 10

// tryProto is the agent protocol a Try needs (Phase 3 agents); window commands and orders need botProto.
const tryProto = 3

var (
	windowActions    = map[string]bool{"start": true, "stop": true, "restart": true, "login": true, "bot": true, "remove": true}
	bookmakerPattern = regexp.MustCompile(`^[a-z0-9]{1,40}$`)
	errorCodePattern = regexp.MustCompile(`^[a-z_]{1,40}$`)
)

// handleAddWindow is POST /api/me/bot/agents/{agentId}/windows {"bookmaker","proxyId"?}. With a proxyId (one of the
// user's proxies; the proxies' feature switch and HTTPS rule apply, protocol 10 needed) the add command carries it and,
// on the agent's ok (handleCommandAck, also after the app stopped waiting), the new window's assignment is stored and
// the agent gets {"type":"proxies"}. A failed store still answers 200 with the window id (the window exists).
func (b *botHub) handleAddWindow(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Bookmaker string `json:"bookmaker"`
		ProxyID   *int64 `json:"proxyId"`
	}
	codeID, ok := agentParam(r)
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in); err != nil || !ok || !bookmakerPattern.MatchString(in.Bookmaker) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_command")
		return
	}
	cmd := botCommand{Action: "add", Bookmaker: in.Bookmaker}
	if in.ProxyID == nil {
		b.runCommand(w, r, codeID, cmd)
		return
	}
	if !b.proxiesOpen(w, r) {
		return
	}
	userID := principalOf(r).UserID
	if _, ok := b.ownProxy(w, userID, *in.ProxyID); !ok {
		return
	}
	cmd.ProxyID = json.RawMessage(strconv.FormatInt(*in.ProxyID, 10))
	res, answered := b.askAgent(w, r, codeID, cmd, proxyProto, &proxyTarget{proxyID: in.ProxyID})
	if answered {
		answerCommand(w, false, res) // a store error was logged by applyProxyAnswer
	}
}

// handleWindowAction is POST /api/me/bot/agents/{agentId}/windows/{windowId}/{action}.
func (b *botHub) handleWindowAction(w http.ResponseWriter, r *http.Request) {
	codeID, ok := agentParam(r)
	cmd := botCommand{Action: r.PathValue("action"), WindowID: r.PathValue("windowId")}
	if !ok || !windowActions[cmd.Action] || !windowIDPattern.MatchString(cmd.WindowID) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_command")
		return
	}
	if cmd.Action == "remove" {
		// A remove waits for no proxy command of the window (and holds it off): an assignment written after the
		// window is gone would stay for good and pass to a later window with the same id.
		if !b.holdProxyWindow(codeID, cmd.WindowID) {
			accounts.WriteError(w, http.StatusConflict, "window_busy")
			return
		}
		defer b.releaseProxyWindow(codeID, cmd.WindowID)
	}
	b.runCommand(w, r, codeID, cmd)
}

// handleTry is POST /api/me/bot/agents/{agentId}/try: the order body (arb key and selection ids may
// be left out) goes to the agent as a try command with the order message it would get now (the
// settings' dry_run, max_leg and rules_on, each leg's limit_level from the agent's limit index or,
// when the body gives one (0–2), that one; no order id, no windows). Nothing is started; the agent
// answers which rule and playbook would run, and the app gets that result.
func (b *botHub) handleTry(w http.ResponseWriter, r *http.Request) {
	var in botOrderIn
	codeID, ok := agentParam(r)
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil || !ok || !validTry(in) || !validTryLevels(in) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_order")
		return
	}
	userID := principalOf(r).UserID
	if err := b.loadSettings(userID); err != nil {
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	b.loadLimitIndex(userID, codeID)
	o := &botOrder{arbKey: in.ArbKey, info: infoOf(in)}
	for _, l := range in.Legs {
		o.legs = append(o.legs, storedLeg{botLeg: l})
	}
	b.mu.Lock()
	st := b.settingsLocked(userID)
	levels := b.limitLevelsLocked(codeID, o)
	b.mu.Unlock()
	for i, l := range in.Legs {
		if l.LimitLevel != nil {
			levels[i] = *l.LimitLevel
		}
	}
	msg := o.message(st, [2]string{}, levels)
	b.runCommand(w, r, codeID, botCommand{Action: "try", Order: &msg})
}

// validTryLevels: each leg's limit_level is absent, null, 0, 1 or 2.
func validTryLevels(in botOrderIn) bool {
	for _, l := range in.Legs {
		if l.LimitLevel != nil && (*l.LimitLevel < 0 || *l.LimitLevel > 2) {
			return false
		}
	}
	return true
}

// runCommand sends cmd to agent codeID and answers the app with the agent's answer (askAgent): a window command's
// {ok, windowId}, a Try's result, or the agent's refusal.
func (b *botHub) runCommand(w http.ResponseWriter, r *http.Request, codeID int64, cmd botCommand) {
	if res, answered := b.askAgent(w, r, codeID, cmd, 0, nil); answered {
		answerCommand(w, cmd.Action == "try", res)
	}
}

// answerCommand answers the app with an agent's answer: 200 a Try's result or {ok, windowId}; 409 {error, message}.
func answerCommand(w http.ResponseWriter, try bool, res commandResult) {
	switch {
	case res.ok && try:
		accounts.WriteJSON(w, http.StatusOK, res.result)
	case res.ok:
		accounts.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "windowId": res.windowID})
	default:
		accounts.WriteJSON(w, http.StatusConflict, map[string]string{"error": res.err, "message": res.message})
	}
}

// askAgent sends cmd to agent codeID and returns its answer, waiting at most commandWait (never holding b.mu while it
// waits); answered false: the app has been answered already. 404 unknown_agent: not the user's (non-revoked) bot
// code; 409 agent_offline: no socket, an agent older than protocol 2 (window commands without minProto), or its
// socket does not take the command; 409 agent_update: a Try to an online agent older than protocol 3, or a command
// with minProto (protocol 10: proxy, add with a proxy) to an online agent older than that; 409 window_busy: the window
// is reserved for an order, or (a proxy command) another proxy command or a remove of it is in flight (the agent is
// not asked); 504 agent_timeout. With target (proxy, add with a proxy) the answer is stored by handleCommandAck
// whoever waits: the request's cancel does not end the wait, and after a 504 the command stays pending (proxyAckWait).
func (b *botHub) askAgent(w http.ResponseWriter, r *http.Request, codeID int64, cmd botCommand, minProto int,
	target *proxyTarget) (commandResult, bool) {
	userID := principalOf(r).UserID
	if ok, err := b.agentOf(userID, codeID); err != nil {
		log.Error().Err(err).Msg("bot code lookup failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return commandResult{}, false
	} else if !ok {
		accounts.WriteError(w, http.StatusNotFound, "unknown_agent")
		return commandResult{}, false
	}
	cmd.ID = newOrderID()
	payload, _ := json.Marshal(struct {
		Type    string     `json:"type"`
		Command botCommand `json:"command"`
	}{"command", cmd})
	pc := &pendingCommand{userID: userID, codeID: codeID, windowID: cmd.WindowID, action: cmd.Action, try: cmd.Action == "try",
		done: make(chan commandResult, 1), proxy: target}
	hold := target != nil && cmd.WindowID != "" // a proxy command holds its window
	b.mu.Lock()
	p := b.presenceLocked(userID, codeID)
	switch {
	case p == nil || (!pc.try && minProto == 0 && p.proto < botProto):
		b.mu.Unlock()
		accounts.WriteError(w, http.StatusConflict, "agent_offline")
		return commandResult{}, false
	case pc.try && p.proto < tryProto, p.proto < minProto:
		b.mu.Unlock()
		accounts.WriteError(w, http.StatusConflict, "agent_update")
		return commandResult{}, false
	case cmd.WindowID != "" && b.reservedLocked(userID)[codeID][cmd.WindowID] != "",
		hold && b.proxyBusy[codeKey{codeID, cmd.WindowID}]:
		b.mu.Unlock()
		accounts.WriteError(w, http.StatusConflict, "window_busy")
		return commandResult{}, false
	}
	pc.durable, pc.boot = target != nil || cmd.Action == "remove", p.boot
	b.commands[cmd.ID] = pc
	if hold {
		b.proxyBusy[codeKey{codeID, cmd.WindowID}] = true
	}
	if !p.client.trySend(payload) {
		delete(b.commands, cmd.ID)
		if hold {
			delete(b.proxyBusy, codeKey{codeID, cmd.WindowID})
		}
		b.mu.Unlock()
		accounts.WriteError(w, http.StatusConflict, "agent_offline")
		return commandResult{}, false
	}
	b.mu.Unlock()
	log.Info().Int64("user", userID).Int64("code", codeID).Str("command", cmd.ID).Str("action", cmd.Action).
		Str("window", cmd.WindowID).Str("bookmaker", cmd.Bookmaker).Msg("bot window command sent")

	ctx := r.Context()
	if pc.durable {
		ctx = context.WithoutCancel(ctx)
		time.AfterFunc(proxyAckWait, func() { b.expireCommand(cmd.ID) })
	}
	timer := time.NewTimer(commandWait)
	defer timer.Stop()
	select {
	case res := <-pc.done:
		return res, true
	case <-timer.C:
		if !pc.durable {
			b.forgetCommand(cmd.ID)
		}
		accounts.WriteError(w, http.StatusGatewayTimeout, "agent_timeout")
	case <-ctx.Done():
		b.forgetCommand(cmd.ID)
	}
	return commandResult{}, false
}

// expireCommand drops a durable command still unanswered proxyAckWait after it was sent (expireCommandLocked).
func (b *botHub) expireCommand(id string) {
	b.mu.Lock()
	b.expireCommandLocked(id, "not answered")
	b.mu.Unlock()
}

// expireCommandLocked drops pending command id: its answer then gets 404 unknown_command and stores nothing. A proxy
// command's window is released (a remove's hold is its handler's). b.mu must be held.
func (b *botHub) expireCommandLocked(id, why string) {
	pc := b.commands[id]
	if pc == nil {
		return
	}
	delete(b.commands, id)
	if pc.action == "proxy" {
		delete(b.proxyBusy, codeKey{pc.codeID, pc.windowID})
	}
	log.Warn().Int64("user", pc.userID).Int64("code", pc.codeID).Str("command", id).Str("action", pc.action).Str("window", pc.windowID).
		Msg("bot window command dropped: " + why)
}

// expireRestartedLocked drops codeID's durable commands sent before the agent's process restarted (boot: the boot id
// its status now reports; commands sent under another one are never answered). b.mu must be held.
func (b *botHub) expireRestartedLocked(codeID int64, boot string) {
	for id, pc := range b.commands {
		if pc.codeID == codeID && pc.durable && pc.boot != boot {
			b.expireCommandLocked(id, "agent restarted")
		}
	}
}

func (b *botHub) forgetCommand(id string) {
	b.mu.Lock()
	delete(b.commands, id)
	b.mu.Unlock()
}

// commandAck is the POST /api/me/bot/commands body.
type commandAck struct {
	ID       string          `json:"id"`
	OK       *bool           `json:"ok"`
	WindowID string          `json:"windowId"`
	Error    string          `json:"error"`
	Message  string          `json:"message"`
	Result   json.RawMessage `json:"result"` // a Try's answer
}

// tryResultOf is a Try result compact; ok false: not a JSON object of at most 8 KiB. Absent or
// null is nil.
func tryResultOf(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil || buf.Len() > maxTryResult || !bytes.HasPrefix(buf.Bytes(), []byte("{")) {
		return nil, false
	}
	return buf.Bytes(), true
}

// handleCommandAck takes an agent's answer to a command and hands it to the waiting app request.
// 400 bad_command: id not 16 hex, ok missing, a bad window id, an error code not [a-z_]{1,40}
// (required when ok is false), a message over 200 chars, a result that is not a JSON object of at
// most 8 KiB, or a Try's ok answer without a result; 404 unknown_command: unknown, expired, already
// answered, or another code's command. A window command's result is ignored.
func (b *botHub) handleCommandAck(w http.ResponseWriter, r *http.Request) {
	var in commandAck
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil || json.Unmarshal(body, &in) != nil || !bootPattern.MatchString(in.ID) || in.OK == nil ||
		(in.WindowID != "" && !windowIDPattern.MatchString(in.WindowID)) || runeLen(in.Message) > 200 ||
		(!*in.OK && !errorCodePattern.MatchString(in.Error)) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_command")
		return
	}
	result, ok := tryResultOf(in.Result)
	if !ok {
		accounts.WriteError(w, http.StatusBadRequest, "bad_command")
		return
	}
	p := principalOf(r)
	b.mu.Lock()
	pc := b.commands[in.ID]
	if pc == nil || pc.userID != p.UserID || pc.codeID != p.CodeID {
		b.mu.Unlock()
		accounts.WriteError(w, http.StatusNotFound, "unknown_command")
		return
	}
	if pc.try && *in.OK && result == nil {
		b.mu.Unlock()
		accounts.WriteError(w, http.StatusBadRequest, "bad_command")
		return
	}
	delete(b.commands, in.ID)
	b.mu.Unlock()
	res := commandResult{ok: *in.OK, windowID: in.WindowID, err: in.Error, message: in.Message, result: result}
	if pc.proxy != nil {
		res = b.applyProxyAnswer(pc, res) // stored here, so an answer the app no longer waits for counts too
	}
	pc.done <- res // buffered (1), and the entry is gone: the only send
	if pc.action == "remove" && *in.OK && pc.windowID != "" {
		b.loginRemoved(pc.userID, pc.codeID, pc.windowID) // the window is gone: so is its login
		b.proxyRemoved(pc.userID, pc.codeID, pc.windowID) // and its proxy assignment
	}
	w.WriteHeader(http.StatusNoContent)
}

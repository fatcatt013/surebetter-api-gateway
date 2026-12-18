package main

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// botBook is one bookmaker an agent runs, as its last status reported it.
type botBook struct {
	Bookmaker string `json:"bookmaker"`
	Ready     bool   `json:"ready"`
}

// botBookView is one bookmaker in GET /api/me/bot: ready = a protocol-2 online agent has an idle
// window of it that no order has reserved; usable = one has an idle or busy window of it (an order
// can go or wait for it).
type botBookView struct {
	Bookmaker string `json:"bookmaker"`
	Ready     bool   `json:"ready"`
	Usable    bool   `json:"usable"`
}

// botToday counts the user's orders of the current Prague day (dry runs included).
type botToday struct {
	Orders int `json:"orders"`
	Placed int `json:"placed"`
}

// botView is the GET /api/me/bot body: all of the user's online agents together, plus the settings
// and the scheduler's counts.
type botView struct {
	Online       bool          `json:"online"`
	Books        []botBookView `json:"books"`
	DryRun       bool          `json:"dryRun"`
	Busy         bool          `json:"busy"`
	Update       bool          `json:"update"` // online, and every online agent is older than protocol 2
	Paused       bool          `json:"paused"`
	PausedReason string        `json:"pausedReason"`
	Running      int           `json:"running"`
	Waiting      int           `json:"waiting"`
	OrdersAtOnce int           `json:"ordersAtOnce"`
	Today        botToday      `json:"today"`
	Auto         autoSummary   `json:"auto"`
}

// botPresence is one agent's open bot socket (one per bot code) and its last status.
type botPresence struct {
	client      *Client
	books       []botBook
	dryRun      bool // the agent's own switch (its local page); orders carry the user's setting instead
	version     string
	hostName    string
	cpu, mem    *int                 // percent; nil = not reported
	windowsJSON string               // the last status's windows, as a JSON array
	windowsKey  string               // the same without each window's human (setStatus's change check)
	windows     []botWindow          // the same, decoded
	humanActs   map[string][]string  // the last status's humanActivities; nil = none yet
	humanJSON   string               // the same as JSON; "" = none yet
	boot        string               // the last status's boot id (agent process); "" = not sent
	proto       int                  // the last status's protocol; 0 = none yet or a Phase 1 agent
	idleSince   map[string]time.Time // window id → when the gateway first saw it idle and not reserved
	reservedAt  time.Time            // when its number of reserved windows last changed (or the socket opened)
}

// botHub holds each user's agents (bot sockets, one per bot code), their orders (waiting and
// running) and settings, in memory (one gateway instance), and the order history, settings and
// agent registry in the accounts DB. It tells the user's other /ws sockets what changed.
type botHub struct {
	reg    *connRegistry
	acc    *accounts.Service // agent registry, settings, orders; nil in unit tests that need no DB
	now    func() time.Time
	mu     sync.Mutex
	agents map[int64]map[int64]*botPresence // user id → code id → presence
	orders map[string]*botOrder             // order id → waiting or running order
	// settings caches each user's bot settings (loaded by loadSettings before b.mu is taken).
	settings map[int64]accounts.BotSettings
	// memPause holds the reason of a pause decided while the user's settings could not be read: the
	// user is paused in memory only (the stored row is never overwritten with the defaults); the
	// next successful read applies it to the real settings and stores them.
	memPause map[int64]string
	// pauseIDs holds each paused user's pause id (protocol 13, {"type":"pause","id"}): new at each pause
	// (pauseLocked; none for a quiet plan-end pause, which is never sent), the same when the pause is sent again to a
	// socket's first status, dropped on resume. An agent
	// stops a standalone cashout only on an id it has not seen (a re-sent pause after a reconnect never ends it).
	// In memory only: after a gateway restart a re-sent pause gets a new id (the agent then counts it as new).
	pauseIDs map[int64]string
	commands map[string]*pendingCommand // window command id → the app request waiting for the agent's answer
	// limits caches each agent's limit index by code id (loadLimitIndex before b.mu is taken; a PUT
	// replaces it under limitMu, which keeps the stored and the cached index the same).
	limits  map[int64][]limitEntry
	limitMu sync.Mutex
	// dbMu orders the database writes of the hub's changes: release takes it before it lets go of b.mu.
	dbMu  sync.Mutex
	logs  *minuteLimiter // POST /api/me/bot/logs lines per user per minute
	shots *minuteLimiter // POST /api/me/bot/screenshots per user per minute
	// shotsDir holds screenshots as <user id>/<id>.jpg (<data dir>/bot-screenshots); "" = none.
	shotsDir string
	shotsMu  sync.Mutex // held from a user directory's size check to the write, so uploads cannot overrun the cap
	// alerts derives the bot alerts (bot_alerts_*.go); nil = off (newBotHub leaves it off; main turns it on). Guarded by mu.
	alerts *alertEngine
	// tg sends alerts to the users' linked Telegram chats; nil = no TELEGRAM_TOKEN.
	tg *telegramAlerts
	// logins seals and opens the bookmaker logins (bot_logins.go); nil = BOT_LOGINS_KEY missing or bad: every login
	// route answers 503. loginsAllowHTTP (BOT_LOGINS_ALLOW_HTTP=1, development) counts every request as secure.
	logins          *loginCipher
	loginsAllowHTTP bool
	// codes are the open SMS code prompts (bot_login_codes.go), memory only. Guarded by mu.
	codes map[codeKey]*codePrompt
	// auto is the automatic mode's picker and memory (bot_auto*.go); autoPhase the deployment's phase (BOT_AUTO_PHASE:
	// "A", "B" or "C"), which decides the modes it accepts.
	auto      *autoPicker
	autoPhase string
	// balMarks is each account's last stored balance read (bot_bankroll_api.go: a read is stored on a change or hourly),
	// loaded per code from the database once (balLoaded) before mu is taken. Guarded by mu.
	balMarks  map[acctKey]balMark
	balLoaded map[int64]bool
	// proxyGrants: when a proxy_check command went to an agent for a proxy (bot_proxies.go: it may reveal and report that
	// proxy for 120 s). Guarded by mu.
	proxyGrants map[proxyGrantKey]time.Time
	// proxyBusy: the windows with a proxy command in flight, from its send until its row is written (bot_proxies.go:
	// a second one gets 409 window_busy, so the stored row is always the agent's last applied assignment). Guarded by mu.
	proxyBusy map[codeKey]bool
	// ipChecks are the open one-time IP check tokens (bot_ipcheck.go), memory only, under their own mutex.
	ipChecks *ipChecks
	// verbose is the agents' verbose switches, caps and auto summaries (bot_verbose.go), under its own (leaf) mutex.
	verbose *verboseState
	// clocks is the match clocks of the no-bet zones (clock_zones.go: the matchstats timeline cache, a leaf mutex);
	// nil = none (unit tests without one): a zoned sport's clock is then unknown.
	clocks clockSource
	// hist is each user's live order history of the last 90 days (bot_history.go: the measured limits and the stake
	// room), loaded once by loadHistory before mu; histPending the legs of orders that ended before it was loaded.
	// Guarded by mu.
	hist        map[int64][]histLeg
	histPending map[int64][]histLeg
	// remote routes the remote view (bot_remote.go) under its own leaf mutex, taken only after mu was released.
	remote *remoteHub
	// remoteHeld: the windows of remote control that have a hold record (bot_remote_control.go): code id → window id.
	// The scheduler never picks one (contract decision 4). Guarded by mu, set only through setRemoteHeld / takeCheck.
	remoteHeld map[int64]map[string]bool
}

// peekClocks is the event's clock readings (clock_zones.go), nil without a clock source.
func (b *botHub) peekClocks(eventID string, nowMs int64) []clockReading {
	if b.clocks == nil {
		return nil
	}
	return b.clocks.Peek(eventID, nowMs)
}

// agentTakes: the agent p may get o (protocol 2; an order with no-bet zones only protocol 14, clockZoneProto).
func agentTakes(p *botPresence, o *botOrder) bool {
	return p.proto >= botProto && (len(o.clockZones) == 0 || p.proto >= clockZoneProto)
}

func newBotHub(reg *connRegistry, acc *accounts.Service) *botHub {
	b := &botHub{reg: reg, acc: acc, now: time.Now, agents: map[int64]map[int64]*botPresence{}, orders: map[string]*botOrder{},
		settings: map[int64]accounts.BotSettings{}, memPause: map[int64]string{}, pauseIDs: map[int64]string{}, commands: map[string]*pendingCommand{},
		limits: map[int64][]limitEntry{}, codes: map[codeKey]*codePrompt{},
		logs: &minuteLimiter{limit: logsPerMinute}, shots: &minuteLimiter{limit: shotsPerMinute}, auto: newAutoPicker(), autoPhase: "A",
		balMarks: map[acctKey]balMark{}, balLoaded: map[int64]bool{}, proxyGrants: map[proxyGrantKey]time.Time{}, proxyBusy: map[codeKey]bool{},
		ipChecks: newIPChecks(), verbose: newVerboseState(), hist: map[int64][]histLeg{}, histPending: map[int64][]histLeg{},
		remote: newRemoteHub(), remoteHeld: map[int64]map[string]bool{}}
	b.remote.setHeld = b.setRemoteHeld
	b.remote.knownWindow = b.knownRemoteWindow
	return b
}

// knownRemoteWindow: known = window is one of the agent's windows in its last status; status = the agent has sent a
// status (takes b.mu).
func (b *botHub) knownRemoteWindow(codeID int64, window string) (known, status bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, m := range b.agents {
		if p := m[codeID]; p != nil {
			for _, w := range p.windows {
				if w.ID == window {
					return true, true
				}
			}
			return false, p.proto > 0
		}
	}
	return false, false
}

// view is userID's GET /api/me/bot body.
func (b *botHub) view(userID int64) botView {
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	b.expireLocked(fx)
	v := b.viewLocked(userID)
	v.Auto = b.autoSummaryLocked(userID, fx)
	b.release(fx)
	if b.acc != nil {
		from, to := pragueDayOf(b.now())
		if day, err := b.acc.BotOrderDay(userID, from.UnixMilli(), to.UnixMilli()); err != nil {
			log.Error().Err(err).Msg("bot day stats failed")
		} else {
			v.Today = botToday{Orders: day.Orders, Placed: day.Placed}
		}
	}
	return v
}

// viewLocked aggregates userID's online agents and orders. No agents is the offline answer. A
// bookmaker (from any online agent's books or windows) is ready when a protocol-2 agent has an idle
// window of it that no order has reserved, usable when one has an idle, busy or logging_in window of it; busy:
// online and no ready window at all; update: online and no protocol-2 agent. dryRun is the setting.
// b.mu must be held.
func (b *botHub) viewLocked(userID int64) botView {
	st := b.settingsLocked(userID)
	v := botView{Books: []botBookView{}, DryRun: st.DryRun, Paused: st.Paused, PausedReason: st.PausedReason, OrdersAtOnce: st.OrdersAtOnce}
	for _, o := range b.orders {
		if o.userID != userID {
			continue
		}
		if o.state == orderRunning {
			v.Running++
		} else {
			v.Waiting++
		}
	}
	agents := b.agents[userID]
	if len(agents) == 0 {
		return v
	}
	v.Online, v.Update = true, true
	reserved := b.reservedLocked(userID)
	books := map[string]*botBookView{}
	book := func(name string) *botBookView {
		if books[name] == nil {
			books[name] = &botBookView{Bookmaker: name}
		}
		return books[name]
	}
	free := false
	for codeID, p := range agents {
		v.Update = v.Update && p.proto < botProto
		for _, bk := range p.books {
			book(bk.Bookmaker) // reported by an agent, but only a window makes it ready or usable
		}
		for _, w := range p.windows {
			bv := book(w.Bookmaker)
			if p.proto < botProto {
				continue
			}
			ok := w.State == "idle" && reserved[codeID][w.ID] == "" && !b.remoteHeld[codeID][w.ID]
			bv.Ready = bv.Ready || ok
			bv.Usable = bv.Usable || w.State == "idle" || w.State == "busy" || w.State == "logging_in"
			free = free || ok
		}
	}
	v.Busy = !free
	for _, bv := range books {
		v.Books = append(v.Books, *bv)
	}
	slices.SortFunc(v.Books, func(a, b botBookView) int { return strings.Compare(a.Bookmaker, b.Bookmaker) })
	return v
}

// presenceLocked returns userID's agent for codeID, or nil. b.mu must be held.
func (b *botHub) presenceLocked(userID, codeID int64) *botPresence {
	return b.agents[userID][codeID]
}

// attach makes c the bot socket of its code's agent: online, no books or windows yet, dry run. That
// code's older socket, if any, is closed; other codes' agents stay. The orders this code is running
// keep their windows reserved (an agent may reconnect mid-order, with money on a slip). Waiting
// orders are retried. The agent's registry row is upserted before the app is told.
func (b *botHub) attach(c *Client) {
	userID, codeID := c.principal.UserID, c.principal.CodeID
	b.loadSettings(userID)
	b.mu.Lock()
	fx := &effects{}
	b.expireLocked(fx)
	if b.agents[userID] == nil {
		b.agents[userID] = map[int64]*botPresence{}
	}
	old := b.agents[userID][codeID]
	b.agents[userID][codeID] = &botPresence{client: c, books: []botBook{}, dryRun: true, windowsJSON: "[]", windowsKey: "[]", humanJSON: "{}",
		idleSince: map[string]time.Time{}, reservedAt: b.now()}
	b.alertAttachLocked(userID, codeID, c.principal.CodeName, fx)
	b.dispatchLocked(userID, fx)
	b.release(fx)
	if old != nil {
		// Close waits for the peer's close frame; do not hold up the new socket's handler.
		go old.client.conn.Close(websocket.StatusNormalClosure, "replaced by a newer bot socket")
	}
	b.touch(userID, codeID)
	b.changed(userID)
	b.remotePresenceChanged(userID, codeID)
}

// detach takes the agent offline if c is still its code's bot socket (a replaced socket is not).
func (b *botHub) detach(c *Client) {
	userID, codeID := c.principal.UserID, c.principal.CodeID
	b.mu.Lock()
	p := b.agents[userID][codeID]
	if p == nil || p.client != c {
		b.mu.Unlock()
		return
	}
	delete(b.agents[userID], codeID)
	if len(b.agents[userID]) == 0 {
		delete(b.agents, userID)
	}
	b.alertDetachLocked(userID, codeID)
	b.mu.Unlock()
	b.touch(userID, codeID)
	b.changed(userID)
	b.remotePresenceChanged(userID, codeID)
}

// touch moves the agent's last seen in the registry (inserting its row on first connect).
func (b *botHub) touch(userID, codeID int64) {
	if b.acc == nil {
		return
	}
	if err := b.acc.TouchBotAgent(userID, codeID); err != nil {
		log.Error().Err(err).Int64("code", codeID).Msg("bot agent touch failed")
	}
}

var botChangedMsg = []byte(`{"type":"bot"}`)

// changed sends {"type":"bot"} to the user's non-bot /ws sockets; the app re-fetches GET /api/me/bot.
func (b *botHub) changed(userID int64) { b.reg.sendUser(userID, botChangedMsg) }

// principalOf is the principal RequireSession / RequireBotCode put on the request.
func principalOf(r *http.Request) accounts.Principal {
	p, _ := accounts.PrincipalFrom(r.Context())
	return p
}

// newBotAPI serves /api/me/bot and /api/me/bot/*, behind CSRF like the accounts API.
func newBotAPI(acc *accounts.Service, b *botHub) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /api/me/bot", acc.RequireSession(http.HandlerFunc(b.handleGet)))
	mux.Handle("POST /api/me/bot/orders", acc.RequireSession(http.HandlerFunc(b.handleOrder)))
	mux.Handle("GET /api/me/bot/orders", acc.RequireSession(http.HandlerFunc(b.handleGetOrders)))
	mux.Handle("POST /api/me/bot/orders/{id}/checked", acc.RequireSession(http.HandlerFunc(b.handleOrderChecked)))
	mux.Handle("DELETE /api/me/bot/orders/{id}", acc.RequireSession(http.HandlerFunc(b.handleCancelOrder)))
	mux.Handle("POST /api/me/bot/status", acc.RequireBotCode(http.HandlerFunc(b.handleStatus)))
	mux.Handle("POST /api/me/bot/events", acc.RequireBotCode(http.HandlerFunc(b.handleEvent)))
	mux.Handle("GET /api/me/bot/agents", acc.RequireSession(http.HandlerFunc(b.handleAgents)))
	mux.Handle("POST /api/me/bot/logs", acc.RequireBotCode(http.HandlerFunc(b.handlePostLogs)))
	mux.Handle("GET /api/me/bot/logs", acc.RequireSession(http.HandlerFunc(b.handleGetLogs)))
	mux.Handle("GET /api/me/bot/logs.txt", acc.RequireSession(http.HandlerFunc(b.handleLogsText)))
	mux.Handle("POST /api/me/bot/screenshots", acc.RequireBotCode(http.HandlerFunc(b.handlePostShot)))
	mux.Handle("GET /api/me/bot/screenshots/{id}", acc.RequireSession(http.HandlerFunc(b.handleGetShot)))
	mux.Handle("GET /api/me/bot/settings", acc.RequireSession(http.HandlerFunc(b.handleGetSettings)))
	mux.Handle("PUT /api/me/bot/settings", acc.RequireSession(http.HandlerFunc(b.handlePutSettings)))
	mux.Handle("POST /api/me/bot/agents/{agentId}/windows", acc.RequireSession(http.HandlerFunc(b.handleAddWindow)))
	mux.Handle("POST /api/me/bot/agents/{agentId}/windows/{windowId}/{action}", acc.RequireSession(http.HandlerFunc(b.handleWindowAction)))
	mux.Handle("POST /api/me/bot/agents/{agentId}/try", acc.RequireSession(http.HandlerFunc(b.handleTry)))
	mux.Handle("GET /api/me/bot/agents/{agentId}/limit-index", acc.RequireSession(http.HandlerFunc(b.handleGetLimitIndex)))
	mux.Handle("PUT /api/me/bot/agents/{agentId}/limit-index", acc.RequireSession(http.HandlerFunc(b.handlePutLimitIndex)))
	mux.Handle("GET /api/me/bot/agents/{agentId}/limit-index/measured", acc.RequireSession(http.HandlerFunc(b.handleGetMeasured)))
	mux.Handle("GET /api/me/bot/agents/{agentId}/routine", acc.RequireSession(http.HandlerFunc(b.handleGetRoutine)))
	mux.Handle("PUT /api/me/bot/agents/{agentId}/routine", acc.RequireSession(http.HandlerFunc(b.handlePutRoutine)))
	mux.Handle("PUT /api/me/bot/agents/{agentId}/verbose", acc.RequireSession(http.HandlerFunc(b.handlePutVerbose)))
	mux.Handle("GET /api/me/bot/routine", acc.RequireBotCode(http.HandlerFunc(b.handleOwnRoutine)))
	mux.Handle("POST /api/me/bot/commands", acc.RequireBotCode(http.HandlerFunc(b.handleCommandAck)))
	mux.Handle("PUT /api/me/bot/flows", acc.RequireBotCode(http.HandlerFunc(b.handlePutFlows)))
	mux.Handle("GET /api/me/bot/flows", acc.RequireSession(http.HandlerFunc(b.handleGetFlows)))
	mux.Handle("PUT /api/me/bot/agents/{agentId}/recordings/{kind}", acc.RequireSession(http.HandlerFunc(b.handlePutRecording)))
	mux.Handle("GET /api/me/bot/agents/{agentId}/recordings", acc.RequireSession(http.HandlerFunc(b.handleAgentRecordings)))
	mux.Handle("GET /api/me/bot/recordings", acc.RequireBotCode(http.HandlerFunc(b.handleOwnRecordings)))
	mux.Handle("GET /api/me/bot/recordings/{kind}", acc.RequireBotCode(http.HandlerFunc(b.handleOwnRecording)))
	mux.Handle("GET /api/me/bot/auto", acc.RequireSession(http.HandlerFunc(b.handleGetAuto)))
	mux.Handle("PUT /api/me/bot/auto", acc.RequireSession(http.HandlerFunc(b.handlePutAuto)))
	mux.Handle("POST /api/me/bot/auto/resume", acc.RequireSession(http.HandlerFunc(b.handleResumeAuto)))
	mux.Handle("GET /api/me/bot/auto/log", acc.RequireSession(http.HandlerFunc(b.handleAutoLog)))
	mux.Handle("DELETE /api/me/bot/auto/log", acc.RequireSession(http.HandlerFunc(b.handleClearAutoLog)))
	mux.Handle("GET /api/me/bot/bankroll", acc.RequireSession(http.HandlerFunc(b.handleBankroll)))
	mux.Handle("GET /api/me/bot/bankroll/orders", acc.RequireSession(http.HandlerFunc(b.handleBankrollOrders)))
	mux.Handle("PUT /api/me/bot/bankroll/orders/{orderId}/legs/{leg}", acc.RequireSession(http.HandlerFunc(b.handleBankrollResult)))
	mux.Handle("PUT /api/me/bot/bankroll/period", acc.RequireSession(http.HandlerFunc(b.handleBankrollPeriod)))
	mux.Handle("GET /api/me/bot/results/open", acc.RequireBotCode(http.HandlerFunc(b.handleOpenLegs)))
	mux.Handle("GET /api/me/bot/orders/{id}/late-cashout", acc.RequireBotCode(http.HandlerFunc(b.handleLateCashout)))
	mux.Handle("POST /api/me/bot/results", acc.RequireBotCode(http.HandlerFunc(b.handlePostResults)))
	mux.Handle("GET /api/me/bot/alerts", acc.RequireSession(http.HandlerFunc(b.handleGetAlerts)))
	mux.Handle("POST /api/me/bot/alerts/dismiss-all", acc.RequireSession(http.HandlerFunc(b.handleDismissAllAlerts)))
	mux.Handle("POST /api/me/bot/alerts/{id}/dismiss", acc.RequireSession(http.HandlerFunc(b.handleDismissAlert)))
	mux.Handle("GET /api/me/bot/alert-settings", acc.RequireSession(http.HandlerFunc(b.handleGetAlertSettings)))
	mux.Handle("PUT /api/me/bot/alert-settings", acc.RequireSession(http.HandlerFunc(b.handlePutAlertSettings)))
	// Bot logins: the feature switch and the HTTPS rule come first (loginGate), then CSRF and the auth.
	outer := http.NewServeMux()
	login := func(pattern string, h http.Handler) { outer.Handle(pattern, b.loginGate(accounts.CSRF(h))) }
	login("GET /api/me/bot/logins", acc.RequireSession(http.HandlerFunc(b.handleGetLogins)))
	login("PUT /api/me/bot/agents/{agentId}/windows/{windowId}/login", acc.RequireSession(http.HandlerFunc(b.handlePutLogin)))
	login("DELETE /api/me/bot/agents/{agentId}/windows/{windowId}/login", acc.RequireSession(http.HandlerFunc(b.handleDeleteLogin)))
	login("GET /api/me/bot/logins/mine", acc.RequireBotCode(http.HandlerFunc(b.handleOwnLogins)))
	login("POST /api/me/bot/logins/{windowId}/reveal", acc.RequireBotCode(http.HandlerFunc(b.handleReveal)))
	login("POST /api/me/bot/logins/{windowId}/result", acc.RequireBotCode(http.HandlerFunc(b.handleLoginResult)))
	// SMS codes from the app (bot_login_codes.go): the same gate.
	login("POST /api/me/bot/logins/{windowId}/code-prompt", acc.RequireBotCode(http.HandlerFunc(b.handleOpenCodePrompt)))
	login("POST /api/me/bot/logins/{windowId}/code-prompt/wrong", acc.RequireBotCode(http.HandlerFunc(b.handleWrongCode)))
	login("POST /api/me/bot/logins/{windowId}/code", acc.RequireBotCode(http.HandlerFunc(b.handleFetchCode)))
	login("GET /api/me/bot/login-codes", acc.RequireSession(http.HandlerFunc(b.handleGetLoginCodes)))
	login("POST /api/me/bot/agents/{agentId}/windows/{windowId}/login-code", acc.RequireSession(http.HandlerFunc(b.handleSubmitCode)))
	// Bot proxies (bot_proxies.go): the proxies' switch (the logins key) and the HTTPS rule first, then CSRF and the auth.
	proxy := func(pattern string, h http.Handler) { outer.Handle(pattern, b.proxyGate(accounts.CSRF(h))) }
	proxy("GET /api/me/bot/proxies", acc.RequireSession(http.HandlerFunc(b.handleGetProxies)))
	proxy("POST /api/me/bot/proxies", acc.RequireSession(http.HandlerFunc(b.handlePostProxy)))
	proxy("PUT /api/me/bot/proxies/{id}", acc.RequireSession(http.HandlerFunc(b.handlePutProxy)))
	proxy("DELETE /api/me/bot/proxies/{id}", acc.RequireSession(http.HandlerFunc(b.handleDeleteProxy)))
	proxy("POST /api/me/bot/proxies/{id}/check", b.proxyCheckRoute(acc)) // the app's Check, or an agent's result
	proxy("PUT /api/me/bot/agents/{agentId}/windows/{windowId}/proxy", acc.RequireSession(http.HandlerFunc(b.handlePutWindowProxy)))
	proxy("GET /api/me/bot/proxies/mine", acc.RequireBotCode(http.HandlerFunc(b.handleOwnProxies)))
	proxy("POST /api/me/bot/proxies/{id}/reveal", acc.RequireBotCode(http.HandlerFunc(b.handleRevealProxy)))
	// The IP check token (bot_ipcheck.go): not behind the proxies' switch; its two public routes are in newMux.
	mux.Handle("POST /api/me/bot/ipcheck", acc.RequireBotCode(http.HandlerFunc(b.handleNewIPCheck)))
	outer.Handle("/", accounts.CSRF(mux))
	return outer
}

func (b *botHub) handleGet(w http.ResponseWriter, r *http.Request) {
	accounts.WriteJSON(w, http.StatusOK, b.view(principalOf(r).UserID))
}

// newOrderID is 8 random bytes as 16 hex characters (order, command and screenshot ids).
func newOrderID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// trySend queues payload on c without blocking; false when its send buffer is full.
func (c *Client) trySend(payload []byte) bool {
	select {
	case c.send <- payload:
		return true
	default:
		return false
	}
}

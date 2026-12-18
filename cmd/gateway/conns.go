package main

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// connRegistry tracks every open WebSocket (both hubs) with its principal, so account changes
// (logout, disabled user, revoked extension code) close them and state writes notify the
// user's other feed sockets. It implements accounts.Connections.
type connRegistry struct {
	mu      sync.Mutex
	clients map[*Client]struct{}
	// codeRevoked, when set, hears of every revoked extension code before its sockets close (the bot alerts forget
	// that agent). Set once at start.
	codeRevoked func(codeID int64)
	// userClosed, when set, hears of every CloseUser (a user disabled, or a password reset) before the sockets close
	// (the bot alerts forget a disabled user's agents). Set once at start.
	userClosed func(userID int64)
	// access, when set, reads a user's entitlements now (accounts.Service.Entitlements); AccessChanged and recheck do
	// nothing without it. Set once at start.
	access func(userID int64) (accounts.Entitlements, error)
	// botsLost, when set, hears that a user's sockets needing bots are about to close because the plan lost bots (the
	// bots get today's pause first: botHub.planPause). Called without r.mu. Set once at start.
	botsLost func(userID int64)
}

func newConnRegistry() *connRegistry { return &connRegistry{clients: map[*Client]struct{}{}} }

func (r *connRegistry) add(c *Client) {
	r.mu.Lock()
	r.clients[c] = struct{}{}
	r.mu.Unlock()
}

func (r *connRegistry) remove(c *Client) {
	r.mu.Lock()
	delete(r.clients, c)
	r.mu.Unlock()
}

// closeWhere closes matching sockets with 1008. Close waits for the peer's close frame, so each
// runs in its own goroutine and the caller (an HTTP handler) is not held up.
func (r *connRegistry) closeWhere(match func(*Client) bool) {
	r.mu.Lock()
	var hit []*Client
	for c := range r.clients {
		if match(c) {
			hit = append(hit, c)
		}
	}
	r.mu.Unlock()
	for _, c := range hit {
		go c.conn.Close(websocket.StatusPolicyViolation, "signed out")
	}
}

func (r *connRegistry) CloseUser(id int64) {
	if r.userClosed != nil && id != 0 {
		r.userClosed(id)
	}
	r.closeWhere(func(c *Client) bool { return id != 0 && c.principal.UserID == id })
}

func (r *connRegistry) CloseSession(id int64) {
	r.closeWhere(func(c *Client) bool { return id != 0 && c.principal.SessionID == id })
}

func (r *connRegistry) CloseCode(id int64) {
	if r.codeRevoked != nil && id != 0 {
		r.codeRevoked(id)
	}
	r.closeWhere(func(c *Client) bool { return id != 0 && c.principal.CodeID == id })
}

// NotifyState sends {"type":"state","key":…} to the user's /ws sockets (not /ws/value), except
// the writer's own socket (client id exceptClient; empty notifies all). A full send buffer drops the message; the next change resends.
func (r *connRegistry) NotifyState(userID int64, key string, exceptClient string) {
	if userID == 0 {
		return
	}
	payload, _ := json.Marshal(WSMessage{Type: "state", Key: key})
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.clients {
		if !c.notify || c.principal.UserID != userID {
			continue
		}
		if c.cid != "" && c.cid == exceptClient {
			continue
		}
		select {
		case c.send <- payload:
		default:
		}
	}
}

// sendUser sends payload to the user's /ws sockets except the bot socket (the app's tabs and the
// extension). A full send buffer drops the message.
func (r *connRegistry) sendUser(userID int64, payload []byte) {
	if r == nil || userID == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.clients {
		if !c.notify || c.bot || c.principal.UserID != userID {
			continue
		}
		select {
		case c.send <- payload:
		default:
		}
	}
}

// statusPlanChanged closes an arb feed socket whose feed classes changed with the plan: the app reconnects (on any
// close) and gets the snapshot of its new classes.
const statusPlanChanged websocket.StatusCode = 4003

// botCloseDelay: a bot socket that lost the bots entitlement closes this long after its pause was queued, so the pause
// goes out first. A var for tests.
var botCloseDelay = 2 * time.Second

// accessVerdict is how a socket's close follows from its account's entitlements now.
type accessVerdict struct {
	status   websocket.StatusCode
	reason   string
	lostBots bool // the socket needed bots and the plan has none: the user's bots get paused first
}

// accessVerdictOf decides one socket: missing what it needs (Client.need) closes 1008 "plan ended"; an arb feed socket
// (notify, feed set) whose classes differ from the account's closes 4003 "plan changed". ok false = it stays open.
// The one rule AccessChanged (a plan change) and recheck (a socket just registered) share.
func accessVerdictOf(c *Client, ent accounts.Entitlements) (v accessVerdict, ok bool) {
	switch {
	case !ent.Has(c.need):
		return accessVerdict{websocket.StatusPolicyViolation, "plan ended", c.need&accounts.EntBots != 0 && !ent.Has(accounts.EntBots)}, true
	case c.notify && c.feed != 0 && c.feed != feedOf(ent):
		return accessVerdict{status: statusPlanChanged, reason: "plan changed"}, true
	}
	return accessVerdict{}, false
}

// AccessChanged re-reads userID's entitlements and closes the sockets that lost theirs (accessVerdictOf). A bot socket
// that lost bots: the user's bots are paused first (botsLost, once, no lock held) and the socket closes botCloseDelay
// later, from a timer goroutine, so the pause goes out first. Every other close runs in its own goroutine (Close
// waits for the peer's close frame). Called after every plan change (accounts) and by the expiry sweep. Implements
// accounts.Connections.
func (r *connRegistry) AccessChanged(userID int64) {
	if userID == 0 || r.access == nil {
		return
	}
	ent, err := r.access(userID)
	if err != nil {
		log.Error().Err(err).Int64("user", userID).Msg("plan change: entitlements unreadable; sockets left open")
		return
	}
	type hit struct {
		c *Client
		v accessVerdict
	}
	var hits []hit
	lostBots := false
	r.mu.Lock()
	for c := range r.clients {
		if c.principal.UserID != userID {
			continue
		}
		if v, ok := accessVerdictOf(c, ent); ok {
			hits = append(hits, hit{c, v})
			lostBots = lostBots || v.lostBots
		}
	}
	r.mu.Unlock()
	if lostBots && r.botsLost != nil {
		r.botsLost(userID)
	}
	for _, h := range hits {
		c, v := h.c, h.v
		if c.bot && v.lostBots {
			time.AfterFunc(botCloseDelay, func() { c.conn.Close(v.status, v.reason) })
			continue
		}
		go c.conn.Close(v.status, v.reason)
	}
	if len(hits) > 0 {
		log.Info().Int64("user", userID).Int("closed", len(hits)).Strs("entitlements", ent.Keys()).Msg("plan changed: sockets closed")
	}
}

// recheck is AccessChanged for one socket that has just been registered: need and feed were taken from the principal
// read at admit, and a plan change between admit and registration ran AccessChanged before the socket was in the
// registry. Reading the plan again after registering closes that gap (a change from here on finds the socket).
// Returns the verdict when the socket must close; the caller closes it itself (it is not attached yet, so a bot
// socket has no pause to wait for), after the user's bots were paused (botsLost) if it lost bots. A zero principal or
// an unreadable plan leaves the socket open.
func (r *connRegistry) recheck(c *Client) (accessVerdict, bool) {
	if r == nil || r.access == nil || c.principal.UserID == 0 {
		return accessVerdict{}, false
	}
	ent, err := r.access(c.principal.UserID)
	if err != nil {
		log.Error().Err(err).Int64("user", c.principal.UserID).Msg("plan recheck: entitlements unreadable; socket left open")
		return accessVerdict{}, false
	}
	v, ok := accessVerdictOf(c, ent)
	if ok && v.lostBots && r.botsLost != nil {
		r.botsLost(c.principal.UserID)
	}
	return v, ok
}

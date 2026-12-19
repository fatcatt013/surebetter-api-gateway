package main

import (
	"errors"
	"net/http"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// wsGate decides who may open a feed socket and protects the feed and Telegram routes.
// A nil gate (tests without accounts) leaves everything open, like before accounts existed.
type wsGate struct {
	acc      *accounts.Service
	reg      *connRegistry
	required bool          // AUTH_REQUIRED
	bots     *botHub       // bot presence and orders; newMux creates one when nil
	rdb      *redis.Client // match stats timelines (Check score); nil = route not mounted
	// afterAdmit, tests only: runs in wsHandler after admit and before the socket is registered, the window in which
	// a plan change cannot find the socket.
	afterAdmit func()
}

// admit returns the connecting principal: a ?ticket= (extension), else the session cookie of a same-site page. With
// AUTH_REQUIRED off, anyone else is admitted with a zero principal. planEnded: the credential is an extension code (or
// its ticket) whose account lost extension; the caller answers 403 plan_required whatever AUTH_REQUIRED says.
func (g *wsGate) admit(r *http.Request) (p accounts.Principal, ok, planEnded bool) {
	if g == nil || g.acc == nil {
		return accounts.Principal{}, true, false
	}
	if t := r.URL.Query().Get("ticket"); t != "" {
		p, ok, err := g.acc.RedeemTicketErr(t)
		if ok {
			return p, true, false
		}
		if errors.Is(err, accounts.ErrPlanRequired) {
			return accounts.Principal{}, false, true
		}
		return accounts.Principal{}, !g.required, false
	}
	// A browser always sends Origin on a WebSocket; a cookie from another site's page must not
	// open the feed. An absent Origin is a non-browser client.
	if o := r.Header.Get("Origin"); o == "" || accounts.SameHost(o, r) {
		p, ok, err := g.acc.Authenticate(r)
		if errors.Is(err, accounts.ErrPlanRequired) {
			return accounts.Principal{}, false, true
		}
		if err != nil {
			log.Error().Err(err).Msg("ws auth failed")
		}
		if ok {
			return p, true, false
		}
	}
	return accounts.Principal{}, !g.required, false
}

func (g *wsGate) track(c *Client) {
	if g != nil && g.reg != nil {
		g.reg.add(c)
	}
}

// stillValid re-checks a principal after track(), closing the window in which a logout could
// have run between admit and registration. Zero principals and nil gates are always valid. A non-nil error is the
// reason: accounts.ErrPlanRequired when an extension code's plan lost extension, anything else = signed out.
func (g *wsGate) stillValid(p accounts.Principal) error {
	if g == nil || g.acc == nil || p.UserID == 0 {
		return nil
	}
	return g.acc.Validity(p)
}

// invalidClose is the close reason for a principal stillValid refused.
func invalidClose(err error) string {
	if errors.Is(err, accounts.ErrPlanRequired) {
		return "plan ended"
	}
	return "signed out"
}

// recheck re-reads the plan of a socket that gate.track just registered (connRegistry.recheck): need and feed came from
// the principal admit read, and a plan change between admit and track ran AccessChanged without this socket. When it
// returns true the caller closes the socket with the verdict's status and reason and returns (nothing was attached or
// sent yet).
func (g *wsGate) recheck(c *Client) (accessVerdict, bool) {
	if g == nil || g.reg == nil {
		return accessVerdict{}, false
	}
	return g.reg.recheck(c)
}

func (g *wsGate) untrack(c *Client) {
	if g != nil && g.reg != nil {
		g.reg.remove(c)
	}
}

// protect requires a session or extension code when AUTH_REQUIRED is on.
func (g *wsGate) protect(h http.Handler) http.Handler {
	if g == nil || g.acc == nil || !g.required {
		return h
	}
	return g.acc.RequireAuth(h)
}

// adminOnly requires an admin session (and same-site writes) when AUTH_REQUIRED is on.
func (g *wsGate) adminOnly(h http.Handler) http.Handler {
	if g == nil || g.acc == nil || !g.required {
		return h
	}
	return g.acc.RequireAdmin(accounts.CSRF(h))
}

// ownerOnly requires a session whose staff role is Owner (and same-site writes) when AUTH_REQUIRED is on; a staff
// Admin has users.role admin too, so adminOnly would pass them (settings are Owner-only in the role matrix).
func (g *wsGate) ownerOnly(h http.Handler) http.Handler {
	if g == nil || g.acc == nil || !g.required {
		return h
	}
	return g.acc.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := accounts.PrincipalFrom(r.Context()); !ok || p.StaffRole != accounts.StaffOwner {
			accounts.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		accounts.CSRF(h).ServeHTTP(w, r)
	}))
}

// botAllowed reports whether p may open the bot socket (/ws?bot=1): only a bot code's principal.
func (g *wsGate) botAllowed(p accounts.Principal) bool {
	return g != nil && g.bots != nil && p.UserID != 0 && p.CodeID != 0 && p.CodeKind == accounts.KindBot
}

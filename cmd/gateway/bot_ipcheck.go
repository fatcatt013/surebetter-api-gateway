package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The IP check (contract 2026-12-04-bot-proxies-contract.md §4.3): before a proxied window may reach a bookmaker, the
// agent asks for a one-time token, opens /api/ipcheck/<token> in that window's Chrome and reads the result. The check
// passes only when the page was seen from an IP that is not the agent's. Tokens live in memory only (60 s).

// ipCheckTTL is how long a token is valid.
const ipCheckTTL = 60 * time.Second

// ipChecksPerCode caps the open tokens of one bot code.
const ipChecksPerCode = 20

// ipCheckSweepEvery is the janitor's period.
const ipCheckSweepEvery = 30 * time.Second

var (
	ipCheckTokenPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	ipCheckPage         = []byte(`<!doctype html><meta charset="utf-8"><title>ok</title>`)
)

// ipCheck is one open token: the code that asked, the agent's IPs (the request's and its bot socket's), when it was
// made and the IP the page was first seen from.
type ipCheck struct {
	codeID   int64
	agentIPs []string
	created  time.Time
	seen     bool
	seenIP   string
}

// ipChecks holds the open tokens under their own mutex (never taken with botHub.mu held by this file's callers).
type ipChecks struct {
	mu sync.Mutex
	m  map[string]*ipCheck
}

func newIPChecks() *ipChecks { return &ipChecks{m: map[string]*ipCheck{}} }

// ipCheckAnswer is the POST /api/me/bot/ipcheck body.
type ipCheckAnswer struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expiresAt"`
}

func expired(c *ipCheck, now time.Time) bool { return !now.Before(c.created.Add(ipCheckTTL)) }

// create makes a token for codeID; ok false when the code already has ipChecksPerCode open ones.
func (c *ipChecks) create(codeID int64, agentIPs []string, now time.Time) (ipCheckAnswer, bool) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	token := hex.EncodeToString(raw)
	c.mu.Lock()
	defer c.mu.Unlock()
	open := 0
	for _, x := range c.m {
		if x.codeID == codeID && !expired(x, now) {
			open++
		}
	}
	if open >= ipChecksPerCode {
		return ipCheckAnswer{}, false
	}
	c.m[token] = &ipCheck{codeID: codeID, agentIPs: agentIPs, created: now}
	return ipCheckAnswer{Token: token, ExpiresAt: now.Add(ipCheckTTL).UnixMilli()}, true
}

// lookupLocked is token's open check, or nil (an expired one is dropped). c.mu must be held.
func (c *ipChecks) lookupLocked(token string, now time.Time) *ipCheck {
	x := c.m[token]
	if x != nil && expired(x, now) {
		delete(c.m, token)
		return nil
	}
	return x
}

// sweep drops the expired tokens.
func (c *ipChecks) sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for token, x := range c.m {
		if expired(x, now) {
			delete(c.m, token)
		}
	}
}

// run is the janitor: every 30 s it drops the expired tokens, until ctx ends.
func (c *ipChecks) run(ctx context.Context, now func() time.Time) {
	t := time.NewTicker(ipCheckSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.sweep(now())
		}
	}
}

// ipv4Of is s as an IPv4 address (an IPv4-mapped IPv6 address unmapped); ok false for anything else.
func ipv4Of(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	a = a.Unmap()
	return a, a.Is4()
}

// sameAsAgent: seen is one of the agent's IPs. The comparison is IPv4 with IPv4 (contract §2): when seen or any of
// the agent's IPs is not an IPv4 address, nothing proves the request went another way, so it counts as the same
// (the check fails rather than passes).
func sameAsAgent(seen string, agentIPs []string) bool {
	s, ok := ipv4Of(seen)
	if !ok {
		return true
	}
	for _, ip := range agentIPs {
		a, ok := ipv4Of(ip)
		if !ok || a == s {
			return true
		}
	}
	return false
}

// handleNewIPCheck is POST /api/me/bot/ipcheck {}: a one-time token for the calling agent (200 {token, expiresAt});
// 429 too_many_checks with 20 open. The agent's IPs are this request's client IP and its bot socket's, if attached.
func (b *botHub) handleNewIPCheck(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<10))
	p := principalOf(r)
	ips := []string{accounts.ClientIP(r)}
	b.mu.Lock()
	if pres := b.presenceLocked(p.UserID, p.CodeID); pres != nil && pres.client.ip != "" && pres.client.ip != ips[0] {
		ips = append(ips, pres.client.ip)
	}
	b.mu.Unlock()
	a, ok := b.ipChecks.create(p.CodeID, ips, b.now())
	if !ok {
		accounts.WriteError(w, http.StatusTooManyRequests, "too_many_checks")
		return
	}
	log.Debug().Int64("user", p.UserID).Int64("code", p.CodeID).Msg("bot ip check token")
	accounts.WriteJSON(w, http.StatusOK, a)
}

// newIPCheckAPI serves the two public routes under /api/ipcheck/: no auth, no CSRF, no session cookie read.
func newIPCheckAPI(b *botHub) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ipcheck/{token}", b.handleIPCheckPage)
	mux.HandleFunc("GET /api/ipcheck/{token}/result", b.handleIPCheckResult)
	return mux
}

// handleIPCheckPage is GET /api/ipcheck/{token}: 404 for an unknown or expired token; else the first visit stores
// the client IP, and every visit gets a tiny HTML page (no-store).
func (b *botHub) handleIPCheckPage(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	c := b.ipChecks
	c.mu.Lock()
	var x *ipCheck
	if ipCheckTokenPattern.MatchString(token) {
		x = c.lookupLocked(token, b.now())
	}
	found := x != nil
	if found && !x.seen {
		x.seen, x.seenIP = true, accounts.ClientIP(r)
	}
	c.mu.Unlock()
	if !found {
		accounts.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	w.Write(ipCheckPage)
}

// handleIPCheckResult is GET /api/ipcheck/{token}/result: {"seen":false} while not seen; once seen {"seen":true, ip,
// sameAsAgent} and the token is deleted. 404 for an unknown or expired token. What the answer says, and the deletion,
// are decided under c.mu from copies, so a visit landing meanwhile can neither be half-read nor keep a seen token.
func (b *botHub) handleIPCheckResult(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	c := b.ipChecks
	var found, seen bool
	var seenIP string
	var agentIPs []string
	c.mu.Lock()
	if ipCheckTokenPattern.MatchString(token) {
		if x := c.lookupLocked(token, b.now()); x != nil {
			found, seen, seenIP, agentIPs = true, x.seen, x.seenIP, slices.Clone(x.agentIPs)
			if seen {
				delete(c.m, token)
			}
		}
	}
	c.mu.Unlock()
	switch {
	case !found:
		accounts.WriteError(w, http.StatusNotFound, "not_found")
	case !seen:
		accounts.WriteJSON(w, http.StatusOK, map[string]bool{"seen": false})
	default:
		accounts.WriteJSON(w, http.StatusOK, struct {
			Seen        bool   `json:"seen"`
			IP          string `json:"ip"`
			SameAsAgent bool   `json:"sameAsAgent"`
		}{true, seenIP, sameAsAgent(seenIP, agentIPs)})
	}
}

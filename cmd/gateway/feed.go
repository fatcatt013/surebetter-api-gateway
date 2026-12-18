package main

import (
	"encoding/json"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// Feed classes: which items a socket receives. The bits are the accounts entitlement bits arbs_prematch (1) and
// arbs_live (2), so the arb hub keeps one shared patch stream per entitlement combination (prematch only, live only,
// both), never one per user (spec "Entitlements and enforcement"). Value sockets get feedAll.
const (
	feedPrematch = uint8(accounts.EntArbsPrematch)
	feedLive     = uint8(accounts.EntArbsLive)
	feedAll      = feedPrematch | feedLive
)

// classOf is an item's feed class.
func classOf(live bool) uint8 {
	if live {
		return feedLive
	}
	return feedPrematch
}

// feedOf is the arb feed classes an account's entitlements include (0 = none).
func feedOf(ent accounts.Entitlements) uint8 { return uint8(ent) & feedAll }

// opsFor keeps the ops a socket of feed f receives: those of its classes and unclassified ones (cls 0); an item that
// left one of its classes (drop) arrives as a remove.
func opsFor(ops []PatchOp, f uint8) []PatchOp {
	if f == feedAll {
		return ops
	}
	out := make([]PatchOp, 0, len(ops))
	for _, op := range ops {
		switch {
		case op.cls == 0 || op.cls&f != 0:
			out = append(out, op)
		case op.drop&f != 0:
			out = append(out, PatchOp{Op: "remove", Path: op.Path})
		}
	}
	return out
}

// patchPayload is one patch message; nil for no ops or a marshal error (logged).
func patchPayload(ops []PatchOp) []byte {
	if len(ops) == 0 {
		return nil
	}
	b, err := json.Marshal(WSMessage{Type: "patch", Ops: ops})
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal patch")
		return nil
	}
	return b
}

// feedFor is the feed classes p's socket or snapshot gets: everything for a zero principal (AUTH_REQUIRED off and
// nobody signed in, as before plans) and on the value channel (gated by value_bets in needOf), else the account's arb
// classes (0 = none: refused).
func feedFor(p accounts.Principal, arb bool) uint8 {
	if p.UserID == 0 || !arb {
		return feedAll
	}
	return feedOf(p.Ent)
}

// needOf is what p's socket needs to open and to stay open: an extension code's the extension entitlement, and on the
// value channel value_bets. A bot code's sockets need nothing of their own (architecture note 7: the agent posts its
// status and order events only while its bot socket is open, and forgets its code on a 403, so refusing or closing it
// would lose the results of bets already placed; the plan-end pause is the bot gate); a bot code on the arb feed needs
// an arb class like any feed socket (feedFor). A zero principal needs nothing.
func needOf(p accounts.Principal, value bool) accounts.Entitlements {
	if p.UserID == 0 {
		return 0
	}
	var n accounts.Entitlements
	if p.CodeID != 0 && p.CodeKind != accounts.KindBot {
		n |= accounts.EntExtension
	}
	if value {
		n |= accounts.EntValueBets
	}
	return n
}

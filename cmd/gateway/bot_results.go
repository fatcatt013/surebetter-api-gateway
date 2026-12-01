package main

import (
	"encoding/json"
	"math"
	"net/http"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// The bot reads its own settled tickets (bankroll Phase 2 contract, 2026-12-01): the agent lists its open ledger legs
// (GET /api/me/bot/results/open) and posts the results it read from the bookmakers' bet histories
// (POST /api/me/bot/results). A leg the owner set by hand is never changed.

// openLegsMax is the most open legs one list returns (oldest placed first).
const openLegsMax = 500

// openLegView is one open leg in GET /api/me/bot/results/open.
type openLegView struct {
	OrderID     string   `json:"orderId"`
	Leg         int      `json:"leg"`
	WindowID    string   `json:"windowId"`
	Bookmaker   string   `json:"bookmaker"`
	Match       string   `json:"match"`
	Market      string   `json:"market"`
	MarketType  string   `json:"marketType"`
	Line        *float64 `json:"line"`
	Label       string   `json:"label"`
	Odds        float64  `json:"odds"`
	Stake       float64  `json:"stake"`
	PlacedAt    int64    `json:"placedAt"`
	TicketID    *string  `json:"ticketId"`
	Live        bool     `json:"live"`
	Sport       string   `json:"sport"`
	StartTime   int64    `json:"startTime"`
	ExpectedEnd int64    `json:"expectedEnd"`
	Voidable    bool     `json:"voidable"`
}

// openLegsOf is codeID's open real legs among orders (oldest placed first, then order id and leg), at most openLegsMax.
func openLegsOf(orders []*ledgerOrder, codeID int64) []openLegView {
	out := []openLegView{}
	for _, o := range orders {
		for _, l := range o.legs {
			if l.CodeID != codeID || l.Result != "open" {
				continue
			}
			v := openLegView{OrderID: l.OrderID, Leg: l.Leg, WindowID: l.WindowID, Bookmaker: l.Bookmaker, Match: l.Match, Market: l.Market,
				MarketType: l.MarketType, Line: l.Line, Label: l.Label, Odds: l.Odds, Stake: l.Stake, PlacedAt: l.PlacedAt,
				Live: o.info.IsLive || o.info.Live, Sport: o.info.Sport, StartTime: o.info.StartTime,
				ExpectedEnd: legExpectedEnd(o.info, l.PlacedAt), Voidable: l.Voidable}
			if l.TicketID != "" {
				id := l.TicketID
				v.TicketID = &id
			}
			out = append(out, v)
		}
	}
	slices.SortStableFunc(out, func(x, y openLegView) int {
		switch {
		case x.PlacedAt != y.PlacedAt:
			return int(x.PlacedAt - y.PlacedAt)
		case x.OrderID != y.OrderID:
			if x.OrderID < y.OrderID {
				return -1
			}
			return 1
		}
		return x.Leg - y.Leg
	})
	if len(out) > openLegsMax {
		out = out[:openLegsMax]
	}
	return out
}

// handleOpenLegs is GET /api/me/bot/results/open (bot code): the calling agent's open ledger legs.
func (b *botHub) handleOpenLegs(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r)
	orders, err := b.loadLedger(p.UserID)
	if err != nil {
		log.Error().Err(err).Msg("bot open legs read failed")
		accounts.WriteError(w, http.StatusInternalServerError, "internal")
		return
	}
	accounts.WriteJSON(w, http.StatusOK, map[string]any{"legs": openLegsOf(orders, p.CodeID)})
}

// resultItem is one result in POST /api/me/bot/results.
type resultItem struct {
	OrderID   string   `json:"orderId"`
	Leg       int      `json:"leg"`
	WindowID  string   `json:"windowId"`
	Result    string   `json:"result"`
	Payout    *float64 `json:"payout"`
	SettledAt *int64   `json:"settledAt"`
	TicketID  string   `json:"ticketId"`
}

// resultsIn is the POST /api/me/bot/results body.
type resultsIn struct {
	Results []resultItem `json:"results"`
}

// resultsMax is the most results one post may carry.
const resultsMax = 50

// payoutSlack is how far a reported payout of a won, lost, void or half result may be from the computed one (Kč): the
// sites round.
const payoutSlack = 1.0

// botResults are the results an agent may report (never open or not_placed).
var botResults = map[string]bool{"won": true, "lost": true, "void": true, "half_won": true, "half_lost": true, "cashed_out": true}

// Result statuses of POST /api/me/bot/results.
const (
	resultOK       = "ok"
	resultSame     = "same"
	resultManual   = "manual"
	resultNotFound = "not_found"
	resultBad      = "bad_result"
)

// resultStatus is one item's answer.
type resultStatus struct {
	OrderID string `json:"orderId"`
	Leg     int    `json:"leg"`
	Status  string `json:"status"`
}

// validResult checks an item against its stored leg l at now: a known result, a finite payout 0–maxKc within
// payoutSlack of the computed one (cashed_out: at most the win), half results on a voidable leg only, settledAt in
// (0, now + 5 min].
func validResult(in resultItem, l accounts.BotLedgerLeg, now int64) bool {
	if !botResults[in.Result] || in.Payout == nil || in.SettledAt == nil {
		return false
	}
	p := *in.Payout
	if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > maxKc || *in.SettledAt <= 0 || *in.SettledAt > now+settleAheadMs {
		return false
	}
	if (in.Result == "half_won" || in.Result == "half_lost") && !l.Voidable {
		return false
	}
	if in.Result == "cashed_out" {
		return p <= l.Stake*l.Odds+payoutSlack // a cashout never pays more than the win
	}
	want := legPayout(in.Result, l.Stake, l.Odds, nil)
	return want != nil && math.Abs(p-*want) <= payoutSlack+1e-9
}

// applyResult stores one item for userID's agent codeID at now and says how it went. b.dbMu must be held.
func (b *botHub) applyResult(userID, codeID int64, in resultItem, now int64) (string, error) {
	if runeLen(in.OrderID) > 64 || in.Leg < 0 || in.Leg > 1 {
		return resultNotFound, nil
	}
	l, found, err := b.acc.BotLedgerLegOf(userID, in.OrderID, in.Leg)
	if err != nil {
		return "", err
	}
	if !found || l.CodeID != codeID || l.WindowID != in.WindowID || l.Result == notPlaced {
		return resultNotFound, nil
	}
	if l.ResultSource == "manual" && l.Result != "open" {
		return resultManual, nil
	}
	if !validResult(in, l, now) {
		return resultBad, nil
	}
	// A ticket id is one leg's: another than the leg's own, or one another leg of the user holds, is refused.
	ticket := ticketIDOf(in.TicketID)
	if ticket != "" {
		if l.TicketID != "" && l.TicketID != ticket {
			return resultBad, nil
		}
		elsewhere, err := b.acc.BotLedgerTicketElsewhere(userID, ticket, in.OrderID, in.Leg)
		if err != nil {
			return "", err
		}
		if elsewhere {
			return resultBad, nil
		}
	}
	payout := round(*in.Payout, 2)
	if l.ResultSource == "bot" && l.Result == in.Result && l.Payout != nil && cents(*l.Payout) == cents(payout) {
		return resultSame, nil
	}
	ok, err := b.acc.SetBotLedgerResultByBot(userID, in.OrderID, in.Leg, in.Result, payout, *in.SettledAt, ticket, now)
	if err != nil {
		return "", err
	}
	if !ok {
		return resultManual, nil // set by hand between the read and the write (never expected under dbMu)
	}
	return resultOK, nil
}

// handlePostResults is POST /api/me/bot/results (bot code): the results the agent read from its windows' bet
// histories, each answered ok, same, manual, not_found or bad_result in the body's order. 400 bad_results: not JSON,
// no results, more than 50. The user's app sockets get one {"type":"bot"} when any item was stored.
func (b *botHub) handlePostResults(w http.ResponseWriter, r *http.Request) {
	var in resultsIn
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil || len(in.Results) == 0 || len(in.Results) > resultsMax {
		accounts.WriteError(w, http.StatusBadRequest, "bad_results")
		return
	}
	p := principalOf(r)
	now := b.now().UnixMilli()
	out := make([]resultStatus, 0, len(in.Results))
	stored := 0
	b.dbMu.Lock()
	for _, item := range in.Results {
		status, err := b.applyResult(p.UserID, p.CodeID, item, now)
		if err != nil {
			b.dbMu.Unlock()
			log.Error().Err(err).Msg("bot results write failed")
			accounts.WriteError(w, http.StatusInternalServerError, "internal")
			if stored > 0 {
				b.changed(p.UserID)
			}
			return
		}
		if status == resultOK {
			stored++
		}
		out = append(out, resultStatus{OrderID: item.OrderID, Leg: item.Leg, Status: status})
	}
	b.dbMu.Unlock()
	if stored > 0 {
		log.Info().Int64("user", p.UserID).Int64("code", p.CodeID).Int("stored", stored).Msg("bot results stored")
		b.changed(p.UserID)
	}
	accounts.WriteJSON(w, http.StatusOK, map[string]any{"results": out})
}

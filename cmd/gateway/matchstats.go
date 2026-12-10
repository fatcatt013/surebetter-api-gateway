package main

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// GET /api/me/matchstats/{eventId}?books=a,b (Check score, specs surebetter-common/docs/superpowers/specs/
// 2026-12-10-check-score-design.md and 2026-12-10-check-score-all-sports-design.md): the matchstats service's
// timeline matchstats:tl:{eventId} folded per book. Read only.

var (
	msEventIDRe = regexp.MustCompile(`^[a-z0-9-]{1,48}:[A-Za-z0-9_-]{1,64}$`)
	msBookRe    = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
)

const (
	msMaxBooks   = 4
	msMaxHistory = 200
	msTimeout    = 2 * time.Second
)

type msPair struct {
	Home int64 `json:"home"`
	Away int64 `json:"away"`
}

type matchStatsLatest struct {
	Home      *int64   `json:"home"`
	Away      *int64   `json:"away"`
	Periods   []msPair `json:"periods"`
	Period    *int64   `json:"period,omitempty"`
	ClockS    *int64   `json:"clock_s,omitempty"`
	ClockText string   `json:"clock_text"`
	State     string   `json:"state"`
	StateText string   `json:"state_text"`
	Red       *msPair  `json:"red"`
	Yellow    *msPair  `json:"yellow"`
	Corners   *msPair  `json:"corners"`
	Game      string   `json:"game,omitempty"`   // tennis: points of the current game, home first ("40:AD")
	Server    string   `json:"server,omitempty"` // tennis: "home" | "away"
	periods   string   // the periods string last folded (a periods-only change is a real change)
	ChangedAt int64    `json:"changed_at"` // ts of the newest non-clock entry
	ReadAt    int64    `json:"read_at"`    // ts of the newest entry
}

type matchStatsEntry struct {
	TS        int64   `json:"ts"`
	Kind      string  `json:"kind"`
	Home      *int64  `json:"home,omitempty"`
	Away      *int64  `json:"away,omitempty"`
	Period    *int64  `json:"period,omitempty"`
	ClockText string  `json:"clock_text,omitempty"`
	State     string  `json:"state,omitempty"`
	StateText string  `json:"state_text,omitempty"`
	Red       *msPair `json:"red,omitempty"`
	Yellow    *msPair `json:"yellow,omitempty"`
	Corners   *msPair `json:"corners,omitempty"`
	Game      *string `json:"game,omitempty"`
	Server    *string `json:"server,omitempty"`
}

type matchStatsBook struct {
	Latest  *matchStatsLatest `json:"latest"`
	History []matchStatsEntry `json:"history"`
}

type matchStatsAnswer struct {
	EventID string                     `json:"event_id"`
	Books   map[string]*matchStatsBook `json:"books"`
}

func newMatchStatsAPI(acc *accounts.Service, rdb *redis.Client) http.Handler {
	mux := http.NewServeMux()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handleMatchStats(rdb, w, r) })
	if acc != nil {
		mux.Handle("GET /api/me/matchstats/{eventId}", acc.RequireSession(h))
		return accounts.CSRF(mux)
	}
	return mux
}

func handleMatchStats(rdb *redis.Client, w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("eventId")
	if !msEventIDRe.MatchString(id) {
		accounts.WriteError(w, http.StatusBadRequest, "bad_event")
		return
	}
	books := strings.Split(r.URL.Query().Get("books"), ",")
	if len(books) == 0 || len(books) > msMaxBooks {
		accounts.WriteError(w, http.StatusBadRequest, "bad_books")
		return
	}
	ans := matchStatsAnswer{EventID: id, Books: map[string]*matchStatsBook{}}
	for _, b := range books {
		if !msBookRe.MatchString(b) {
			accounts.WriteError(w, http.StatusBadRequest, "bad_books")
			return
		}
		ans.Books[b] = &matchStatsBook{History: []matchStatsEntry{}}
	}
	ctx, cancel := context.WithTimeout(r.Context(), msTimeout)
	defer cancel()
	msgs, err := rdb.XRange(ctx, "matchstats:tl:"+id, "-", "+").Result()
	if err != nil {
		accounts.WriteError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	for _, m := range msgs {
		v := m.Values
		book := msStr(v, "book")
		bk := ans.Books[book]
		if bk == nil {
			continue
		}
		e := matchStatsEntry{
			TS: msInt(v, "ts"), Kind: msStr(v, "kind"), Home: msIntP(v, "home"), Away: msIntP(v, "away"),
			Period: msIntP(v, "period"), State: msStr(v, "state"), StateText: msStr(v, "state_text"),
			Red: msPairOf(msStr(v, "red")), Yellow: msPairOf(msStr(v, "yellow")), Corners: msPairOf(msStr(v, "corners")),
			Game: msStrP(v, "game"), Server: msStrP(v, "server"),
		}
		if e.Home != nil {
			if _, has := v["clock_text"]; has {
				e.ClockText = msStr(v, "clock_text")
			} else if t := msStr(v, "text"); t != msStr(v, "state_text") {
				e.ClockText = t // written before the engine's clock_text field
			}
		} else if e.StateText == "" {
			e.StateText = msStr(v, "text") // a state entry without a score carries the state text in `text`
		}
		gameOnly := e.Kind == "stats" && (e.Game != nil || e.Server != nil) && bk.Latest != nil &&
			msPairEq(e.Red, bk.Latest.Red) && msPairEq(e.Yellow, bk.Latest.Yellow) && msPairEq(e.Corners, bk.Latest.Corners)
		msFold(bk, e, msStr(v, "periods"), msIntP(v, "clock_s"))
		// a clock entry is no history line; neither is a change of the tennis game or server alone (it would push
		// the set lines past the cap); both still fold into latest
		if e.Kind != "clock" && !gameOnly {
			bk.History = append(bk.History, e)
		}
	}
	for _, bk := range ans.Books {
		h := bk.History
		sort.SliceStable(h, func(i, j int) bool { return h[i].TS > h[j].TS })
		if len(h) > msMaxHistory {
			h = h[:msMaxHistory]
		}
		bk.History = h
	}
	accounts.WriteJSON(w, http.StatusOK, ans)
}

// msFold applies one entry (oldest first) to the book's latest values: each field it carries replaces the old one.
func msFold(bk *matchStatsBook, e matchStatsEntry, periods string, clockS *int64) {
	if bk.Latest == nil {
		bk.Latest = &matchStatsLatest{Periods: []msPair{}}
	}
	l := bk.Latest
	if e.Home != nil && e.Away != nil {
		l.Home, l.Away = e.Home, e.Away
		l.ClockText = e.ClockText
		l.ClockS = clockS
	}
	periodsChanged := false
	if periods != "" {
		periodsChanged = periods != l.periods
		l.periods = periods
		l.Periods = msPeriods(periods)
	}
	if e.Period != nil {
		l.Period = e.Period
	}
	if e.State != "" {
		l.State = e.State
	}
	if e.StateText != "" {
		l.StateText = e.StateText
	}
	if e.Red != nil {
		l.Red = e.Red
	}
	if e.Yellow != nil {
		l.Yellow = e.Yellow
	}
	if e.Corners != nil {
		l.Corners = e.Corners
	}
	if e.Game != nil {
		l.Game = *e.Game
	}
	if e.Server != nil && (*e.Server == "" || *e.Server == "home" || *e.Server == "away") {
		l.Server = *e.Server
	}
	if (e.Kind != "clock" || periodsChanged) && e.TS > l.ChangedAt {
		l.ChangedAt = e.TS
	}
	if e.TS > l.ReadAt {
		l.ReadAt = e.TS
	}
}

func msStr(v map[string]any, k string) string {
	s, _ := v[k].(string)
	return s
}

// msStrP is the string a stream field holds, nil when the entry does not carry the key ("" is a value: it clears).
// msPairEq: both nil or the same counts. An entry that carries no count (nil) is "unchanged" for the caller.
func msPairEq(a, b *msPair) bool {
	if a == nil {
		return true
	}
	return b != nil && *a == *b
}

func msStrP(v map[string]any, k string) *string {
	s, ok := v[k].(string)
	if !ok {
		return nil
	}
	return &s
}

func msInt(v map[string]any, k string) int64 {
	n, _ := strconv.ParseInt(msStr(v, k), 10, 64)
	return n
}

func msIntP(v map[string]any, k string) *int64 {
	s := msStr(v, k)
	if s == "" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func msPairOf(s string) *msPair {
	h, a, ok := strings.Cut(s, ":")
	if !ok {
		return nil
	}
	hn, err1 := strconv.ParseInt(h, 10, 64)
	an, err2 := strconv.ParseInt(a, 10, 64)
	if err1 != nil || err2 != nil {
		return nil
	}
	return &msPair{Home: hn, Away: an}
}

func msPeriods(s string) []msPair {
	out := []msPair{}
	for _, part := range strings.Split(s, ",") {
		if p := msPairOf(part); p != nil {
			out = append(out, *p)
		}
	}
	return out
}

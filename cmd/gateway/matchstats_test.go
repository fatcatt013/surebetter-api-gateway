package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"

	"github.com/surebetter/api-gateway/internal/accounts"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func msRig(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	return redis.NewClient(&redis.Options{Addr: mr.Addr()}), mr
}

func msAdd(t *testing.T, rdb *redis.Client, key string, kv map[string]any) {
	t.Helper()
	if err := rdb.XAdd(context.Background(), &redis.XAddArgs{Stream: key, Values: kv}).Err(); err != nil {
		t.Fatal(err)
	}
}

func msGet(t *testing.T, rdb *redis.Client, id, books string) (*httptest.ResponseRecorder, matchStatsAnswer) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/me/matchstats/x?books="+url.QueryEscape(books), nil)
	r.SetPathValue("eventId", id)
	w := httptest.NewRecorder()
	handleMatchStats(rdb, w, r)
	var a matchStatsAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &a)
	return w, a
}

func TestMatchStats_FoldsLatestAndHistoryPerBook(t *testing.T) {
	rdb, _ := msRig(t)
	k := "matchstats:tl:football-live:abc123"
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "1000", "kind": "score", "home": "0", "away": "0", "periods": "0:0", "text": "1'", "state": "running", "state_text": "1. poločas", "corners": "0:0", "yellow": "0:0", "red": "0:0"})
	msAdd(t, rdb, k, map[string]any{"book": "fortuna", "ts": "1100", "kind": "score", "home": "0", "away": "0", "text": "1. pol. - 1m"})
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "61000", "kind": "clock", "home": "0", "away": "0", "clock_s": "60", "text": "2'"})
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "90000", "kind": "stats", "home": "0", "away": "0", "periods": "0:0", "text": "2'", "corners": "1:0", "yellow": "0:0", "red": "0:0"})
	msAdd(t, rdb, k, map[string]any{"book": "betano", "ts": "95000", "kind": "score", "home": "1", "away": "0"})

	w, a := msGet(t, rdb, "football-live:abc123", "tipsport,fortuna")
	if w.Code != http.StatusOK {
		t.Fatalf("code %d body %s", w.Code, w.Body.String())
	}
	if _, ok := a.Books["betano"]; ok {
		t.Fatal("books outside ?books= are left out")
	}
	tp := a.Books["tipsport"]
	if tp == nil || tp.Latest == nil {
		t.Fatalf("tipsport: %+v", tp)
	}
	l := tp.Latest
	if *l.Home != 0 || l.Corners == nil || l.Corners.Home != 1 || l.ClockText != "2'" || l.StateText != "1. poločas" || l.State != "running" {
		t.Fatalf("latest: %+v", l)
	}
	if l.ChangedAt != 90000 || l.ReadAt != 90000 || len(l.Periods) != 1 {
		t.Fatalf("changed/read/periods: %+v", l)
	}
	if len(tp.History) != 2 || tp.History[0].Kind != "stats" || tp.History[1].Kind != "score" {
		t.Fatalf("history newest first, no clock samples: %+v", tp.History)
	}
	if fo := a.Books["fortuna"]; fo == nil || fo.Latest == nil || fo.Latest.ClockText != "1. pol. - 1m" {
		t.Fatalf("fortuna: %+v", fo)
	}
}

func TestMatchStats_EmptyStreamAndUnknownBook(t *testing.T) {
	rdb, _ := msRig(t)
	w, a := msGet(t, rdb, "football-live:none", "sazkabet,fortuna")
	if w.Code != http.StatusOK || a.Books["sazkabet"] == nil || a.Books["sazkabet"].Latest != nil || len(a.Books["fortuna"].History) != 0 {
		t.Fatalf("code %d %+v", w.Code, a)
	}
}

func TestMatchStats_BadInput(t *testing.T) {
	rdb, _ := msRig(t)
	for _, c := range []struct{ id, books string }{
		{"football-live:abc", ""},
		{"football-live:abc", "a,b,c,d,e"},
		{"football-live:abc", "Bad Book"},
		{"no-colon", "fortuna"},
		{"football-live:../../x", "fortuna"},
	} {
		if w, _ := msGet(t, rdb, c.id, c.books); w.Code != http.StatusBadRequest {
			t.Fatalf("%q %q: code %d", c.id, c.books, w.Code)
		}
	}
}

func TestMatchStats_RedisDownIs503(t *testing.T) {
	rdb, mr := msRig(t)
	mr.Close()
	if w, _ := msGet(t, rdb, "football-live:abc", "fortuna"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code %d", w.Code)
	}
}

func TestMatchStats_NeedsASession(t *testing.T) {
	_, acc := newAuthServer(t, true)
	rdb, _ := msRig(t)
	srv := httptest.NewServer(newMatchStatsAPI(acc, rdb))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/me/matchstats/football-live:abc?books=fortuna")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("code %d", resp.StatusCode)
	}
}

func TestMatchStats_ClockTextFromClockTextField(t *testing.T) {
	rdb, _ := msRig(t)
	k := "matchstats:tl:football-live:ct1"
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "1", "kind": "score", "home": "0", "away": "0", "text": "Přestávka", "state_text": "Přestávka"})
	msAdd(t, rdb, k, map[string]any{"book": "fortuna", "ts": "1", "kind": "score", "home": "0", "away": "0", "text": "Přestávka", "state_text": "Přestávka", "clock_text": "45'"})
	_, a := msGet(t, rdb, "football-live:ct1", "tipsport,fortuna")
	if got := a.Books["tipsport"].Latest.ClockText; got != "" {
		t.Fatalf("no clock_text, text == state_text: %q", got)
	}
	if got := a.Books["fortuna"].Latest.ClockText; got != "45'" {
		t.Fatalf("clock_text: %q", got)
	}
}

func TestMatchStats_ScoreEntryClearsClockAndPeriodInHistory(t *testing.T) {
	rdb, _ := msRig(t)
	k := "matchstats:tl:football-live:ct2"
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "200", "kind": "score", "home": "0", "away": "0", "clock_s": "60", "clock_text": "1'"})
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "100", "kind": "period", "period": "2"})
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "300", "kind": "score", "home": "1", "away": "0"})
	_, a := msGet(t, rdb, "football-live:ct2", "tipsport")
	tp := a.Books["tipsport"]
	if tp.Latest.ClockS != nil || tp.Latest.ClockText != "" {
		t.Fatalf("score entry is a full snapshot: %+v", tp.Latest)
	}
	if len(tp.History) != 3 || tp.History[0].TS != 300 || tp.History[1].TS != 200 || tp.History[2].Kind != "period" {
		t.Fatalf("history newest ts first: %+v", tp.History)
	}
}

func TestMatchStats_ThroughMux(t *testing.T) {
	db, err := accounts.OpenDB(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := accounts.NewService(db, nil)
	reg := newConnRegistry()
	svc.SetConnections(reg)
	rdb, _ := msRig(t)
	cfg := Config{SnapshotCacheMs: 500, MaxClients: 10}
	srv := httptest.NewServer(newMux(NewHub(cfg), NewValueHub(cfg), nil, &wsGate{acc: svc, reg: reg, required: true, rdb: rdb}))
	t.Cleanup(srv.Close)
	token := newUser(t, svc, "u@example.com", accounts.RoleUser)

	code, body := request(t, srv, "GET", "/api/me/matchstats/football-live%3Aabc?books=fortuna", token, "", nil)
	var a matchStatsAnswer
	_ = json.Unmarshal([]byte(body), &a)
	if code != http.StatusOK || a.EventID != "football-live:abc" {
		t.Fatalf("code %d body %s", code, body)
	}
	if code, body := request(t, srv, "GET", "/api/me/extension-codes", token, "", nil); code != http.StatusOK {
		t.Fatalf("/api/me/extension-codes: %d %s", code, body)
	}
}

func TestMatchStats_TennisGameAndServerPassThrough(t *testing.T) {
	rdb, _ := msRig(t)
	k := "matchstats:tl:tennis-live:t1"
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "1000", "kind": "score", "home": "1", "away": "0", "periods": "6:4,2:1", "game": "30:15", "server": "home"})
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "2000", "kind": "stats", "game": "40:15", "server": "away"})
	msAdd(t, rdb, k, map[string]any{"book": "fortuna", "ts": "2100", "kind": "score", "home": "1", "away": "0"})

	w, a := msGet(t, rdb, "tennis-live:t1", "tipsport,fortuna")
	if w.Code != http.StatusOK {
		t.Fatalf("code %d body %s", w.Code, w.Body.String())
	}
	tp := a.Books["tipsport"]
	if tp.Latest.Game != "40:15" || tp.Latest.Server != "away" || *tp.Latest.Home != 1 || len(tp.Latest.Periods) != 2 {
		t.Fatalf("latest: %+v", tp.Latest)
	}
	if len(tp.History) != 1 || tp.History[0].Game == nil || *tp.History[0].Game != "30:15" || *tp.History[0].Server != "home" {
		t.Fatalf("history carries game/server of the score entry; the game-only entry has no line: %+v", tp.History)
	}
	fo := a.Books["fortuna"]
	if fo.Latest.Game != "" || fo.Latest.Server != "" || fo.History[0].Game != nil {
		t.Fatalf("an entry without the keys leaves them off: %+v", fo)
	}
}

func TestMatchStats_EmptyGameClearsAndBadServerIsIgnored(t *testing.T) {
	rdb, _ := msRig(t)
	k := "matchstats:tl:tennis-live:t2"
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "1000", "kind": "score", "home": "0", "away": "0", "game": "15:0", "server": "home"})
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "2000", "kind": "score", "home": "1", "away": "0", "game": "", "server": "banana"})
	_, a := msGet(t, rdb, "tennis-live:t2", "tipsport")
	l := a.Books["tipsport"].Latest
	if l.Game != "" || l.Server != "home" {
		t.Fatalf("empty game clears, a server other than home/away/empty keeps the old one: %+v", l)
	}
}

func TestMatchStats_GameOnlyEntryFoldsButHasNoHistoryLine(t *testing.T) {
	rdb, _ := msRig(t)
	k := "matchstats:tl:tennis-live:t3"
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "1000", "kind": "score", "home": "0", "away": "0", "yellow": "0:0"})
	for i := 0; i < 5; i++ {
		msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": fmt.Sprint(2000 + i), "kind": "stats", "game": "15:0", "server": "home", "yellow": "0:0"})
	}
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "3000", "kind": "stats", "yellow": "1:0"})
	_, a := msGet(t, rdb, "tennis-live:t3", "tipsport")
	b := a.Books["tipsport"]
	if len(b.History) != 2 || b.History[0].TS != 3000 {
		t.Fatalf("only the score and the count change are lines: %+v", b.History)
	}
	if b.Latest.Game != "15:0" || b.Latest.ChangedAt != 3000 {
		t.Fatalf("latest: %+v", b.Latest)
	}
}

func TestMatchStats_PeriodsOnlyClockEntryUpdatesLatestAndChangedAt(t *testing.T) {
	rdb, _ := msRig(t)
	k := "matchstats:tl:tennis-live:t4"
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "1000", "kind": "score", "home": "0", "away": "0", "periods": "2:1"})
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "2000", "kind": "clock", "periods": "2:1"}) // same: no change
	_, a := msGet(t, rdb, "tennis-live:t4", "tipsport")
	if a.Books["tipsport"].Latest.ChangedAt != 1000 {
		t.Fatalf("an unchanged clock sample is no change: %+v", a.Books["tipsport"].Latest)
	}
	msAdd(t, rdb, k, map[string]any{"book": "tipsport", "ts": "3000", "kind": "clock", "periods": "3:1"})
	_, a = msGet(t, rdb, "tennis-live:t4", "tipsport")
	b := a.Books["tipsport"]
	if len(b.Latest.Periods) != 1 || b.Latest.Periods[0].Home != 3 || b.Latest.ChangedAt != 3000 || len(b.History) != 1 {
		t.Fatalf("periods-only clock entry updates latest, no history line: %+v hist %+v", b.Latest, b.History)
	}
}

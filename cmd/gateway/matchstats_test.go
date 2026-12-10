package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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

package main

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func zi(v int) *int { return &v }

func TestValidClockZones(t *testing.T) {
	ok := map[string][]clockZone{"football": {{Period: 0, From: 85}, {Period: 1, From: 40}}, "ice-hockey": {{Period: 3, From: 58, To: zi(60)}}}
	if !validClockZones(ok) || !validClockZones(nil) || !validClockZones(map[string][]clockZone{"football": {}}) {
		t.Fatal("valid refused")
	}
	for name, z := range map[string]map[string][]clockZone{
		"sport":   {"Football": {{From: 1}}},
		"period":  {"football": {{Period: 10, From: 1}}},
		"neg":     {"football": {{Period: -1, From: 1}}},
		"from":    {"football": {{From: 201}}},
		"to<from": {"football": {{From: 40, To: zi(40)}}},
		"to>200":  {"football": {{From: 40, To: zi(201)}}},
		"many":    {"football": make([]clockZone, 11)},
	} {
		if validClockZones(z) {
			t.Errorf("%s: accepted", name)
		}
	}
	if n := normalizedClockZones(map[string][]clockZone{"football": {}, "ice-hockey": {{From: 1}}}); len(n) != 1 || n["ice-hockey"] == nil {
		t.Fatalf("normalized: %v", n)
	}
	if normalizedClockZones(nil) == nil {
		t.Fatal("nil map")
	}
}

func TestZoneCheck(t *testing.T) {
	const now = 1_000_000_000
	from85 := []clockZone{{Period: 0, From: 85}}
	ht := []clockZone{{Period: 1, From: 40}}
	tip := func(period int, clockS int64, ageMs int64) clockReading {
		return clockReading{Book: "tipsport", Period: period, ClockS: clockS, At: now - ageMs}
	}
	cases := []struct {
		name  string
		zones []clockZone
		rs    []clockReading
		want  string
		text  string
	}{
		{"no zones: never checked", nil, nil, zoneOut, ""},
		{"no reading: unknown", from85, nil, zoneUnknown, "No-bet zone · clock unknown"},
		{"stale reading: unknown", from85, []clockReading{tip(2, 86*60, 91_000)}, zoneUnknown, "No-bet zone · clock unknown"},
		{"before the zone", from85, []clockReading{tip(2, 80*60, 1_000)}, zoneOut, ""},
		{"in the zone", from85, []clockReading{tip(2, 86*60, 1_000)}, zoneIn, "No-bet zone · Tipsport 86′ · from 85′"},
		// 84:30 read 40 s ago: by now it may be 85:10
		{"run forward into the zone", from85, []clockReading{tip(2, 84*60+30, 40_000)}, zoneIn, "No-bet zone · Tipsport 85′ · from 85′"},
		{"any book in the zone is enough", from85, []clockReading{tip(2, 80*60, 1_000), {Book: "fortuna", Period: 2, ClockS: 85 * 60, At: now}}, zoneIn, "No-bet zone · Fortuna 85′ · from 85′"},
		{"period zone, right period", ht, []clockReading{tip(1, 46*60, 0)}, zoneIn, "No-bet zone · Tipsport 46′ · P1 from 40′"},
		{"period zone, other period", ht, []clockReading{tip(2, 46*60, 0)}, zoneOut, ""},
		{"period zone, reading without a period cannot decide", ht, []clockReading{{Book: "betano", ClockS: 20 * 60, At: now}}, zoneUnknown, "No-bet zone · clock unknown"},
		{"bounded zone passed", []clockZone{{From: 20, To: zi(25)}}, []clockReading{tip(1, 26*60, 0)}, zoneOut, ""},
		// read at 24:50 a minute ago: the clock may still be anywhere in [24:50, 25:50], which meets [20, 25)
		{"bounded zone: the interval's low end counts", []clockZone{{From: 20, To: zi(25)}}, []clockReading{tip(1, 24*60+50, 60_000)}, zoneIn, "No-bet zone · Tipsport 25′ · 20′–25′"},
		// Review 1d: a reading of an earlier period decides a later period's zone only while its clock cannot have
		// reached the zone; past that the period may have changed (overtime a minute after 60:00).
		{"later period's zone, clock may have reached it: unknown", []clockZone{{Period: 4, From: 60}}, []clockReading{tip(3, 59*60+50, 30_000)}, zoneUnknown, "No-bet zone · clock unknown"},
		{"later period's zone, end of the period: unknown", []clockZone{{Period: 4, From: 60}}, []clockReading{tip(3, 60*60, 0)}, zoneUnknown, "No-bet zone · clock unknown"},
		{"later period's zone, clock far from it", []clockZone{{Period: 4, From: 60}}, []clockReading{tip(3, 50*60, 30_000)}, zoneOut, ""},
		{"later period's zone decided by another book in that period", []clockZone{{Period: 4, From: 60}}, []clockReading{tip(3, 60*60, 0), {Book: "fortuna", Period: 4, ClockS: 60*60 + 30, At: now}}, zoneIn, "No-bet zone · Fortuna 60′ · P4 from 60′"},
		{"earlier period's zone is over", []clockZone{{Period: 1, From: 18}}, []clockReading{tip(2, 21*60, 0)}, zoneOut, ""},
		{"two zones, one undecided", []clockZone{{From: 85}, {Period: 1, From: 40}}, []clockReading{{Book: "betano", ClockS: 20 * 60, At: now}}, zoneUnknown, "No-bet zone · clock unknown"},
	}
	for _, c := range cases {
		got, text := zoneCheck(c.zones, c.rs, now)
		if got != c.want || text != c.text {
			t.Errorf("%s: %q %q, want %q %q", c.name, got, text, c.want, c.text)
		}
	}
}

func TestFoldClock(t *testing.T) {
	books := map[string]clockReading{}
	foldClock(books, map[string]any{"book": "tipsport", "clock_s": "5040", "clock_at": "100", "clock_dir": "up", "period": "2"})
	foldClock(books, map[string]any{"book": "betano", "clock_s": "33", "clock_at": "100", "clock_dir": "down"})  // count-down: never a reading
	foldClock(books, map[string]any{"book": "synottip", "clock_s": "1168"})                                      // written before clock_dir
	foldClock(books, map[string]any{"book": "tipsport", "clock_s": "4980", "clock_at": "90", "clock_dir": "up"}) // older: kept out
	foldClock(books, map[string]any{"book": "fortuna", "state": "break"})                                        // no clock
	if len(books) != 1 || books["tipsport"] != (clockReading{Book: "tipsport", Period: 2, ClockS: 5040, At: 100}) {
		t.Fatalf("%+v", books)
	}
}

func TestClockCache_ReadsIncrementallyAndForgets(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	now := time.UnixMilli(10_000_000)
	c := newClockCache(rdb, func() time.Time { return now })
	ctx := context.Background()
	key := "matchstats:tl:football-live:abc"
	add := func(vals ...any) {
		t.Helper()
		if err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: key, Values: vals}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	add("book", "tipsport", "kind", "clock", "period", "2", "clock_s", "5000", "clock_at", "9990000", "clock_dir", "up")
	if rs := c.Peek("football-live:abc", now.UnixMilli()); len(rs) != 0 {
		t.Fatalf("not read yet: %v", rs)
	}
	c.poll(ctx)
	if rs := c.Peek("football-live:abc", now.UnixMilli()); len(rs) != 1 || rs[0].ClockS != 5000 {
		t.Fatalf("first read: %v", rs)
	}
	add("book", "fortuna", "kind", "clock", "period", "2", "clock_s", "5040", "clock_at", "9995000", "clock_dir", "up")
	add("book", "tipsport", "kind", "clock", "period", "2", "clock_s", "5060", "clock_at", "9996000", "clock_dir", "up")
	c.poll(ctx)
	rs := c.Peek("football-live:abc", now.UnixMilli())
	if len(rs) != 2 || rs[0].Book != "fortuna" || rs[1].ClockS != 5060 {
		t.Fatalf("incremental: %v", rs)
	}
	now = now.Add(3 * time.Minute) // not asked about for over 2 min: forgotten
	c.poll(ctx)
	c.mu.Lock()
	n := len(c.events)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("kept %d events", n)
	}
	// Prefetch reads at once
	c.Prefetch(ctx, "football-live:abc")
	if rs := c.Peek("football-live:abc", now.UnixMilli()); len(rs) != 2 {
		t.Fatalf("prefetch: %v", rs)
	}
}

func TestReadingsWithAge(t *testing.T) {
	rs := readingsWithAge([]clockReading{{Book: "a", At: 1_000}, {Book: "b", At: 1_000 - clockFreshMs - 1}}, 1_000+clockFreshMs)
	if len(rs) != 1 || rs[0].Book != "a" || rs[0].AgeMs != clockFreshMs {
		t.Fatalf("%v", rs)
	}
}

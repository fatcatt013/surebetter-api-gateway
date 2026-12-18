package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

var (
	planPrematchArb = ArbOpportunity{EventID: "football:p1", Sport: "football", MarketType: "MATCH_WINNER"}
	planLiveArb     = ArbOpportunity{EventID: "football-live:l1", Sport: "football-live", MarketType: "MATCH_WINNER"}
)

const (
	prematchKey = "football:p1:MATCH_WINNER:0.00"
	liveKey     = "football-live:l1:MATCH_WINNER:0.00"
)

func opPaths(ops []PatchOp) []string {
	var out []string
	for _, op := range ops {
		out = append(out, op.Op+" "+op.Path)
	}
	return out
}

func TestOpsFor(t *testing.T) {
	ops := []PatchOp{
		{Op: "replace", Path: "/arb/p", cls: feedPrematch},
		{Op: "replace", Path: "/arb/l", cls: feedLive},
		{Op: "add", Path: "/a"},
		{Op: "replace", Path: "/arb/moved", cls: feedLive, drop: feedPrematch},
	}
	for f, want := range map[uint8][]string{
		feedPrematch: {"replace /arb/p", "add /a", "remove /arb/moved"},
		feedLive:     {"replace /arb/l", "add /a", "replace /arb/moved"},
		feedAll:      {"replace /arb/p", "replace /arb/l", "add /a", "replace /arb/moved"},
	} {
		if got := opPaths(opsFor(ops, f)); !slices.Equal(got, want) {
			t.Errorf("feed %d: %v, want %v", f, got, want)
		}
	}
}

// classClient registers a client of feed f on hub and returns its send channel.
func classClient(hub *Hub, f uint8) chan []byte {
	c := &Client{send: make(chan []byte, 8), feed: f}
	hub.Register(c)
	return c.send
}

func patchOf(t *testing.T, ch chan []byte) []string {
	t.Helper()
	select {
	case b := <-ch:
		var m WSMessage
		if err := json.Unmarshal(b, &m); err != nil || m.Type != "patch" {
			t.Fatalf("not a patch: %s", b)
		}
		return opPaths(m.Ops)
	case <-time.After(time.Second):
		return nil
	}
}

func TestHub_BroadcastPerFeedClass(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	pre, live, all := classClient(hub, feedPrematch), classClient(hub, feedLive), classClient(hub, feedAll)
	hub.BroadcastPatch([]PatchOp{hub.ApplyOpportunity(planPrematchArb), hub.ApplyOpportunity(planLiveArb)})
	if got := patchOf(t, pre); !slices.Equal(got, []string{"replace /arb/" + prematchKey}) {
		t.Errorf("prematch socket: %v", got)
	}
	if got := patchOf(t, live); !slices.Equal(got, []string{"replace /arb/" + liveKey}) {
		t.Errorf("live socket: %v", got)
	}
	if got := patchOf(t, all); len(got) != 2 {
		t.Errorf("both socket: %v", got)
	}
	// An explicit removal carries no sport: the stored item's class decides.
	op, ok := hub.RemoveOpportunity(ArbOpportunity{EventID: "football-live:l1", MarketType: "MATCH_WINNER", Removed: true})
	if !ok || op.cls != feedLive {
		t.Fatalf("remove op class %d (ok %v)", op.cls, ok)
	}
	hub.BroadcastPatch([]PatchOp{op})
	if got := patchOf(t, pre); got != nil {
		t.Errorf("prematch socket got the live removal: %v", got)
	}
	if got := patchOf(t, live); !slices.Equal(got, []string{"remove /arb/" + liveKey}) {
		t.Errorf("live socket: %v", got)
	}
}

func TestHub_ItemChangingClassLeavesTheOldClass(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	pre, live := classClient(hub, feedPrematch), classClient(hub, feedLive)
	hub.ApplyOpportunity(ArbOpportunity{EventID: "e", Sport: "football", MarketType: "M"})
	op := hub.ApplyOpportunity(ArbOpportunity{EventID: "e", Sport: "football-live", MarketType: "M"})
	hub.BroadcastPatch([]PatchOp{op})
	if got := patchOf(t, pre); !slices.Equal(got, []string{"remove /arb/e:M:0.00"}) {
		t.Errorf("prematch socket: %v", got)
	}
	if got := patchOf(t, live); !slices.Equal(got, []string{"replace /arb/e:M:0.00"}) {
		t.Errorf("live socket: %v", got)
	}
}

func TestHub_SnapshotForFiltersAndCachesPerClass(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 60_000})
	hub.ApplyOpportunity(planPrematchArb)
	hub.ApplyOpportunity(planLiveArb)
	keys := func(b []byte) []string { return snapKeys(t, b) }
	if got := keys(hub.SnapshotFor(feedPrematch)); !slices.Equal(got, []string{prematchKey}) {
		t.Errorf("prematch: %v", got)
	}
	if got := keys(hub.SnapshotFor(feedLive)); !slices.Equal(got, []string{liveKey}) {
		t.Errorf("live: %v", got)
	}
	if got := keys(hub.SnapshotFor(feedAll)); len(got) != 2 {
		t.Errorf("all: %v", got)
	}
	hub.RemoveOpportunity(planLiveArb)
	if got := keys(hub.SnapshotFor(feedLive)); len(got) != 0 {
		t.Errorf("live after the removal (cache dropped): %v", got)
	}
}

// snapKeys is the sorted keys of a snapshot object; a snapshot that is not a JSON object fails the test.
func snapKeys(t *testing.T, b []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("snapshot is not an object: %v: %s", err, b)
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestHub_FeedAllPayloadIsTheUnfilteredPatch(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	all := classClient(hub, feedAll)
	ops := []PatchOp{hub.ApplyOpportunity(planPrematchArb), hub.ApplyOpportunity(planLiveArb)}
	hub.BroadcastPatch(ops)
	want, err := json.Marshal(WSMessage{Type: "patch", Ops: ops})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-all:
		if !bytes.Equal(got, want) {
			t.Errorf("payload %s, want %s", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("no payload")
	}
}

func TestHub_FeedZeroGetsNothing(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 500})
	none, all := classClient(hub, 0), classClient(hub, feedAll)
	hub.BroadcastPatch([]PatchOp{hub.ApplyOpportunity(planPrematchArb)})
	if got := patchOf(t, all); len(got) != 1 {
		t.Errorf("feedAll socket: %v", got)
	}
	if got := patchOf(t, none); got != nil {
		t.Errorf("feed-0 socket got %v", got)
	}
	if got := string(hub.SnapshotFor(0)); got != "{}" {
		t.Errorf("feed-0 snapshot %s", got)
	}
}

func TestHub_ClassChangeLeavesThePrematchSnapshot(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 60_000})
	hub.ApplyOpportunity(ArbOpportunity{EventID: "e", Sport: "football", MarketType: "M"})
	if got := snapKeys(t, hub.SnapshotFor(feedPrematch)); !slices.Equal(got, []string{"e:M:0.00"}) {
		t.Fatalf("prematch before: %v", got)
	}
	hub.ApplyOpportunity(ArbOpportunity{EventID: "e", Sport: "football-live", MarketType: "M"})
	if got := snapKeys(t, hub.SnapshotFor(feedPrematch)); len(got) != 0 {
		t.Errorf("prematch after the class change: %v", got)
	}
	if got := snapKeys(t, hub.SnapshotFor(feedLive)); !slices.Equal(got, []string{"e:M:0.00"}) {
		t.Errorf("live after the class change: %v", got)
	}
}

func TestHub_EvictionTagsTheClassAndDropsClassSnapshots(t *testing.T) {
	hub := NewHub(Config{SnapshotCacheMs: 60_000})
	pre := classClient(hub, feedPrematch)
	hub.ApplyOpportunity(planPrematchArb)
	hub.ApplyOpportunity(planLiveArb)
	hub.SnapshotFor(feedPrematch) // cache both class snapshots
	hub.SnapshotFor(feedLive)
	time.Sleep(5 * time.Millisecond)
	ops := hub.evictStale(0, time.Hour) // prematch is stale, live is not
	if len(ops) != 1 || ops[0].cls != feedPrematch || ops[0].Path != "/arb/"+prematchKey {
		t.Fatalf("eviction ops: %+v", ops)
	}
	if got := snapKeys(t, hub.SnapshotFor(feedPrematch)); len(got) != 0 {
		t.Errorf("prematch snapshot after the eviction: %v", got)
	}
	if got := snapKeys(t, hub.SnapshotFor(feedLive)); !slices.Equal(got, []string{liveKey}) {
		t.Errorf("live snapshot after the eviction: %v", got)
	}
	hub.BroadcastPatch(ops)
	if got := patchOf(t, pre); !slices.Equal(got, []string{"remove /arb/" + prematchKey}) {
		t.Errorf("prematch socket: %v", got)
	}
}

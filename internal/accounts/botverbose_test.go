package accounts

import (
	"slices"
	"strings"
	"testing"
)

// Verbose lines (contract 2026-12-05-bot-verbose-log-contract.md §2) are stored with their flag, left out of every
// query unless the filter asks for them, and pruned on their own (48 h) without touching ordinary lines.
func TestBotLogs_Verbose(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	home, _ := s.CreateCode(user.UserID, "Home PC", KindBot)
	if err := s.AddBotLogs(user.UserID, home.ID, []BotLogLine{
		{TS: 1000, Level: "info", Msg: "ordinary old"},                                                          // id 1
		{TS: 1500, Level: "warn", Step: "snapshot", Msg: "verbose old", Verbose: true},                          // id 2
		{TS: 3000, Level: "info", Msg: "ordinary new"},                                                          // id 3
		{TS: 3500, Level: "error", Step: "human", Msg: "verbose new", Verbose: true},                            // id 4
		{TS: 4000, Level: "info", Step: "snapshot", Msg: "verbose newest", Verbose: true, Detail: `{"cpu":12}`}, // id 5
	}); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		f    BotLogFilter
		want []int64
	}{
		"default leaves verbose out":    {BotLogFilter{}, []int64{3, 1}},
		"problems without verbose":      {BotLogFilter{Problems: true}, []int64{}},
		"verbose included":              {BotLogFilter{Verbose: true}, []int64{5, 4, 3, 2, 1}},
		"verbose problems":              {BotLogFilter{Verbose: true, Problems: true}, []int64{4, 2}},
		"verbose with a step":           {BotLogFilter{Verbose: true, Step: "snapshot"}, []int64{5, 2}},
		"step without verbose is empty": {BotLogFilter{Step: "snapshot"}, []int64{}},
	}
	for name, c := range cases {
		got, err := s.QueryBotLogs(user.UserID, c.f)
		if err != nil || !slices.Equal(logIDs(got), c.want) {
			t.Errorf("%s: %v %v, want %v", name, logIDs(got), err, c.want)
		}
	}
	all, _ := s.QueryBotLogs(user.UserID, BotLogFilter{Verbose: true})
	if !all[0].Verbose || all[2].Verbose || string(all[0].Detail) != `{"cpu":12}` {
		t.Fatalf("flags: %+v", all)
	}

	// The verbose prune deletes only verbose lines before the cutoff.
	n, err := s.PruneVerboseBotLogs(3600)
	if err != nil || n != 2 {
		t.Fatalf("verbose prune: %d %v, want 2", n, err)
	}
	if got, _ := s.QueryBotLogs(user.UserID, BotLogFilter{Verbose: true}); !slices.Equal(logIDs(got), []int64{5, 3, 1}) {
		t.Fatalf("after the verbose prune: %v", logIDs(got))
	}
}

// The verbose prune reads the partial index of verbose lines, not every line before the cutoff.
func TestBotLogs_VerbosePruneUsesThePartialIndex(t *testing.T) {
	s, _, _ := newTestService(t)
	plan := queryPlan(t, s, `SELECT id FROM bot_logs WHERE verbose = 1 AND ts < ? LIMIT ?`, []any{1, 10})
	if !strings.Contains(plan, "bot_logs_verbose_ts") {
		t.Fatalf("plan %q does not use bot_logs_verbose_ts", plan)
	}
}

func TestBotLogs_VerbosePruneInBatches(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	home, _ := s.CreateCode(user.UserID, "Home PC", KindBot)
	lines := []BotLogLine{}
	for ts := int64(1); ts <= 7; ts++ {
		lines = append(lines, BotLogLine{TS: ts * 1000, Level: "info", Msg: "x", Verbose: true})
	}
	if err := s.AddBotLogs(user.UserID, home.ID, lines); err != nil {
		t.Fatal(err)
	}
	defer func(n int) { pruneBatch = n }(pruneBatch)
	pruneBatch = 2
	if n, err := s.PruneVerboseBotLogs(6000); err != nil || n != 5 {
		t.Fatalf("prune: %d %v, want 5 across batches", n, err)
	}
}

// An agent's verbose_until is stored, listed with the agent and read back for every agent still on (or in its grace).
func TestBotAgents_Verbose(t *testing.T) {
	s, _, _ := newTestService(t)
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	other, _ := mustUser(t, s, "other@example.com", RoleUser)
	home, _ := s.CreateCode(user.UserID, "Home PC", KindBot)
	never, _ := s.CreateCode(user.UserID, "Never connected", KindBot)
	vps, _ := s.CreateCode(other.UserID, "VPS", KindBot)
	for _, a := range []struct{ user, code int64 }{{user.UserID, home.ID}, {other.UserID, vps.ID}} {
		if err := s.TouchBotAgent(a.user, a.code); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := s.SetBotAgentVerbose(user.UserID, home.ID, 5000); err != nil || !found {
		t.Fatalf("set: %v %v", found, err)
	}
	if found, err := s.SetBotAgentVerbose(user.UserID, never.ID, 5000); err != nil || found {
		t.Fatalf("a code without an agent row: %v %v, want not found", found, err)
	}
	if found, err := s.SetBotAgentVerbose(user.UserID, vps.ID, 5000); err != nil || found {
		t.Fatalf("another user's agent: %v %v, want not found", found, err)
	}
	if found, err := s.SetBotAgentVerbose(other.UserID, vps.ID, 2000); err != nil || !found {
		t.Fatalf("set other: %v %v", found, err)
	}
	rows, err := s.ListBotAgents(user.UserID)
	if err != nil || len(rows) != 1 || rows[0].VerboseUntil != 5000 {
		t.Fatalf("list: %+v %v", rows, err)
	}
	on, err := s.VerboseBotAgents(2000)
	if err != nil || len(on) != 1 || on[0] != (VerboseAgent{UserID: user.UserID, CodeID: home.ID, Until: 5000}) {
		t.Fatalf("verbose agents after 2000: %+v %v", on, err)
	}
	if on, _ := s.VerboseBotAgents(1999); len(on) != 2 {
		t.Fatalf("verbose agents after 1999: %+v", on)
	}
}

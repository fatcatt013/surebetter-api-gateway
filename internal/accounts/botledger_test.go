package accounts

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func TestBotLedger_Migration(t *testing.T) {
	s, _, _ := newTestService(t)
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("user_version %d (%v), want %d", v, err, len(migrations))
	}
	for _, name := range []string{"bot_balances", "bot_accounts", "bot_ledger_legs"} {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s: %d %v", name, n, err)
		}
	}
}

// Every read is a row; the first one of an account is its point 0, never changed afterwards.
func TestBotBalance_InsertAndPointZero(t *testing.T) {
	s, _, _ := newTestService(t)
	u, _ := mustUser(t, s, "u@example.com", RoleUser)
	other, _ := mustUser(t, s, "o@example.com", RoleUser)
	rows := []BotBalanceRow{
		{UserID: u.UserID, CodeID: 1, WindowID: "tipsport-1", Bookmaker: "tipsport", Amount: 5000, At: 1000},
		{UserID: u.UserID, CodeID: 1, WindowID: "tipsport-1", Bookmaker: "tipsport", Amount: 4800.5, At: 2000},
		{UserID: u.UserID, CodeID: 1, WindowID: "betano-1", Bookmaker: "betano", Amount: 300, At: 1500},
		{UserID: u.UserID, CodeID: 2, WindowID: "tipsport-1", Bookmaker: "tipsport", Amount: 10, At: 1700},
		{UserID: other.UserID, CodeID: 3, WindowID: "fortuna-1", Bookmaker: "fortuna", Amount: 1, At: 1},
	}
	for _, r := range rows {
		if err := s.InsertBotBalance(r); err != nil {
			t.Fatal(err)
		}
	}
	acc, err := s.BotAccounts(u.UserID)
	if err != nil || len(acc) != 3 {
		t.Fatalf("accounts: %+v %v", acc, err)
	}
	want := BotAccountRow{UserID: u.UserID, CodeID: 1, WindowID: "tipsport-1", Bookmaker: "tipsport", StartAmount: 5000, StartAt: 1000}
	if acc[1] != want { // by code, window
		t.Fatalf("point 0 %+v, want %+v", acc[1], want)
	}
	latest, err := s.LatestBotBalances(u.UserID, 1)
	if err != nil || len(latest) != 2 || latest[0].WindowID != "betano-1" || latest[1].Amount != 4800.5 || latest[1].At != 2000 {
		t.Fatalf("latest of code 1: %+v %v", latest, err)
	}
	if all, err := s.LatestBotBalances(u.UserID, 0); err != nil || len(all) != 3 {
		t.Fatalf("latest of every code: %+v %v", all, err)
	}
	hist, err := s.BotBalances(u.UserID)
	if err != nil || len(hist) != 4 || hist[0].At != 1000 || hist[3].At != 2000 {
		t.Fatalf("history: %+v %v", hist, err)
	}
}

func ledgerLeg(user int64, order string, leg int) BotLedgerLeg {
	line := 2.5
	return BotLedgerLeg{OrderID: order, Leg: leg, UserID: user, CodeID: 1, WindowID: "tipsport-1", Bookmaker: "tipsport", Source: "auto",
		Match: "A – B", Market: "Total 2.5", MarketType: "TOTAL_GOALS", Line: &line, Label: "Over 2.5", Odds: 2.1, Stake: 100,
		PlacedAt: 5000, Result: "open", UpdatedAt: 5000}
}

func TestBotLedger_InsertIgnoreAndResult(t *testing.T) {
	s, _, _ := newTestService(t)
	u, _ := mustUser(t, s, "u@example.com", RoleUser)
	other, _ := mustUser(t, s, "o@example.com", RoleUser)
	first := ledgerLeg(u.UserID, "o1", 0)
	second := ledgerLeg(u.UserID, "o1", 1)
	second.Bookmaker, second.WindowID, second.Line, second.Voidable = "betano", "betano-1", nil, true
	if err := s.InsertBotLedgerLegs([]BotLedgerLeg{first, second}); err != nil {
		t.Fatal(err)
	}
	again := first
	again.Stake = 999
	if err := s.InsertBotLedgerLegs([]BotLedgerLeg{again}); err != nil {
		t.Fatal(err)
	}
	legs, err := s.BotLedgerLegs(u.UserID)
	if err != nil || len(legs) != 2 || legs[0].Stake != 100 || *legs[0].Line != 2.5 || legs[1].Line != nil || !legs[1].Voidable ||
		legs[0].Payout != nil || legs[0].SettledAt != nil || legs[0].ResultSource != "" || legs[0].TicketID != "" {
		t.Fatalf("legs: %+v %v", legs, err)
	}
	payout, at := 210.0, int64(9000)
	if ok, err := s.SetBotLedgerResult(other.UserID, "o1", 0, "won", &payout, &at, "manual", 9100); ok || err != nil {
		t.Fatalf("other user's leg: %v %v", ok, err)
	}
	if ok, err := s.SetBotLedgerResult(u.UserID, "o1", 0, "won", &payout, &at, "manual", 9100); !ok || err != nil {
		t.Fatalf("set: %v %v", ok, err)
	}
	legs, _ = s.BotLedgerLegs(u.UserID)
	if l := legs[0]; l.Result != "won" || *l.Payout != 210 || *l.SettledAt != 9000 || l.ResultSource != "manual" || l.UpdatedAt != 9100 {
		t.Fatalf("after set: %+v", l)
	}
	if ok, err := s.SetBotLedgerResult(u.UserID, "o1", 0, "open", nil, nil, "", 9200); !ok || err != nil {
		t.Fatalf("reset: %v %v", ok, err)
	}
	legs, _ = s.BotLedgerLegs(u.UserID)
	if l := legs[0]; l.Result != "open" || l.Payout != nil || l.SettledAt != nil || l.ResultSource != "" || l.UpdatedAt != 9200 {
		t.Fatalf("after reset: %+v", l)
	}
	if ok, _ := s.SetBotLedgerResult(u.UserID, "o1", 5, "won", &payout, &at, "manual", 1); ok {
		t.Fatal("unknown leg updated")
	}
}

// The orders the ledger reads: non-dry with a ledger row, ended outcome_unknown, or whose last flow is stuck.
func TestBotLedger_OrdersAndBackfillSource(t *testing.T) {
	s, _, _ := newTestService(t)
	u, _ := mustUser(t, s, "u@example.com", RoleUser)
	ins := func(id, state string, dry bool, legs, flow string) {
		t.Helper()
		if err := s.InsertBotOrder(BotOrderRow{ID: id, UserID: u.UserID, ArbKey: "k", State: state, DryRun: dry, InfoJSON: `{}`,
			LegsJSON: legs, FlowJSON: flow, CreatedAt: 1, OddsDrop: "strict"}); err != nil {
			t.Fatal(err)
		}
	}
	placed := `[{"bookmaker":"tipsport","placed":true},{"bookmaker":"betano","placed":false}]`
	ins("a-ledger", "placed", false, placed, "")
	ins("b-unknown", "outcome_unknown", false, `[]`, "")
	ins("c-stuck", "stopped", false, `[]`, `{"rule":"r","playbook":"p","phase":1,"stuck":{"at":1}}`)
	ins("d-dry", "outcome_unknown", true, placed, "")
	ins("e-plain", "stopped", false, `[{"bookmaker":"tipsport","placed":false}]`, `{"rule":"r","playbook":"p","phase":1,"stuck":null}`)
	if err := s.InsertBotLedgerLegs([]BotLedgerLeg{ledgerLeg(u.UserID, "a-ledger", 0)}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.BotLedgerOrders(u.UserID)
	if err != nil || len(rows) != 3 || rows[0].ID != "a-ledger" || rows[1].ID != "b-unknown" || rows[2].ID != "c-stuck" {
		t.Fatalf("ledger orders: %v %v", botOrderIDs(rows), err)
	}
	rows, err = s.BotOrdersWithPlacedLegs()
	if err != nil || len(rows) != 1 || rows[0].ID != "a-ledger" {
		t.Fatalf("with placed legs: %v %v", botOrderIDs(rows), err)
	}
}

// Migration 21 on a version-20 database: the bot_bankroll_periods table and its index; the bankroll rows are untouched.
func TestMigrate_21BankrollPeriods(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	steps := append(append([]string{}, migrations[:20]...), `PRAGMA user_version = 20`,
		`INSERT INTO users (id, email, password_hash, role, created_at) VALUES (1, 'u@example.com', 'x', 'user', 0)`,
		`INSERT INTO bot_balances (user_id, code_id, window_id, bookmaker, amount, at) VALUES (1, 7, 'tipsport-1', 'tipsport', 5000, 10)`,
		`INSERT INTO bot_accounts (user_id, code_id, window_id, bookmaker, start_amount, start_at) VALUES (1, 7, 'tipsport-1', 'tipsport', 5000, 10)`)
	for _, q := range steps {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
	}
	db.Close()
	db, err = OpenDB(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer db.Close()
	var version, n int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version < 21 || version != len(migrations) {
		t.Fatalf("user_version = %d (err %v), want ≥ 21 = %d", version, err, len(migrations))
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'bot_bankroll_periods_user'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("index: %d (err %v)", n, err)
	}
	if _, err := db.Exec(`INSERT INTO bot_bankroll_periods (user_id, start_at, created_at) VALUES (1, NULL, 5), (1, 20, 6)`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM bot_balances) + (SELECT COUNT(*) FROM bot_accounts)`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("bankroll rows: %d (err %v)", n, err)
	}
}

// The period: none until set; the latest change counts (a clear is a change to all time); the history is kept; per
// user. The first balance read's time.
func TestBotBankrollPeriod(t *testing.T) {
	s, _, _ := newTestService(t)
	u, _ := mustUser(t, s, "u@example.com", RoleUser)
	other, _ := mustUser(t, s, "o@example.com", RoleUser)
	if p, err := s.BotBankrollPeriod(u.UserID); p != nil || err != nil {
		t.Fatalf("never set: %v %v", p, err)
	}
	if _, ok, err := s.FirstBotBalanceAt(u.UserID); ok || err != nil {
		t.Fatalf("first balance without rows: %v %v", ok, err)
	}
	for _, r := range []BotBalanceRow{
		{UserID: u.UserID, CodeID: 1, WindowID: "tipsport-1", Bookmaker: "tipsport", Amount: 5000, At: 2000},
		{UserID: u.UserID, CodeID: 2, WindowID: "betano-1", Bookmaker: "betano", Amount: 300, At: 1500},
		{UserID: other.UserID, CodeID: 3, WindowID: "betano-1", Bookmaker: "betano", Amount: 1, At: 100},
	} {
		if err := s.InsertBotBalance(r); err != nil {
			t.Fatal(err)
		}
	}
	if at, ok, err := s.FirstBotBalanceAt(u.UserID); at != 1500 || !ok || err != nil {
		t.Fatalf("first balance: %d %v %v", at, ok, err)
	}
	start := int64(1800)
	steps := []struct {
		start *int64
		at    int64
		want  *int64
	}{{&start, 10, &start}, {nil, 11, nil}, {ptr(int64(1900)), 12, ptr(int64(1900))}, {ptr(int64(1600)), 12, ptr(int64(1600))}}
	for i, st := range steps {
		if err := s.SetBotBankrollPeriod(u.UserID, st.start, st.at); err != nil {
			t.Fatal(err)
		}
		got, err := s.BotBankrollPeriod(u.UserID)
		if err != nil || (got == nil) != (st.want == nil) || (got != nil && *got != *st.want) {
			t.Fatalf("step %d: %v %v, want %v", i, got, err, st.want)
		}
	}
	if p, _ := s.BotBankrollPeriod(other.UserID); p != nil {
		t.Fatalf("other user: %v", *p)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM bot_bankroll_periods WHERE user_id = ?`, u.UserID).Scan(&n); err != nil || n != 4 {
		t.Fatalf("history: %d %v", n, err)
	}
}

// A lone pressed leg (protocol 17): proven nothing placed stops and checks the order and makes every leg not_placed
// (a manual leg kept); found, the order stays outcome_unknown, the found leg open at its ticket's odds and the
// never-pressed leg not_placed. Neither writes an order that is no longer outcome_unknown or already checked.
func TestBotLedger_LateAlone(t *testing.T) {
	s, _, _ := newTestService(t)
	u, _ := mustUser(t, s, "u@example.com", RoleUser)
	ins := func(id string) {
		t.Helper()
		if err := s.InsertBotOrder(BotOrderRow{ID: id, UserID: u.UserID, ArbKey: "k" + id, State: "outcome_unknown", InfoJSON: `{}`, Stake: 600,
			LegsJSON: `[{"bookmaker":"fortuna","placed":true},{"bookmaker":"tipsport","placed":false}]`, CreatedAt: 1, OddsDrop: "strict"}); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertBotLedgerLegs([]BotLedgerLeg{ledgerLeg(u.UserID, id, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	byLeg := func(id string) map[int]BotLedgerLeg {
		legs, _ := s.BotLedgerLegs(u.UserID)
		out := map[int]BotLedgerLeg{}
		for _, l := range legs {
			if l.OrderID == id {
				out[l.Leg] = l
			}
		}
		return out
	}

	ins("nothing")
	if _, err := s.SetBotLedgerResult(u.UserID, "nothing", 0, "lost", nil, nil, "manual", 6000); err != nil {
		t.Fatal(err)
	}
	none := []BotLedgerLeg{ledgerLeg(u.UserID, "nothing", 0), ledgerLeg(u.UserID, "nothing", 1)}
	if ok, err := s.EndBotOrderNothingPlacedLate(u.UserID, "nothing", "Not placed late · x", `[]`, 7000, none); !ok || err != nil {
		t.Fatalf("nothing placed: %v %v", ok, err)
	}
	row, _, _ := s.BotOrderByID(u.UserID, "nothing")
	if row.State != "stopped" || row.CheckedAt != 7000 || row.Stake != 0 || row.Reason != "Not placed late · x" {
		t.Fatalf("order: %+v", row)
	}
	if l := byLeg("nothing"); l[0].Result != "lost" || l[0].ResultSource != "manual" || l[1].Result != "not_placed" || l[1].ResultSource != "bot" ||
		l[1].SettledAt == nil || *l[1].SettledAt != 7000 {
		t.Fatalf("legs: %+v", l)
	}
	if ok, _ := s.EndBotOrderNothingPlacedLate(u.UserID, "nothing", "again", `[]`, 8000, none); ok {
		t.Fatal("written twice")
	}

	ins("alone")
	found := ledgerLeg(u.UserID, "alone", 0)
	found.Odds, found.TicketID = 2.2, "T-9"
	if ok, err := s.ConfirmBotOrderLateAlone(u.UserID, "alone", "Confirmed late · y", `[]`, 7000, []BotLedgerLeg{found},
		[]BotLedgerLeg{ledgerLeg(u.UserID, "alone", 1)}); !ok || err != nil {
		t.Fatalf("alone: %v %v", ok, err)
	}
	row, _, _ = s.BotOrderByID(u.UserID, "alone")
	if row.State != "outcome_unknown" || row.CheckedAt != 0 || row.Stake != 600 || row.Reason != "Confirmed late · y" {
		t.Fatalf("order: %+v", row)
	}
	if l := byLeg("alone"); l[0].Result != "open" || l[0].Odds != 2.2 || l[0].TicketID != "T-9" || l[1].Result != "not_placed" || l[1].ResultSource != "bot" {
		t.Fatalf("legs: %+v", l)
	}
	if _, err := s.MarkBotOrderChecked(u.UserID, "alone", 7500); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.ConfirmBotOrderLateAlone(u.UserID, "alone", "z", `[]`, 8000, nil, nil); ok {
		t.Fatal("a checked order written")
	}
}

package accounts

import "testing"

func TestMigration24_ScoreColumnsAndLiveArbLog(t *testing.T) {
	s, _, _ := newTestService(t)
	r := sentRow(60, 1000)
	if _, err := s.InsertTelegramSent(r); err != nil {
		t.Fatal(err)
	}
	r2 := sentRow(61, 1000)
	r2.ScoreJSON = `{"at":1}`
	if _, err := s.InsertTelegramSent(r2); err != nil {
		t.Fatal(err)
	}
	var nulls, withScore int
	if err := s.db.QueryRow(`SELECT SUM(score_json IS NULL), SUM(score_json = '{"at":1}') FROM telegram_sent_arbs`).Scan(&nulls, &withScore); err != nil || nulls != 1 || withScore != 1 {
		t.Fatalf("score_json nulls %d, set %d, err %v", nulls, withScore, err)
	}
	user, _ := mustUser(t, s, "user@example.com", RoleUser)
	if err := s.InsertBotOrder(BotOrderRow{ID: "o1", UserID: user.UserID, ArbKey: "k", State: "waiting", ScoreJSON: `{"at":2}`}); err != nil {
		t.Fatal(err)
	}
	var js string
	if err := s.db.QueryRow(`SELECT score_json FROM bot_orders WHERE id = 'o1'`).Scan(&js); err != nil || js != `{"at":2}` {
		t.Fatalf("order score_json %q, err %v", js, err)
	}
}

func TestLiveArbLog_InsertUpdateCloseAndPrune(t *testing.T) {
	s, _, _ := newTestService(t)
	id, err := s.InsertLiveArb(LiveArbRow{ArbKey: "e:M:0", EventID: "e", Sport: "football", MarketType: "M", FirstSeen: 100, LastSeen: 100,
		FirstProfit: 1.5, MaxProfit: 1.5, FirstJSON: "{}", LastJSON: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateLiveArb(LiveArbRow{ID: id, LastSeen: 200, MaxProfit: 2, LastJSON: `{"a":1}`, DisagreeMs: 50, Updates: 3}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CloseOpenLiveArbs(); err != nil || n != 1 {
		t.Fatalf("closed %d, err %v", n, err)
	}
	var ended int64
	var reason string
	var maxP float64
	var dis, upd int64
	if err := s.db.QueryRow(`SELECT ended_at, end_reason, max_profit, disagree_ms, updates FROM live_arb_log WHERE id = ?`, id).Scan(&ended, &reason, &maxP, &dis, &upd); err != nil ||
		ended != 200 || reason != "restart" || maxP != 2 || dis != 50 || upd != 3 {
		t.Fatalf("row %d %q %v %d %d, err %v", ended, reason, maxP, dis, upd, err)
	}
	if n, err := s.PruneLiveArbLog(101); err != nil || n != 1 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
}

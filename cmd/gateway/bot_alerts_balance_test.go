package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// balWin is an idle protocol-7 window of book n with balance amount (amount < 0: a null balance).
func balWin(book string, n int, amount float64) botWindow {
	w := alertWin(book, n, "idle", "bot", "")
	if amount < 0 {
		w.Balance = &botBalance{Null: true}
	} else {
		w.Balance = &botBalance{Amount: amount, At: 1}
	}
	return w
}

// status7 posts a protocol-7 status with windows.
func (r *alertRig) status7(windows ...botWindow) {
	r.t.Helper()
	if !r.b.setStatus(r.uid, r.code.ID, statusOf(botStatusIn{Proto: 7, Windows: windows})) {
		r.t.Fatal("status: no bot socket")
	}
}

// limits saves the balance part (switches app, tg and limits) as PUT /api/me/bot/alert-settings does.
func (r *alertRig) limits(app, tg bool, limits map[string]int64) {
	r.t.Helper()
	st := defaultAlertSettings()
	st.Balance = balanceAlerts{alertChannels{App: app, Telegram: tg}, limits}
	if err := r.svc.SaveBotAlertSettings(r.uid, mustJSON(st)); err != nil {
		r.t.Fatal(err)
	}
	r.b.alertSettingsSaved(r.uid, st)
}

func TestBotAlerts_BalanceDropRaisesOnceThenRecoveryResolves(t *testing.T) {
	r := newAlertRig(t)
	r.link()
	r.attach()
	r.limits(true, true, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 20000), balWin("tipsport", 1, 100)) // tipsport has no limit
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("above the limit: %+v", got)
	}
	// Crossing below.
	r.status7(balWin("betano", 1, 13207.9), balWin("tipsport", 1, 100))
	got := r.alerts()
	if len(got) != 1 || got[0].Kind != alertBalance || got[0].Severity != severityProblem || got[0].AgentID != r.code.ID ||
		got[0].WindowID != "betano-1" || got[0].OrderID != "" || got[0].Title != "Not enough money at Betano (13 207 Kč)" ||
		got[0].Detail != "Betano 1 (Home PC) · limit 15 000 Kč" {
		t.Fatalf("alert: %+v", got)
	}
	raised := got[0]
	jobs := r.out.take()
	if len(jobs) != 1 || !strings.HasPrefix(jobs[0].Text, "🔴 Not enough money at Betano (13 207 Kč) · Betano 1 (Home PC) · limit 15 000 Kč · ") ||
		!strings.HasSuffix(jobs[0].Text, "\nhttps://sb.example/app/bots/fleet?agent="+strconv.FormatInt(r.code.ID, 10)+"&window=betano-1") {
		t.Fatalf("telegram: %+v", jobs)
	}
	if rows := r.rows(); len(rows) != 1 || rows[0].Kind != alertBalance {
		t.Fatalf("rows: %+v", rows)
	}
	// Staying below (lower still): nothing more.
	r.status7(balWin("betano", 1, 9000), balWin("tipsport", 1, 100))
	r.status7(balWin("betano", 1, 9000), balWin("tipsport", 1, 100))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("still below: %+v", got)
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("telegram while below: %+v", jobs)
	}
	// Recovery: exactly the limit resolves (in the app, not on Telegram).
	r.status7(balWin("betano", 1, 15000), balWin("tipsport", 1, 100))
	got = r.alerts()
	if len(got) != 1 || got[0].ID != raised.ID || got[0].ResolvedAt == 0 {
		t.Fatalf("recovery: %+v", got)
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("telegram on recovery: %+v", jobs)
	}
	// A new drop raises a new one at once.
	r.status7(balWin("betano", 1, 14999.99), balWin("tipsport", 1, 100))
	got = r.alerts()
	if len(got) != 1 || got[0].ID == raised.ID || got[0].ResolvedAt != 0 || got[0].Title != "Not enough money at Betano (14 999 Kč)" {
		t.Fatalf("new drop: %+v", got)
	}
	if jobs := r.out.take(); len(jobs) != 1 {
		t.Fatalf("telegram on the new drop: %+v", jobs)
	}
}

func TestBotAlerts_BalanceNoReadChangesNothing(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	r.limits(true, true, map[string]int64{"betano": 15000})
	// A null balance (logged out) and an older agent (protocol 2: no balance) raise nothing.
	r.status7(balWin("betano", 1, -1))
	old := balWin("betano", 1, 100)
	r.status(old) // protocol 2: the balance is dropped
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("no read: %+v", got)
	}
	// Below, then logged out (null), then an older agent's status: the alert stays open, nothing new.
	r.status7(balWin("betano", 1, 100))
	if got := r.alerts(); len(got) != 1 {
		t.Fatalf("drop: %+v", got)
	}
	r.status7(balWin("betano", 1, -1))
	r.status(alertWin("betano", 1, "idle", "bot", ""))
	r.status7(balWin("betano", 1, 50))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("no read resolved or re-raised: %+v", got)
	}
	if rows := r.rows(); len(rows) != 1 || rows[0].ResolvedAt != 0 {
		t.Fatalf("rows: %+v", rows)
	}
}

func TestBotAlerts_BalanceLimitChangeAppliesToTheLatestReads(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	r.status7(balWin("betano", 1, 13000), balWin("tipsport", 1, 4000), balWin("tipsport", 2, 6000))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("no limits: %+v", got)
	}
	// A new limit above the read raises at once; the other book's windows are untouched.
	r.limits(true, true, map[string]int64{"betano": 15000})
	got := r.alerts()
	if len(got) != 1 || got[0].WindowID != "betano-1" || got[0].Detail != "Betano 1 (Home PC) · limit 15 000 Kč" {
		t.Fatalf("limit set: %+v", got)
	}
	// Tipsport 5 000: only tipsport-1 is below. Betano unchanged: nothing new for it.
	r.limits(true, true, map[string]int64{"betano": 15000, "tipsport": 5000})
	got = r.alerts()
	if len(got) != 1 || got[0].WindowID != "tipsport-1" || got[0].Title != "Not enough money at Tipsport (4 000 Kč)" {
		t.Fatalf("tipsport limit: %+v", got)
	}
	// Betano lowered under the read resolves it; tipsport raised over tipsport-2's read raises it.
	r.limits(true, true, map[string]int64{"betano": 12000, "tipsport": 7000})
	got = r.alerts()
	if len(got) != 2 || got[0].WindowID != "betano-1" || got[0].ResolvedAt == 0 || got[1].WindowID != "tipsport-2" || got[1].ResolvedAt != 0 {
		t.Fatalf("limits changed: %+v", got)
	}
	// Cleared: every open balance alert resolves.
	r.limits(true, true, map[string]int64{})
	got = r.alerts()
	if len(got) != 2 || got[0].ResolvedAt == 0 || got[1].ResolvedAt == 0 {
		t.Fatalf("cleared: %+v", got)
	}
	for _, row := range r.rows() {
		if row.ResolvedAt == 0 {
			t.Fatalf("open row after clearing: %+v", row)
		}
	}
}

func TestBotAlerts_BalanceWindowRemovedResolves(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	r.limits(true, true, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 100), balWin("betano", 2, 100))
	if got := r.alerts(); len(got) != 2 {
		t.Fatalf("drops: %+v", got)
	}
	r.status7(balWin("betano", 2, 100)) // betano-1 removed
	got := r.alerts()
	if len(got) != 1 || got[0].WindowID != "betano-1" || got[0].ResolvedAt == 0 {
		t.Fatalf("removed window: %+v", got)
	}
	// Its read is forgotten: a later limit change raises nothing for it.
	r.limits(true, true, map[string]int64{"betano": 20000})
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("after the limit change: %+v", got)
	}
}

func TestBotAlerts_BalanceSwitchesOff(t *testing.T) {
	r := newAlertRig(t)
	r.link()
	r.attach()
	r.limits(false, false, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 100))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("app off: %+v", got)
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("telegram off: %+v", jobs)
	}
	if rows := r.rows(); len(rows) != 0 {
		t.Fatalf("rows with app off: %+v", rows)
	}
	// Switching on while still below raises nothing (one per drop); a recovery then a drop does.
	r.limits(true, true, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 100))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("switched on while below: %+v", got)
	}
	r.status7(balWin("betano", 1, 20000))
	r.status7(balWin("betano", 1, 100))
	if got := r.alerts(); len(got) != 1 || got[0].ResolvedAt != 0 {
		t.Fatalf("next drop: %+v", got)
	}
	if jobs := r.out.take(); len(jobs) != 1 {
		t.Fatalf("telegram on the next drop: %+v", jobs)
	}
	// Telegram only.
	r.limits(false, true, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 20000))
	r.alerts()
	r.status7(balWin("betano", 1, 100))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("app off: %+v", got)
	}
	if jobs := r.out.take(); len(jobs) != 1 {
		t.Fatalf("telegram on: %+v", jobs)
	}
}

func TestBotAlerts_BalanceDismissedStaysQuietWhileBelow(t *testing.T) {
	r := newAlertRig(t)
	r.link()
	r.attach()
	r.limits(true, true, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 100))
	raised := r.alerts()
	r.out.take()
	row, found, err := r.svc.DismissBotAlert(r.uid, raised[0].ID, r.clk.now().UnixMilli())
	if err != nil || !found {
		t.Fatal(err)
	}
	r.b.alertsDismissed(r.uid, []accounts.BotAlertRow{row})
	r.status7(balWin("betano", 1, 50))
	r.limits(true, true, map[string]int64{"betano": 16000})
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("dismissed, still below: %+v", got)
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("telegram: %+v", jobs)
	}
	// Recovery resolves its row without telling the app; the next drop raises.
	r.status7(balWin("betano", 1, 20000))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("dismissed resolution reached the app: %+v", got)
	}
	var resolved int64
	if err := r.db.QueryRow(`SELECT resolved_at FROM bot_alerts WHERE id = ?`, raised[0].ID).Scan(&resolved); err != nil || resolved == 0 {
		t.Fatalf("row not resolved: %d %v", resolved, err)
	}
	r.status7(balWin("betano", 1, 100))
	if got := r.alerts(); len(got) != 1 || got[0].ID == raised[0].ID {
		t.Fatalf("next drop: %+v", got)
	}
}

func TestBotAlerts_BalanceAlertsReadBackAtStart(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	r.limits(true, true, map[string]int64{"betano": 15000, "tipsport": 5000})
	r.status7(balWin("betano", 1, 100), balWin("tipsport", 1, 100))
	raised := r.alerts()
	if len(raised) != 2 {
		t.Fatalf("drops: %+v", raised)
	}
	// A new process: the open balance alerts come back with their scopes, nothing read yet.
	r.b.alerts = newAlertEngine(r.clk.now().Add(-time.Hour))
	r.b.alerts.startChecked = true
	r.b.loadBalanceAlerts()
	r.b.loadAlertSettings(r.uid)
	// Still below (tipsport-1 logged out: no read): nothing new.
	r.status7(balWin("betano", 1, 100), balWin("tipsport", 1, -1))
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("re-raised after a restart: %+v", got)
	}
	// Tipsport (no read since the restart): clearing its limit resolves it.
	r.limits(true, true, map[string]int64{"betano": 15000})
	got := r.alerts()
	if len(got) != 1 || got[0].WindowID != "tipsport-1" || got[0].ResolvedAt == 0 {
		t.Fatalf("cleared after restart: %+v", got)
	}
	// Betano back over the limit resolves the read-back alert.
	r.status7(balWin("betano", 1, 20000), balWin("tipsport", 1, -1))
	if got := r.alerts(); len(got) != 1 || got[0].WindowID != "betano-1" || got[0].ResolvedAt == 0 {
		t.Fatalf("recovery after restart: %+v", got)
	}
}

func TestBotAlerts_BalanceSettingsUnreadableChangeNothing(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	r.limits(true, true, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 100))
	if got := r.alerts(); len(got) != 1 {
		t.Fatalf("drop: %+v", got)
	}
	r.b.mu.Lock()
	delete(r.b.alerts.settings, r.uid)
	r.b.alerts.settingsErr[r.uid] = true
	r.b.mu.Unlock()
	r.b.mu.Lock()
	fx := &effects{}
	p := r.b.presenceLocked(r.uid, r.code.ID)
	p.windows = []botWindow{balWin("betano", 1, 20000)}
	r.b.alertBalancesLocked(r.uid, r.code.ID, p, fx) // as setStatus would, after a failed settings read
	r.b.release(fx)
	if got := r.alerts(); len(got) != 0 {
		t.Fatalf("unknown limits resolved: %+v", got)
	}
}

func TestBotAlerts_BalanceCodeRevokedResolves(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	r.limits(true, true, map[string]int64{"betano": 15000})
	r.status7(balWin("betano", 1, 100))
	r.alerts()
	r.b.alertsCodeRevoked(r.code.ID)
	if got := r.alerts(); len(got) != 1 || got[0].ResolvedAt == 0 {
		t.Fatalf("revoked: %+v", got)
	}
	r.b.mu.Lock()
	n := len(r.b.alerts.balReads)
	r.b.mu.Unlock()
	if n != 0 {
		t.Fatalf("reads kept: %d", n)
	}
}

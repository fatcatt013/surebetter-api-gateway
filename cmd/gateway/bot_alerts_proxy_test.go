package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// safetyClose posts a proxy_safety_close to the hub, as the events route does after its validation.
func (r *alertRig) safetyClose(window, reason, orderID string) {
	r.t.Helper()
	if err := r.b.proxySafetyClose(r.uid, r.code.ID, botEventIn{Event: eventProxySafetyClose, WindowID: window, Reason: reason, OrderID: orderID}); err != nil {
		r.t.Fatalf("proxy safety close: %v", err)
	}
}

// appMessages drains the app socket: its botEvents and its alerts, in order.
func (r *alertRig) appMessages() (events []map[string]any, alerts []botAlert) {
	for {
		select {
		case b := <-r.app.send:
			var m struct {
				Type  string   `json:"type"`
				Alert botAlert `json:"alert"`
			}
			json.Unmarshal(b, &m)
			switch m.Type {
			case "alert":
				alerts = append(alerts, m.Alert)
			case "botEvent":
				var ev map[string]any
				json.Unmarshal(b, &ev)
				events = append(events, ev)
			}
		default:
			return events, alerts
		}
	}
}

func TestProxySafety_AlertsAtOnceOncePerWindow(t *testing.T) {
	r := newAlertRig(t)
	r.link()
	r.attach()
	r.status(alertWin("betano", 2, "down", "bot", "Proxy home shows the real IP"), alertWin("tipsport", 1, "idle", "bot", ""))
	r.appMessages()

	// No grace: the alert is raised by the event itself.
	r.safetyClose("betano-2", "Proxy home shows the real IP", "")
	events, alerts := r.appMessages()
	if len(alerts) != 1 {
		t.Fatalf("alerts: %+v", alerts)
	}
	a := alerts[0]
	if a.Kind != alertAttention || a.Severity != severityAttention || a.Title != "Proxy safety: Betano 2 closed" ||
		a.Detail != "Proxy home shows the real IP" || a.AgentID != r.code.ID || a.WindowID != "betano-2" || a.OrderID != "" ||
		a.CreatedAt != r.clk.now().UnixMilli() {
		t.Fatalf("alert: %+v", a)
	}
	if len(events) != 1 || events[0]["event"] != eventProxySafetyClose || events[0]["window_id"] != "betano-2" ||
		events[0]["reason"] != "Proxy home shows the real IP" || events[0]["order_id"] != "" || events[0]["agent_id"] != float64(r.code.ID) {
		t.Fatalf("botEvent: %+v", events)
	}
	jobs := r.out.take()
	if len(jobs) != 1 || jobs[0].ChatID != 555 || !strings.Contains(jobs[0].Text, "Ochrana proxy: Betano 2 zavřeno · Proxy home shows the real IP · ") ||
		!strings.HasSuffix(jobs[0].Text, "https://sb.example/app/bots/fleet?agent="+i64s(r.code.ID)+"&window=betano-2") {
		t.Fatalf("telegram: %+v", jobs)
	}

	// A repeat while it is open: the same alert, a new detail and time; no new row, no second Telegram message.
	r.live()
	r.status(alertWin("betano", 2, "idle", "bot", ""), alertWin("tipsport", 1, "idle", "bot", ""), alertWin("betano", 1, "idle", "bot", ""))
	id := r.order("arb-1")
	r.appMessages()
	r.clk.advance(90 * time.Second)
	r.safetyClose("betano-2", "Chrome ran without proxy home", id)
	events, alerts = r.appMessages()
	want := "Chrome ran without proxy home · order " + shortID(id)
	if len(alerts) != 1 || alerts[0].ID != a.ID || alerts[0].Detail != want || alerts[0].OrderID != id ||
		alerts[0].CreatedAt != r.clk.now().UnixMilli() || alerts[0].ResolvedAt != 0 {
		t.Fatalf("repeat: %+v, want detail %q", alerts, want)
	}
	if len(events) != 1 || events[0]["order_id"] != id || events[0]["arb_key"] != "arb-1" || events[0]["reason"] != "Chrome ran without proxy home" {
		t.Fatalf("repeat botEvent: %+v", events)
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("repeat to telegram: %+v", jobs)
	}
	rows := r.rows()
	if len(rows) != 1 || rows[0].ID != a.ID || rows[0].Detail != want || rows[0].OrderID != id || rows[0].CreatedAt != r.clk.now().UnixMilli() {
		t.Fatalf("rows: %+v", rows)
	}

	// Another window: its own alert, with its order.
	r.safetyClose("tipsport-1", "Proxy #4 shows the real IP", id)
	_, alerts = r.appMessages()
	if len(alerts) != 1 || alerts[0].ID == a.ID || alerts[0].Title != "Proxy safety: Tipsport 1 closed" || alerts[0].OrderID != id ||
		alerts[0].Detail != "Proxy #4 shows the real IP · order "+shortID(id) {
		t.Fatalf("second window: %+v", alerts)
	}
	if jobs := r.out.take(); len(jobs) != 1 || !strings.HasSuffix(jobs[0].Text, "/app/bots/orders?order="+id) {
		t.Fatalf("second window telegram: %+v", jobs)
	}

	// The window back to idle and the order marked Checked leave it open: only the owner's dismissal ends it.
	r.b.resolveOrderAlerts(r.uid, id)
	r.status(alertWin("betano", 2, "idle", "bot", ""), alertWin("tipsport", 1, "idle", "bot", ""), alertWin("betano", 1, "idle", "bot", ""))
	if _, alerts := r.appMessages(); len(alerts) != 0 {
		t.Fatalf("resolved by itself: %+v", alerts)
	}
	row, _, err := r.svc.DismissBotAlert(r.uid, a.ID, r.clk.now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	r.b.alertsDismissed(r.uid, []accounts.BotAlertRow{row})
	r.safetyClose("betano-2", "Proxy home shows the real IP", "")
	_, alerts = r.appMessages()
	if len(alerts) != 1 || alerts[0].ID == a.ID || alerts[0].Title != "Proxy safety: Betano 2 closed" {
		t.Fatalf("after dismissal: %+v", alerts)
	}
	if jobs := r.out.take(); len(jobs) != 1 {
		t.Fatalf("after dismissal telegram: %+v", jobs)
	}
}

func TestProxySafety_FollowsTheAttentionSwitches(t *testing.T) {
	r := newAlertRig(t)
	r.link()
	r.attach()
	st := defaultAlertSettings()
	st.Attention = alertChannels{App: false, Telegram: true}
	if err := r.svc.SaveBotAlertSettings(r.uid, mustJSON(st)); err != nil {
		t.Fatal(err)
	}
	r.b.alertSettingsSaved(r.uid, st)
	r.safetyClose("betano-2", "Proxy home shows the real IP", "")
	events, alerts := r.appMessages()
	if len(alerts) != 0 || len(r.rows()) != 0 {
		t.Fatalf("app off: %+v %+v", alerts, r.rows())
	}
	if len(events) != 1 { // the botEvent goes to the app whatever the switches
		t.Fatalf("botEvent: %+v", events)
	}
	// The window label comes from the id when the status does not list the window.
	if jobs := r.out.take(); len(jobs) != 1 || !strings.Contains(jobs[0].Text, "Ochrana proxy: Betano 2 zavřeno · ") {
		t.Fatalf("telegram: %+v", jobs)
	}
	// Not in the app, so nobody can dismiss it: every close goes to Telegram.
	r.safetyClose("betano-2", "Chrome ran without proxy home", "")
	if _, alerts := r.appMessages(); len(alerts) != 0 || len(r.rows()) != 0 {
		t.Fatalf("repeat with app off: %+v", alerts)
	}
	if jobs := r.out.take(); len(jobs) != 1 || !strings.Contains(jobs[0].Text, "Ochrana proxy: Betano 2 zavřeno · Chrome ran without proxy home · ") {
		t.Fatalf("repeat telegram: %+v", jobs)
	}

	// "In the app" back on: the window's next close is stored and shown, and its repeats update it.
	st.Attention = alertChannels{App: true, Telegram: false}
	r.b.alertSettingsSaved(r.uid, st)
	r.safetyClose("betano-2", "Proxy home shows the real IP", "")
	_, alerts = r.appMessages()
	if len(alerts) != 1 || alerts[0].Title != "Proxy safety: Betano 2 closed" || len(r.rows()) != 1 {
		t.Fatalf("app back on: %+v %+v", alerts, r.rows())
	}
	if jobs := r.out.take(); len(jobs) != 0 {
		t.Fatalf("telegram off: %+v", jobs)
	}
	r.safetyClose("betano-2", "Chrome ran without proxy home", "")
	if _, again := r.appMessages(); len(again) != 1 || again[0].ID != alerts[0].ID || again[0].Detail != "Chrome ran without proxy home" || len(r.rows()) != 1 {
		t.Fatalf("repeat with app on: %+v", again)
	}
}

// An open alert whose row the 7-day prune deletes is gone: the next close raises a new one.
func TestProxySafety_PrunedAlertIsRaisedAnew(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	r.safetyClose("betano-2", "Proxy home shows the real IP", "")
	r.safetyClose("tipsport-1", "Proxy home shows the real IP", "")
	_, first := r.appMessages()
	r.clk.advance(botRetention - time.Hour)
	r.safetyClose("tipsport-1", "Chrome ran without proxy home", "") // a repeat keeps it fresh
	r.clk.advance(2 * time.Hour)
	r.appMessages()
	r.b.prune()
	if rows := r.rows(); len(rows) != 1 || rows[0].WindowID != "tipsport-1" {
		t.Fatalf("after the prune: %+v", rows)
	}
	r.safetyClose("betano-2", "Chrome ran without proxy home", "")
	r.safetyClose("tipsport-1", "Proxy home shows the real IP", "")
	_, alerts := r.appMessages()
	if len(alerts) != 2 || alerts[0].ID == first[0].ID || alerts[0].WindowID != "betano-2" || alerts[1].ID != first[1].ID {
		t.Fatalf("after the prune: %+v (first %+v)", alerts, first)
	}
	if rows := r.rows(); len(rows) != 2 {
		t.Fatalf("rows: %+v", rows)
	}
}

// No other alert title starts with the proxy safety prefix (the login read-back and an order's Checked resolution
// tell them apart by it), in any case.
func TestProxySafety_NoOtherTitleHasThePrefix(t *testing.T) {
	titles := []string{titleOutcomeUnknown, titleStuck, titleAgentOffline, titleAgentBack, titleCodeNeeded, titleAutoPaused,
		"Not enough money at Betano (13 207 Kč)"}
	for _, m := range []map[string]string{windowProblemTitles, orderResultTitles} {
		for _, title := range m {
			titles = append(titles, title)
		}
	}
	for _, t2 := range loginAlertTexts {
		titles = append(titles, t2.title)
	}
	p := strings.ToLower(accounts.ProxySafetyTitlePrefix)
	for _, title := range titles {
		if strings.HasPrefix(strings.ToLower(title), p) {
			t.Fatalf("%q starts with the proxy safety prefix", title)
		}
	}
	if !accounts.IsProxySafetyTitle("Proxy safety: Betano 2 closed") || accounts.IsProxySafetyTitle("proxy safety: Betano 2 closed") {
		t.Fatal("IsProxySafetyTitle")
	}
}

func TestProxySafety_ReadBackAtStart(t *testing.T) {
	r := newAlertRig(t)
	r.attach()
	stored := accounts.BotAlertRow{ID: "0123456789abcdef", UserID: r.uid, Kind: alertAttention, Severity: severityAttention, AgentCodeID: r.code.ID,
		WindowID: "betano-2", Title: "Proxy safety: Betano 2 closed", Detail: "Proxy home shows the real IP", CreatedAt: r.clk.now().UnixMilli()}
	if err := r.svc.InsertBotAlert(stored); err != nil {
		t.Fatal(err)
	}
	r.b.loadLoginAlerts() // never read back as a login alert
	r.b.loadProxySafetyAlerts()
	r.b.mu.Lock()
	login := r.b.hasLoginAlertLocked(r.uid, r.code.ID, "betano-2")
	r.b.mu.Unlock()
	if login {
		t.Fatal("read back as a login alert")
	}
	r.clk.advance(time.Minute)
	r.safetyClose("betano-2", "Chrome ran without proxy home", "")
	_, alerts := r.appMessages()
	if len(alerts) != 1 || alerts[0].ID != stored.ID || alerts[0].Detail != "Chrome ran without proxy home" {
		t.Fatalf("after a restart: %+v", alerts)
	}
	if rows := r.rows(); len(rows) != 1 {
		t.Fatalf("rows: %+v", rows)
	}
}

func TestProxySafety_EventValidation(t *testing.T) {
	r := newLoginRig(t)
	other := userIDOf(t, r.svc, newUser(t, r.svc, "other@example.com", accounts.RoleUser))
	for _, o := range []accounts.BotOrderRow{{ID: "ownorder00000001", UserID: r.uid, ArbKey: "arb-1", State: "stopped"},
		{ID: "otherorder000001", UserID: other, ArbKey: "arb-2", State: "stopped"}} {
		if err := r.svc.InsertBotOrder(o); err != nil {
			t.Fatal(err)
		}
	}
	r.dialAgent(true, proxyProto)
	post := func(body string) (int, string) {
		t.Helper()
		return r.agentReq("POST", "/api/me/bot/events", body)
	}
	long := strings.Repeat("é", 201)
	for name, body := range map[string]string{
		"no window":         `{"event":"proxy_safety_close","reason":"Proxy home shows the real IP"}`,
		"long window":       `{"event":"proxy_safety_close","window_id":"` + strings.Repeat("b", 41) + `","reason":"x"}`,
		"control in window": `{"event":"proxy_safety_close","window_id":"betano-2\n","reason":"x"}`,
		"upper case window": `{"event":"proxy_safety_close","window_id":"Betano-2","reason":"x"}`,
		"space in window":   `{"event":"proxy_safety_close","window_id":"betano 2","reason":"x"}`,
		"no reason":         `{"event":"proxy_safety_close","window_id":"betano-2"}`,
		"long reason":       `{"event":"proxy_safety_close","window_id":"betano-2","reason":"` + long + `"}`,
		"control in reason": `{"event":"proxy_safety_close","window_id":"betano-2","reason":"Proxy home\u0007"}`,
		"unknown order":     `{"event":"proxy_safety_close","window_id":"betano-2","reason":"x","order_id":"nosuchorder00001"}`,
		"another's order":   `{"event":"proxy_safety_close","window_id":"betano-2","reason":"x","order_id":"otherorder000001"}`,
	} {
		if s, b := post(body); s != 400 {
			t.Fatalf("%s: %d %s", name, s, b)
		}
	}
	if rows, _ := r.svc.ListBotAlerts(r.uid, 10); len(rows) != 0 {
		t.Fatalf("a refused event alerted: %+v", rows)
	}
	if s, b := post(`{"event":"proxy_safety_close","window_id":"` + strings.Repeat("b", 40) + `","reason":"` + strings.Repeat("é", 200) + `"}`); s != 204 {
		t.Fatalf("at the limits: %d %s", s, b)
	}
	if s, b := post(`{"event":"proxy_safety_close","window_id":"betano-2","reason":"Proxy home shows the real IP","order_id":"ownorder00000001"}`); s != 204 {
		t.Fatalf("with an order: %d %s", s, b)
	}
	rows, err := r.svc.ListBotAlerts(r.uid, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows: %+v %v", rows, err)
	}
	for _, row := range rows {
		if row.WindowID == "betano-2" && (row.OrderID != "ownorder00000001" || row.Detail != "Proxy home shows the real IP · order ownorder") {
			t.Fatalf("with an order: %+v", row)
		}
	}
}

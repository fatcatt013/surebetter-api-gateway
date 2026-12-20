package accounts

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// v26DB writes a database at the schema shipped before plans (version 26) holding the rows in seed, and returns its
// path.
func v26DB(t *testing.T, seed ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "accounts.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	steps := append(append(append([]string{}, migrations[:26]...), `PRAGMA user_version = 26`), seed...)
	for _, q := range steps {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
	}
	db.Close()
	return path
}

func TestMigrate_27BillingSchema(t *testing.T) {
	path := v26DB(t, `INSERT INTO users (id, email, password_hash, role, created_at) VALUES (1, 'u@example.com', 'x', 'user', 7)`)
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer db.Close()
	for _, table := range []string{"plans", "plan_prices", "plan_entitlements", "subscriptions", "subscription_events",
		"audit_log", "terms_versions", "terms_acceptances", "settings", "customer_notes"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s missing (n=%d, err=%v)", table, n, err)
		}
	}
	var staff sql.NullString
	var deleted sql.NullInt64
	if err := db.QueryRow(`SELECT staff_role, deleted_at FROM users WHERE id = 1`).Scan(&staff, &deleted); err != nil || staff.Valid || deleted.Valid {
		t.Fatalf("new user columns: staff %v deleted %v (err %v)", staff, deleted, err)
	}
	// A user added after the cut-over has no subscription: two current ones for them must not both fit.
	for _, q := range []string{
		`INSERT INTO users (id, email, password_hash, role, created_at) VALUES (2, 'v@example.com', 'x', 'user', 7)`,
		`INSERT INTO plans (id, slug, name, created_at, updated_at) VALUES (100, 't', 'T', 0, 0)`,
		`UPDATE plans SET most_popular = 0`,
		`UPDATE plans SET most_popular = 1 WHERE id = 100`,
		`INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, updated_at) VALUES (2, 100, 'free', 'admin_grant', 1, 1)`,
		`INSERT INTO audit_log (at, actor_kind, action) VALUES (1, 'system', 'test.row')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`UPDATE users SET staff_role = 'boss' WHERE id = 1`,
		`INSERT INTO plan_entitlements (plan_id, key) VALUES (100, 'everything')`,
		`INSERT INTO plans (slug, name, trial_days, created_at, updated_at) VALUES ('t2', 'T2', 3, 0, 0)`,
		`INSERT INTO plans (slug, name, most_popular, created_at, updated_at) VALUES ('t3', 'T3', 1, 0, 0)`,
		`INSERT INTO plan_prices (plan_id, period, amount) VALUES (100, 'weekly', 10)`,
		`INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, updated_at) VALUES (2, 100, 'free', 'admin_grant', 1, 1)`,
		`INSERT INTO subscriptions (user_id, plan_id, state, source, started_at, updated_at) VALUES (2, 100, 'paused', 'admin_grant', 1, 1)`,
		`INSERT INTO audit_log (at, actor_kind, action) VALUES (1, 'robot', 'x')`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	for _, q := range []string{`UPDATE audit_log SET detail = 'changed'`, `DELETE FROM audit_log`} {
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), "insert-only") {
			t.Errorf("%s: err %v, want insert-only", q, err)
		}
	}
}

// billingCounts summarises the seeded and cut-over rows: plans / prices / entitlements / subscriptions / events /
// audit rows / settings / owners.
func billingCounts(t *testing.T, db *sql.DB) string {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM plans) || '/' || (SELECT COUNT(*) FROM plan_prices) || '/' ||
		(SELECT COUNT(*) FROM plan_entitlements) || '/' || (SELECT COUNT(*) FROM subscriptions) || '/' ||
		(SELECT COUNT(*) FROM subscription_events) || '/' || (SELECT COUNT(*) FROM audit_log) || '/' ||
		(SELECT COUNT(*) FROM settings) || '/' || (SELECT COUNT(*) FROM users WHERE staff_role = 'owner')`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMigrate_28CutOverEveryAccount(t *testing.T) {
	path := v26DB(t,
		`INSERT INTO users (id, email, password_hash, role, created_at) VALUES (1, 'owner@example.com', 'x', 'admin', 5)`,
		`INSERT INTO users (id, email, password_hash, role, created_at) VALUES (2, 'u@example.com', 'x', 'user', 6)`,
		`INSERT INTO users (id, email, password_hash, role, created_at, disabled_at) VALUES (3, 'off@example.com', 'x', 'user', 7, 9)`)
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer db.Close()
	if got := billingCounts(t, db); got != "3/6/16/3/3/4/8/1" {
		t.Fatalf("counts = %s, want 3/6/16/3/3/4/8/1", got)
	}
	var plans string
	if err := db.QueryRow(`SELECT group_concat(row, ' | ') FROM (SELECT p.slug || ':' || p.name || ':' || p.sort_order || ':' ||
		p.most_popular || ':' || p.trial_days || ':' || p.trial_price || ':' || p.visibility || ':' ||
		(SELECT amount FROM plan_prices WHERE plan_id = p.id AND period = 'monthly') || ':' ||
		(SELECT amount FROM plan_prices WHERE plan_id = p.id AND period = 'quarterly') || ':' ||
		(SELECT group_concat(key) FROM (SELECT key FROM plan_entitlements WHERE plan_id = p.id ORDER BY key)) AS row
		FROM plans p ORDER BY p.sort_order)`).Scan(&plans); err != nil {
		t.Fatal(err)
	}
	want := "prematch:Prematch:1:0:8:99:public:990:2520:arbs_prematch,extension,telegram_alerts,value_bets | " +
		"live:Live:2:1:0:0:public:1990:5070:arbs_live,arbs_prematch,extension,telegram_alerts,value_bets | " +
		"pro:Pro:3:0:0:0:public:3990:10170:arbs_live,arbs_prematch,bots,extension,statistics,telegram_alerts,value_bets"
	if plans != want {
		t.Fatalf("plans:\n%s\nwant\n%s", plans, want)
	}
	rows, err := db.Query(`SELECT u.id, COALESCE(u.staff_role, ''), u.email_verified_at, p.slug, s.state, s.source,
		s.current_period_end IS NULL, s.period IS NULL, s.price IS NULL
		FROM users u JOIN subscriptions s ON s.user_id = u.id AND s.ended_at IS NULL JOIN plans p ON p.id = s.plan_id ORDER BY u.id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var id, verified int64
		var staff, slug, state, source string
		var noEnd, noPeriod, noPrice bool
		if err := rows.Scan(&id, &staff, &verified, &slug, &state, &source, &noEnd, &noPeriod, &noPrice); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.Join([]string{staff, slug, state, source}, ":"))
		if !noEnd || !noPeriod || !noPrice || verified != 4+id {
			t.Errorf("user %d: no end %v, no period %v, no price %v, verified %d", id, noEnd, noPeriod, noPrice, verified)
		}
	}
	rows.Close()
	if s := strings.Join(got, " "); s != "owner:pro:free:admin_grant :pro:free:admin_grant :pro:free:admin_grant" {
		t.Fatalf("accounts: %s", s)
	}
	var audit string
	if err := db.QueryRow(`SELECT group_concat(actor_kind || ':' || action || ':' || target_id || ':' || target_label, ' | ')
		FROM (SELECT * FROM audit_log ORDER BY action, target_id)`).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	if audit != "system:subscription.granted:1:owner@example.com | system:subscription.granted:2:u@example.com | "+
		"system:subscription.granted:3:off@example.com | system:team.role_changed:1:owner@example.com" {
		t.Fatalf("audit: %s", audit)
	}
	var settings string
	if err := db.QueryRow(`SELECT group_concat(key || '=' || value, ' ') FROM (SELECT * FROM settings ORDER BY key)`).Scan(&settings); err != nil {
		t.Fatal(err)
	}
	if settings != `card_gateway="Comgate" credit_note_series="SB-D-RRRR-" grace_days=5 invoice_series="SB-RRRR-" issuer={"name":"SureBetter s.r.o. (doplnit)","ico":"00000000","dic":"CZ00000000","vat_payer":false,"address":"Adresa (doplnit)"} payments_paused=false require_2fa=[] signup_mode="invite_only"` {
		t.Fatalf("settings: %s", settings)
	}

	// Re-running the cut-over changes nothing.
	if _, err := db.Exec(migrations[27]); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if got := billingCounts(t, db); got != "3/6/16/3/3/4/8/1" {
		t.Fatalf("counts after a re-run = %s", got)
	}
	var proID int64
	if err := db.QueryRow(`SELECT id FROM plans WHERE slug = 'pro'`).Scan(&proID); err != nil {
		t.Fatal(err)
	}
	erows, err := db.Query(`SELECT e.detail_json, e.at = s.started_at FROM subscription_events e
		JOIN subscriptions s ON s.id = e.subscription_id WHERE e.kind = 'created'`)
	if err != nil {
		t.Fatal(err)
	}
	nEvents := 0
	for erows.Next() {
		var detail string
		var atOK bool
		if err := erows.Scan(&detail, &atOK); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf(`{"plan_id":%d,"until":null,"cutover":1}`, proID); detail != want || !atOK {
			t.Errorf("created event detail %s (at = started_at: %v), want %s", detail, atOK, want)
		}
		nEvents++
	}
	erows.Close()
	if nEvents != 3 {
		t.Errorf("created events = %d, want 3", nEvents)
	}
	var badKind int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE actor_kind = 'system' AND target_kind <> 'user'`).Scan(&badKind); err != nil || badKind != 0 {
		t.Errorf("system audit rows with target_kind <> 'user': %d (%v)", badKind, err)
	}
}

func TestMigrate_28FreshDatabase(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := billingCounts(t, db); got != "3/6/16/0/0/0/8/0" {
		t.Fatalf("fresh counts = %s, want 3/6/16/0/0/0/8/0", got)
	}
}
func TestMigration33_BillingTables(t *testing.T) {
	s, _, _ := newTestService(t)
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("user_version %d (err %v), want %d", v, err, len(migrations))
	}
	for _, tbl := range []string{"plan_offers", "coupons", "coupon_redemptions", "checkouts", "payments", "refunds",
		"provider_events", "provider_tasks", "billing_mails", "mrr_snapshots"} {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s missing (err %v)", tbl, err)
		}
	}
	for _, col := range []string{"pending_plan_id", "pending_period", "pending_price", "cancel_reason", "first_paid_at",
		"coupon_id", "renewals"} {
		var n int
		s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('subscriptions') WHERE name = ?`, col).Scan(&n)
		if n != 1 {
			t.Fatalf("subscriptions.%s missing", col)
		}
	}
	for _, col := range []string{"billing_json", "provider_client_id"} {
		var n int
		s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('users') WHERE name = ?`, col).Scan(&n)
		if n != 1 {
			t.Fatalf("users.%s missing", col)
		}
	}
	var issuer string
	if err := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'issuer'`).Scan(&issuer); err != nil ||
		!strings.Contains(issuer, `"SureBetter s.r.o. (doplnit)"`) || !strings.Contains(issuer, `"vat_payer":false`) {
		t.Fatalf("issuer placeholder %q (err %v)", issuer, err)
	}
	for key, want := range map[string]string{"invoice_series": `"SB-RRRR-"`, "credit_note_series": `"SB-D-RRRR-"`,
		"card_gateway": `"Comgate"`, "payments_paused": `false`} {
		var got string
		if err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&got); err != nil || got != want {
			t.Fatalf("setting %s = %q (err %v), want %q", key, got, err, want)
		}
	}
	// One payment per FAPI invoice: the idempotency key.
	u, _ := mustUser(t, s, "pay@example.com", RoleUser)
	ins := `INSERT INTO payments (user_id, kind, amount, status, provider_invoice_id, created_at, updated_at) VALUES (?, 'first', 990, 'paid', 77, 1, 1)`
	if _, err := s.db.Exec(ins, u.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ins, u.UserID); !isUnique(err) {
		t.Fatalf("second payment for invoice 77: %v, want a UNIQUE violation", err)
	}
	// A percent coupon above 100 is refused.
	if _, err := s.db.Exec(`INSERT INTO coupons (code, kind, value, duration, created_at, updated_at) VALUES ('X', 'percent', 101, 'first', 1, 1)`); err == nil {
		t.Fatal("percent coupon 101 accepted")
	}
}

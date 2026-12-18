package accounts

import (
	"database/sql"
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

package accounts

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// v28DB is a database at user_version 28 (Phase 1b in production) plus seed statements.
func v28DB(t *testing.T, seed ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "accounts.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	steps := append(append(append([]string{}, migrations[:28]...), `PRAGMA user_version = 28`), seed...)
	for _, q := range steps {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
	}
	db.Close()
	return path
}

func TestMigrate_29InviteColumns(t *testing.T) {
	path := v28DB(t, `INSERT INTO invites (id, code_hash, hint, role, created_at, expires_at) VALUES (1, 'h', 'ABCD', 'user', 1, 2)`)
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer db.Close()
	var email, free sql.NullString
	var plan sql.NullInt64
	if err := db.QueryRow(`SELECT email, plan_id, free FROM invites WHERE id = 1`).Scan(&email, &plan, &free); err != nil {
		t.Fatal(err)
	}
	if email.Valid || plan.Valid || free.Valid {
		t.Fatalf("an old invite must keep NULLs: %v %v %v", email, plan, free)
	}
	if _, err := db.Exec(`UPDATE invites SET free = 'week' WHERE id = 1`); err == nil {
		t.Fatal("free 'week' was accepted")
	}
	if _, err := db.Exec(`UPDATE invites SET email = 'a@b.cz', plan_id = (SELECT id FROM plans WHERE slug = 'live'), free = '1m' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE invites SET plan_id = 9999 WHERE id = 1`); err == nil {
		t.Fatal("an unknown plan_id was accepted")
	}
}

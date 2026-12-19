package accounts

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// v29DB is a database at user_version 29 (Phase 2 in production) plus seed statements.
func v29DB(t *testing.T, seed ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "accounts.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	steps := append(append(append([]string{}, migrations[:29]...), `PRAGMA user_version = 29`), seed...)
	for _, q := range steps {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
	}
	db.Close()
	return path
}

func TestMigrate_30EmailCodesSessions(t *testing.T) {
	path := v29DB(t,
		`INSERT INTO users (id, email, password_hash, role, created_at) VALUES (1, 'u@example.com', 'x', 'user', 7)`,
		`INSERT INTO sessions (id, token_hash, user_id, created_at, last_seen_at, expires_at) VALUES (1, 'h', 1, 1, 1, 9)`)
	db, err := OpenDB(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer db.Close()
	var ua, ip string
	if err := db.QueryRow(`SELECT user_agent, ip FROM sessions WHERE id = 1`).Scan(&ua, &ip); err != nil || ua != "" || ip != "" {
		t.Fatalf("an old session: %q %q %v", ua, ip, err)
	}
	var plan, deleted sql.NullString
	if err := db.QueryRow(`SELECT signup_plan, deleted_email FROM users WHERE id = 1`).Scan(&plan, &deleted); err != nil || plan.Valid || deleted.Valid {
		t.Fatalf("an old user: %v %v %v", plan, deleted, err)
	}
	for _, q := range []string{
		`INSERT INTO email_log (user_id, to_email, kind, subject, status, next_attempt_at, created_at, updated_at) VALUES (1, 'u@example.com', 'signup_code', 'S', 'queued', 1, 1, 1)`,
		`INSERT INTO email_log (to_email, kind, subject, status, next_attempt_at, created_at, updated_at) VALUES ('a@b.cz', 'test', 'S', 'complaint', 1, 1, 1)`,
		`INSERT INTO email_codes (user_id, purpose, email, code_hash, salt, created_at, expires_at) VALUES (1, 'signup', 'u@example.com', 'h', 's', 1, 2)`,
		`INSERT INTO email_codes (user_id, purpose, email, code_hash, salt, created_at, expires_at) VALUES (1, 'email_change', 'n@example.com', 'h', 's', 1, 2)`,
		`INSERT INTO reset_links (user_id, token_hash, created_at, expires_at) VALUES (1, 'h', 1, 2)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO email_log (to_email, kind, subject, status, next_attempt_at, created_at, updated_at) VALUES ('a@b.cz', 'test', 'S', 'lost', 1, 1, 1)`,
		`INSERT INTO email_codes (user_id, purpose, email, code_hash, salt, created_at, expires_at) VALUES (1, 'login', 'u@example.com', 'h', 's', 1, 2)`,
		`INSERT INTO email_codes (user_id, purpose, email, code_hash, salt, created_at, expires_at) VALUES (99, 'signup', 'x@example.com', 'h', 's', 1, 2)`,
		`INSERT INTO reset_links (user_id, token_hash, created_at, expires_at) VALUES (1, 'h', 1, 2)`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
}

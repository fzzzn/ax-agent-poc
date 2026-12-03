package db

import (
	"context"
	"testing"
)

func TestOpenMigrateAndRebind(t *testing.T) {
	d, err := Open("", t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	if d.Dialect != DialectSQLite {
		t.Fatalf("Dialect = %q, want %q", d.Dialect, DialectSQLite)
	}
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate 1: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate 2 (idempotent): %v", err)
	}

	// Foreign key enforcement should reject a session for a nonexistent user.
	_, err = d.ExecContext(ctx, `INSERT INTO sessions (id, user_id, token_hash, expires_at, created_at) VALUES ('s1', 'missing', 'h1', '2099-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	if err == nil {
		t.Fatal("expected foreign key error inserting orphan session")
	}

	// v2 tables must exist.
	for _, tbl := range []string{"llm_providers", "threads", "thread_messages", "thread_events"} {
		var name string
		if err := d.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name); err != nil {
			t.Fatalf("missing v2 table %s: %v", tbl, err)
		}
	}

	pg := &DB{Dialect: DialectPostgres}
	got := pg.Rebind(`SELECT * FROM users WHERE email = ? AND status = '?' AND id = ?`)
	want := `SELECT * FROM users WHERE email = $1 AND status = '?' AND id = $2`
	if got != want {
		t.Fatalf("Rebind = %q, want %q", got, want)
	}
}

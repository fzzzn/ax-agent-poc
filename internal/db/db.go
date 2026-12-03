// Package db provides a dual-dialect (SQLite / PostgreSQL) SQL connection and
// versioned schema migrations.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Dialect identifies the underlying SQL engine.
type Dialect string

const (
	DialectSQLite   Dialect = "sqlite"
	DialectPostgres Dialect = "postgres"
)

// DB wraps *sql.DB with dialect-aware placeholder rebinding.
type DB struct {
	*sql.DB
	Dialect Dialect
}

// Open connects to PostgreSQL when databaseURL starts with postgres:// or
// postgresql://, otherwise opens a WAL-mode SQLite database under dataDir.
func Open(databaseURL, dataDir string) (*DB, error) {
	u := strings.TrimSpace(databaseURL)
	if strings.HasPrefix(u, "postgres://") || strings.HasPrefix(u, "postgresql://") {
		conn, err := sql.Open("pgx", u)
		if err != nil {
			return nil, fmt.Errorf("db: open postgres: %w", err)
		}
		conn.SetMaxOpenConns(25)
		conn.SetMaxIdleConns(5)
		conn.SetConnMaxLifetime(30 * time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := conn.PingContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("db: ping postgres: %w", err)
		}
		return &DB{DB: conn, Dialect: DialectPostgres}, nil
	}

	dbPath := strings.TrimPrefix(u, "sqlite://")
	if dbPath == "" {
		if dataDir == "" {
			dataDir = "./data"
		}
		dbPath = filepath.Join(dataDir, "agentforge.db")
	}
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("db: create sqlite dir: %w", err)
		}
	}

	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("db: open sqlite: %w", err)
	}
	// Single writer connection avoids SQLITE_BUSY under concurrent goroutines.
	conn.SetMaxOpenConns(1)
	if _, err := conn.Exec("PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;"); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("db: configure sqlite pragmas: %w", err)
	}
	return &DB{DB: conn, Dialect: DialectSQLite}, nil
}

// Rebind converts '?' placeholders to '$1', '$2', ... for PostgreSQL.
func (d *DB) Rebind(query string) string {
	if d.Dialect != DialectPostgres {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	arg := 1
	inQuote := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if ch == '\'' {
			inQuote = !inQuote
			b.WriteByte(ch)
			continue
		}
		if ch == '?' && !inQuote {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(arg))
			arg++
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

type migration struct {
	version int
	stmts   []string
}

var migrations = []migration{
	{
		version: 1,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS users (
				id TEXT PRIMARY KEY,
				email TEXT NOT NULL UNIQUE,
				name TEXT NOT NULL DEFAULT '',
				password_hash TEXT NOT NULL DEFAULT '',
				github_id TEXT UNIQUE,
				atespace TEXT NOT NULL DEFAULT 'default',
				credits INTEGER NOT NULL DEFAULT 0,
				role TEXT NOT NULL DEFAULT 'user',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS sessions (
				id TEXT PRIMARY KEY,
				user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				token_hash TEXT NOT NULL UNIQUE,
				expires_at TEXT NOT NULL,
				user_agent TEXT NOT NULL DEFAULT '',
				ip TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id)`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at)`,
			`CREATE TABLE IF NOT EXISTS api_keys (
				id TEXT PRIMARY KEY,
				user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				name TEXT NOT NULL,
				key_prefix TEXT NOT NULL,
				key_hash TEXT NOT NULL UNIQUE,
				last_used_at TEXT,
				revoked_at TEXT,
				created_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_api_keys_user_id ON api_keys(user_id)`,
			`CREATE TABLE IF NOT EXISTS credit_ledger (
				id TEXT PRIMARY KEY,
				user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				job_id TEXT,
				delta INTEGER NOT NULL,
				balance_after INTEGER NOT NULL,
				reason TEXT NOT NULL,
				created_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_credit_ledger_user_created ON credit_ledger(user_id, created_at)`,
			`CREATE TABLE IF NOT EXISTS jobs (
				id TEXT PRIMARY KEY,
				user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				template_id TEXT NOT NULL,
				parent_job_id TEXT,
				status TEXT NOT NULL,
				prompt TEXT NOT NULL,
				repo_url TEXT NOT NULL DEFAULT '',
				ax_task_name TEXT NOT NULL DEFAULT '',
				exit_code INTEGER NOT NULL DEFAULT 0,
				error TEXT NOT NULL DEFAULT '',
				summary TEXT NOT NULL DEFAULT '',
				logs_json TEXT NOT NULL DEFAULT '[]',
				files_json TEXT NOT NULL DEFAULT '[]',
				credits_charged INTEGER NOT NULL DEFAULT 0,
				duration_sec DOUBLE PRECISION NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL,
				started_at TEXT,
				finished_at TEXT
			)`,
			`CREATE INDEX IF NOT EXISTS idx_jobs_user_created ON jobs(user_id, created_at)`,
		},
	},
	{
		version: 2,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS llm_providers (
				id TEXT PRIMARY KEY,
				name TEXT NOT NULL,
				kind TEXT NOT NULL,
				base_url TEXT NOT NULL,
				api_key_enc TEXT NOT NULL DEFAULT '',
				models_json TEXT NOT NULL DEFAULT '[]',
				enabled INTEGER NOT NULL DEFAULT 1,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS threads (
				id TEXT PRIMARY KEY,
				user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
				title TEXT NOT NULL DEFAULT '',
				engine TEXT NOT NULL DEFAULT 'builtin',
				model TEXT NOT NULL DEFAULT '',
				template_id TEXT NOT NULL DEFAULT '',
				persona_id TEXT NOT NULL DEFAULT '',
				repo_url TEXT NOT NULL DEFAULT '',
				repo_branch TEXT NOT NULL DEFAULT '',
				ax_task_name TEXT NOT NULL DEFAULT '',
				sandbox_state TEXT NOT NULL DEFAULT 'cold',
				dirty_sync INTEGER NOT NULL DEFAULT 0,
				last_active_at TEXT NOT NULL,
				share_token TEXT UNIQUE,
				share_enabled INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_threads_user_updated ON threads(user_id, updated_at)`,
			`CREATE TABLE IF NOT EXISTS thread_messages (
				id TEXT PRIMARY KEY,
				thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
				role TEXT NOT NULL,
				content TEXT NOT NULL DEFAULT '',
				tool_calls_json TEXT NOT NULL DEFAULT '[]',
				tool_call_id TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT 'completed',
				model TEXT NOT NULL DEFAULT '',
				engine TEXT NOT NULL DEFAULT '',
				input_tokens INTEGER NOT NULL DEFAULT 0,
				output_tokens INTEGER NOT NULL DEFAULT 0,
				credits_charged INTEGER NOT NULL DEFAULT 0,
				duration_sec DOUBLE PRECISION NOT NULL DEFAULT 0,
				error TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				finished_at TEXT
			)`,
			`CREATE INDEX IF NOT EXISTS idx_thread_messages_thread_created ON thread_messages(thread_id, created_at)`,
			`CREATE TABLE IF NOT EXISTS thread_events (
				id TEXT PRIMARY KEY,
				thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
				message_id TEXT NOT NULL REFERENCES thread_messages(id) ON DELETE CASCADE,
				seq INTEGER NOT NULL,
				kind TEXT NOT NULL,
				payload_json TEXT NOT NULL DEFAULT '{}',
				created_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_thread_events_thread_seq ON thread_events(thread_id, seq)`,
		},
	},
	{
		version: 3,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS agents (
				id TEXT PRIMARY KEY,
				user_id TEXT REFERENCES users(id) ON DELETE CASCADE,
				slug TEXT NOT NULL,
				name TEXT NOT NULL,
				description TEXT NOT NULL DEFAULT '',
				system_prompt TEXT NOT NULL DEFAULT '',
				engine TEXT NOT NULL DEFAULT 'builtin',
				model TEXT NOT NULL DEFAULT '',
				ax_workspace TEXT NOT NULL DEFAULT '',
				ax_gateway TEXT NOT NULL DEFAULT '',
				tools_json TEXT NOT NULL DEFAULT '[]',
				cpu_limit TEXT NOT NULL DEFAULT '1',
				memory_limit TEXT NOT NULL DEFAULT '2Gi',
				is_system INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_agents_user ON agents(user_id)`,
			`ALTER TABLE threads ADD COLUMN agent_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE threads ADD COLUMN ax_workspace TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE threads ADD COLUMN ax_gateway TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE threads ADD COLUMN cpu_limit TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE threads ADD COLUMN memory_limit TEXT NOT NULL DEFAULT ''`,
		},
	},
}

// Migrate applies all pending schema migrations idempotently.
func (d *DB) Migrate(ctx context.Context) error {
	if _, err := d.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("db: create schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var count int
		err := d.QueryRowContext(ctx, d.Rebind(`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`), m.version).Scan(&count)
		if err != nil {
			return fmt.Errorf("db: check migration %d: %w", m.version, err)
		}
		if count > 0 {
			continue
		}

		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("db: begin migration %d: %w", m.version, err)
		}
		for _, stmt := range m.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("db: migration %d exec: %w", m.version, err)
			}
		}
		if _, err := tx.ExecContext(
			ctx,
			d.Rebind(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`),
			m.version,
			time.Now().UTC().Format(time.RFC3339Nano),
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("db: record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("db: commit migration %d: %w", m.version, err)
		}
	}
	return nil
}

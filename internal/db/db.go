package db

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"

	_ "modernc.org/sqlite"
)

// Store is the SQLite-backed persistence layer.
type Store struct {
	db *sql.DB
}

// Open opens (and creates if needed) the SQLite database and applies migrations.
func Open(path string) (*Store, error) {
	if path != "" {
		if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("database path must be a regular file")
		}
		// Check sidecars before sql.Open can follow them. SQLite creates WAL
		// and SHM files during open, so a pre-existing symlink must be rejected
		// before any connection is established.
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if info, err := os.Lstat(p); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return nil, fmt.Errorf("database sidecar must not be a symbolic link: %s", p)
				}
				if !info.Mode().IsRegular() {
					return nil, fmt.Errorf("database sidecar must be a regular file: %s", p)
				}
			}
		}
	}
	escaped := (&url.URL{Path: path}).EscapedPath()
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", escaped)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if path != "" {
		if err := os.Chmod(path, 0o600); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("restrict database file: %w", err)
		}
	}
	s := &Store{db: sqlDB}
	if err := s.migrate(); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if path != "" {
		// WAL and SHM files are created by SQLite with the process umask and
		// can contain session hashes and signing secrets. Refuse symlinks so a
		// writable data directory cannot redirect the chmod to a host file.
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if info, err := os.Lstat(p); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return nil, fmt.Errorf("database sidecar must not be a symbolic link: %s", p)
				}
				if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
					sqlDB.Close()
					return nil, fmt.Errorf("restrict database sidecar: %w", err)
				}
			}
		}
	}
	return s, nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the raw handle (used by tests).
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("migrate begin: %w", err)
	}
	defer tx.Rollback()
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'user',
			created_at INTEGER NOT NULL,
			last_login_at INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token_hash TEXT PRIMARY KEY,
			user_id INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS session_owners (
			session_id TEXT PRIMARY KEY,
			user_id INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			key_prefix TEXT NOT NULL,
			key_hash TEXT NOT NULL UNIQUE,
			permissions INTEGER NOT NULL DEFAULT 0,
			enabled INTEGER NOT NULL DEFAULT 1,
			last_used_at INTEGER,
			created_at INTEGER NOT NULL,
			FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS sandbox_meta (
			id TEXT PRIMARY KEY,
			image TEXT,
			network_mode TEXT,
			container_id TEXT,
			status TEXT,
			created_at INTEGER,
			last_used_at INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS jobs (
			id TEXT PRIMARY KEY,
			sandbox TEXT,
			command TEXT,
			status TEXT,
			exit_code INTEGER,
			created_at INTEGER,
			finished_at INTEGER,
			user_id INTEGER,
			key_id INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS audit_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER,
			key_id INTEGER,
			action TEXT NOT NULL,
			detail TEXT,
			ip TEXT,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_keys_user ON mcp_keys(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_logs(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_status_finished ON jobs(status, finished_at)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_sandbox_status ON jobs(sandbox, status)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_status_created ON jobs(status, created_at, id)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_finished_at ON jobs(finished_at) WHERE status != 'running'`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	for _, col := range []struct{ name, definition string }{
		{"user_id", "INTEGER"},
		{"key_id", "INTEGER"},
	} {
		if err := ensureColumn(tx, "jobs", col.name, col.definition); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_jobs_user_created ON jobs(user_id, created_at)`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return tx.Commit()
}

func ensureColumn(tx *sql.Tx, table, column, definition string) error {
	rows, err := tx.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, definition)); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

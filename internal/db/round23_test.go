package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestMigrateOldJobsSchemaBeforeUserIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE jobs (
		id TEXT PRIMARY KEY,
		sandbox TEXT,
		command TEXT,
		status TEXT,
		exit_code INTEGER,
		created_at INTEGER,
		finished_at INTEGER
	)`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open old database: %v", err)
	}
	defer store.Close()
	rows, err := store.DB().Query(`PRAGMA table_info(jobs)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	if !cols["user_id"] || !cols["key_id"] {
		t.Fatalf("missing migrated columns: %v", cols)
	}
	var idx int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_jobs_user_status','idx_jobs_user_finished','idx_jobs_user_created')`).Scan(&idx); err != nil {
		t.Fatal(err)
	}
	if idx != 3 {
		t.Fatalf("user job indexes = %d, want 3", idx)
	}
}

func TestRevokeUserCredentialsDeletesSessionsAndKeys(t *testing.T) {
	s := openTest(t)
	u, err := s.CreateUser("bob", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("session-hash", u.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateKey(u.ID, "k", "prefix", "key-hash", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeUserCredentials(u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession("session-hash"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session still exists: %v", err)
	}
	if _, err := s.GetKeyByHash("key-hash"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key still exists: %v", err)
	}
	if _, err := s.GetUserByID(u.ID); err != nil {
		t.Fatalf("account should remain until deletion: %v", err)
	}
}

package db

import (
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestUsers(t *testing.T) {
	s := openTest(t)
	n, err := s.CountUsers()
	if err != nil || n != 0 {
		t.Fatalf("count = %d, %v", n, err)
	}
	u, err := s.CreateUser("admin", "hash", "admin")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if u.ID == 0 {
		t.Fatal("expected id")
	}
	got, err := s.GetUserByUsername("admin")
	if err != nil || got.ID != u.ID {
		t.Fatalf("get: %v", err)
	}
	admins, err := s.CountAdmins()
	if err != nil || admins != 1 {
		t.Fatalf("admins = %d, %v", admins, err)
	}
	if err := s.UpdateUserRole(u.ID, "user"); err != nil {
		t.Fatalf("role: %v", err)
	}
	admins, _ = s.CountAdmins()
	if admins != 0 {
		t.Fatalf("admins = %d after demotion", admins)
	}
	if _, err := s.GetUserByID(999); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestSessions(t *testing.T) {
	s := openTest(t)
	u, _ := s.CreateUser("u", "h", "user")
	if err := s.CreateSession("hash1", u.ID, time.Hour); err != nil {
		t.Fatalf("create session: %v", err)
	}
	sess, err := s.GetSession("hash1")
	if err != nil || sess.UserID != u.ID {
		t.Fatalf("get session: %v", err)
	}
	if err := s.CreateSession("expired", u.ID, -time.Second); err != nil {
		t.Fatalf("create expired: %v", err)
	}
	if _, err := s.GetSession("expired"); err != ErrNotFound {
		t.Fatalf("expired session should be gone, got %v", err)
	}
	if err := s.DeleteSession("hash1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetSession("hash1"); err != ErrNotFound {
		t.Fatal("session should be deleted")
	}
}

func TestKeys(t *testing.T) {
	s := openTest(t)
	u, _ := s.CreateUser("u", "h", "user")
	k, err := s.CreateKey(u.ID, "test", "atm_prefix", "hashkey", 5)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	got, err := s.GetKeyByHash("hashkey")
	if err != nil || got.ID != k.ID {
		t.Fatalf("get by hash: %v", err)
	}
	if err := s.UpdateKeyPermissions(k.ID, 7); err != nil {
		t.Fatalf("perms: %v", err)
	}
	if err := s.SetKeyEnabled(k.ID, false); err != nil {
		t.Fatalf("enabled: %v", err)
	}
	got, _ = s.GetKeyByID(k.ID)
	if got.Permissions != 7 || got.Enabled {
		t.Fatalf("update not applied: %+v", got)
	}
	if err := s.DeleteKey(k.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetKeyByID(k.ID); err != ErrNotFound {
		t.Fatal("key should be deleted")
	}
}

func TestSettings(t *testing.T) {
	s := openTest(t)
	if v, err := s.GetSetting("missing", "def"); err != nil || v != "def" {
		t.Fatalf("get default = %q, %v", v, err)
	}
	if err := s.SetSetting("k", "v1"); err != nil {
		t.Fatalf("set: %v", err)
	}
	if err := s.SetSetting("k", "v2"); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if v, _ := s.GetSetting("k", ""); v != "v2" {
		t.Fatalf("get = %q", v)
	}
	all, err := s.AllSettings()
	if err != nil || all["k"] != "v2" {
		t.Fatalf("all = %v, %v", all, err)
	}
}

func TestJobsAndAudit(t *testing.T) {
	s := openTest(t)
	if err := s.CreateJob("job1", "default", "echo hi", 100, JobOwner{}); err != nil {
		t.Fatalf("create job: %v", err)
	}
	j, err := s.GetJob("job1")
	if err != nil || j.Status != "running" {
		t.Fatalf("get job: %+v %v", j, err)
	}
	if err := s.FinishJob("job1", 0, 200); err != nil {
		t.Fatalf("finish: %v", err)
	}
	j, _ = s.GetJob("job1")
	if j.Status != "finished" || j.ExitCode == nil || *j.ExitCode != 0 {
		t.Fatalf("job not finished: %+v", j)
	}
	if err := s.AddAudit(nil, nil, "login", "ok", "127.0.0.1"); err != nil {
		t.Fatalf("audit: %v", err)
	}
	logs, err := s.ListAudit(10, 0)
	if err != nil || len(logs) != 1 || logs[0].Action != "login" {
		t.Fatalf("logs = %v, %v", logs, err)
	}
}

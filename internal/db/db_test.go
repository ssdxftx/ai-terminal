package db

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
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
	if _, err := s.CreateUser("admin2", "h", "admin"); err != nil {
		t.Fatalf("create second admin: %v", err)
	}
	role := "user"
	if ok, err := s.UpdateUserAtomic(u.ID, &role, nil, false); err != nil || !ok {
		t.Fatalf("role: ok=%v err=%v", ok, err)
	}
	admins, _ = s.CountAdmins()
	if admins != 1 {
		t.Fatalf("admins = %d after demotion, want 1", admins)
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

func TestUpdateKeyAtomicMissing(t *testing.T) {
	s := openTest(t)
	name := "renamed"
	if err := s.UpdateKeyAtomic(999, &name, nil, nil); err != ErrNotFound {
		t.Fatalf("err = %v, want ErrNotFound", err)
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

func TestCountRunningJobsForUser(t *testing.T) {
	s := openTest(t)
	uid := int64(7)
	owner := JobOwner{UserID: &uid}
	if err := s.CreateJob("run-a", "default", "sleep 1", 100, owner); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateJob("run-b", "default", "sleep 2", 101, owner); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob("run-b", 0, 102); err != nil {
		t.Fatal(err)
	}
	n, err := s.CountRunningJobsForUser(uid)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("running jobs = %d, want 1", n)
	}
	all, err := s.CountJobsForUser(uid)
	if err != nil || all != 2 {
		t.Fatalf("all jobs = %d, %v, want 2", all, err)
	}
}

func TestListAuditBeforeKeyset(t *testing.T) {
	s := openTest(t)
	if err := s.AddAudit(nil, nil, "first", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAudit(nil, nil, "second", "", ""); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListAudit(10, 0)
	if err != nil || len(all) != 2 {
		t.Fatalf("audit = %v, %v", all, err)
	}
	older, err := s.ListAuditBefore(all[0].ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(older) != 1 || older[0].ID >= all[0].ID {
		t.Fatalf("older = %+v", older)
	}
}

func TestCreateJobLimited(t *testing.T) {
	s := openTest(t)
	uid := int64(9)
	owner := JobOwner{UserID: &uid}
	ok, err := s.CreateJobLimited("limited-a", "default", "sleep", 100, owner, 1, 10)
	if err != nil || !ok {
		t.Fatalf("first insert: ok=%v err=%v", ok, err)
	}
	ok, err = s.CreateJobLimited("limited-b", "default", "sleep", 101, owner, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("second insert should have been rejected")
	}
}

func TestCreateKeyLimited(t *testing.T) {
	s := openTest(t)
	user, err := s.CreateUser("key-owner", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	key, ok, err := s.CreateKeyLimited(user.ID, "one", "prefix-1", "hash-1", 0, 1)
	if err != nil || !ok || key == nil {
		t.Fatalf("first key: key=%+v ok=%v err=%v", key, ok, err)
	}
	key, ok, err = s.CreateKeyLimited(user.ID, "two", "prefix-2", "hash-2", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if ok || key != nil {
		t.Fatalf("second key should have been rejected: %+v %v", key, ok)
	}
}

func TestCreateJobLimitedGlobalCountExcludesFinished(t *testing.T) {
	s := openTest(t)
	uid := int64(11)
	owner := JobOwner{UserID: &uid}
	ok, err := s.CreateJobLimited("done", "default", "true", 100, owner, 10, 1)
	if err != nil || !ok {
		t.Fatalf("first insert: ok=%v err=%v", ok, err)
	}
	if err := s.FinishJob("done", 0, 101); err != nil {
		t.Fatal(err)
	}
	ok, err = s.CreateJobLimited("next", "default", "true", 102, owner, 10, 1)
	if err != nil || !ok {
		t.Fatalf("finished history must not consume global running quota: ok=%v err=%v", ok, err)
	}
}

func TestCreateFirstUserIsAtomic(t *testing.T) {
	s := openTest(t)
	first, created, err := s.CreateFirstUser("admin", "hash")
	if err != nil || !created || first.Role != "admin" {
		t.Fatalf("first user: %+v created=%v err=%v", first, created, err)
	}
	second, created, err := s.CreateFirstUser("other", "hash2")
	if err != nil {
		t.Fatal(err)
	}
	if created || second != nil {
		t.Fatalf("second first-admin insert should not succeed: %+v", second)
	}
	n, err := s.CountAdmins()
	if err != nil || n != 1 {
		t.Fatalf("admins = %d, %v, want 1", n, err)
	}
}

func TestUpdateUserAtomicCannotDemoteLastAdmin(t *testing.T) {
	s := openTest(t)
	a, _ := s.CreateUser("a", "h", "admin")
	b, _ := s.CreateUser("b", "h", "admin")
	role := "user"
	ok, err := s.UpdateUserAtomic(a.ID, &role, nil, false)
	if err != nil || !ok {
		t.Fatalf("first demotion: ok=%v err=%v", ok, err)
	}
	ok, err = s.UpdateUserAtomic(b.ID, &role, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("second demotion would remove the last admin")
	}
	admins, _ := s.CountAdmins()
	if admins != 1 {
		t.Fatalf("admins = %d, want 1", admins)
	}
}

func TestOpenRejectsSymlinkSidecarBeforeOpening(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path+"-wal"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("expected symlink WAL sidecar to be rejected")
	}
}

func TestListJobIDsForUserHasNoHiddenPageLimit(t *testing.T) {
	s := openTest(t)
	u, err := s.CreateUser("jobs", "h", "user")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1005; i++ {
		if err := s.CreateJob("job-"+strconv.Itoa(i), "default", "true", int64(i), JobOwner{UserID: &u.ID}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := s.ListJobIDsForUser(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1005 {
		t.Fatalf("ids = %d, want 1005", len(ids))
	}
}

func TestCreateSessionForPasswordRejectsStaleHash(t *testing.T) {
	s := openTest(t)
	u, err := s.CreateUser("alice", "hash-old", "user")
	if err != nil {
		t.Fatal(err)
	}
	err = s.CreateSessionForPassword("session", u.ID, "hash-new", time.Hour)
	if !errors.Is(err, ErrCredentialChanged) {
		t.Fatalf("err = %v, want ErrCredentialChanged", err)
	}
	if err := s.CreateSessionForPassword("session2", u.ID, "hash-old", time.Hour); err != nil {
		t.Fatalf("valid hash: %v", err)
	}
}

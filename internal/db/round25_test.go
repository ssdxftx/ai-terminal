package db

import "testing"

func TestUpsertSandboxRefreshesCreatedAt(t *testing.T) {
	s := openTest(t)
	first := &SandboxMeta{ID: "default", Image: "a", NetworkMode: "none", ContainerID: "one", Status: "running", CreatedAt: 100, LastUsedAt: 100}
	if err := s.UpsertSandbox(first); err != nil {
		t.Fatal(err)
	}
	second := &SandboxMeta{ID: first.ID, Image: "a", NetworkMode: "none", ContainerID: "two", Status: "running", CreatedAt: 200, LastUsedAt: 200}
	if err := s.UpsertSandbox(second); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSandbox(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CreatedAt != 200 || got.ContainerID != "two" {
		t.Fatalf("metadata = %+v", got)
	}
}

func TestListSessionOwnersBefore(t *testing.T) {
	s := openTest(t)
	if err := s.SetSessionOwner("old-session", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE session_owners SET updated_at = 10 WHERE session_id = 'old-session'`); err != nil {
		t.Fatal(err)
	}
	ids, err := s.ListSessionOwnersBefore(100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "old-session" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestJobRuntimeFileRecords(t *testing.T) {
	s := openTest(t)
	if err := s.CreateJob("job-inode", "default", "true", 1, JobOwner{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetJobRuntimeFile("job-inode", ".log", 5, 99); err != nil {
		t.Fatal(err)
	}
	records, err := s.ListJobRuntimeFiles()
	if err != nil {
		t.Fatal(err)
	}
	rec := records["job-inode"][".log"]
	if rec.Dev != 5 || rec.Ino != 99 {
		t.Fatalf("record = %+v", rec)
	}
	if err := s.DeleteJob("job-inode"); err != nil {
		t.Fatal(err)
	}
	records, err = s.ListJobRuntimeFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("runtime file records not deleted: %v", records)
	}
}

package sandbox

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

type blockingReader struct {
	started chan struct{}
	release chan struct{}
	sent    bool
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		close(r.started)
		<-r.release
		if len(p) > 0 {
			p[0] = 'x'
			return 1, nil
		}
	}
	return 0, io.EOF
}

func TestResetWaitsForInFlightWorkspaceWrite(t *testing.T) {
	m := newLocalTestManager(t)
	reader := &blockingReader{started: make(chan struct{}), release: make(chan struct{})}
	writeDone := make(chan error, 1)
	go func() {
		_, err := m.WriteFileFromContext(context.Background(), "race.bin", reader, 1<<20)
		writeDone <- err
	}()
	<-reader.started
	resetDone := make(chan error, 1)
	go func() { resetDone <- m.Reset(context.Background(), true) }()
	select {
	case err := <-resetDone:
		t.Fatalf("reset completed while write held lifecycle lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(reader.release)
	if err := <-writeDone; err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case err := <-resetDone:
		if err != nil {
			t.Fatalf("reset: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reset did not finish after write released")
	}
	if _, err := os.Stat(filepath.Join(m.cfg.SandboxWorkspace, "race.bin")); !os.IsNotExist(err) {
		t.Fatalf("concurrent write survived wipe: %v", err)
	}
}

func TestSearchLongLinesConsumeByteBudget(t *testing.T) {
	m := newTestManager(t)
	long := strings.Repeat("x", 64)
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, name), []byte(long), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, "needle.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	limits := searchLimits{totalBytes: 100, files: 10, entries: 100, lineBytes: 16}
	hits, truncated, err := m.search(context.Background(), ".", "needle", "", true, 10, limits)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(hits) != 0 {
		t.Fatalf("long-line files bypassed byte budget: truncated=%v hits=%+v", truncated, hits)
	}
}

func TestUserLifecycleGateMapReleased(t *testing.T) {
	m := &Manager{}
	releaseOp, err := m.beginUserOperation(42)
	if err != nil {
		t.Fatal(err)
	}
	if m.userLifecycle[42] == nil {
		t.Fatal("operation gate was not created")
	}
	releaseOp()
	if _, ok := m.userLifecycle[42]; ok {
		t.Fatal("operation gate remained in map after release")
	}
	release := m.BeginUserLifecycle(43)
	if m.userLifecycle[43] == nil {
		t.Fatal("lifecycle gate was not created")
	}
	release()
	if _, ok := m.userLifecycle[43]; ok {
		t.Fatal("lifecycle gate remained in map after release")
	}
}

func TestWorkspaceWriteTempManifestCleanup(t *testing.T) {
	m := newLocalTestManager(t)
	ws := m.cfg.SandboxWorkspace
	dead := filepath.Join(ws, ".at-write-dead")
	user := filepath.Join(ws, ".at-write-user")
	if err := os.WriteFile(dead, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(user, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRuntime("tmp/.at-write-manifest-dead", []byte(".at-write-dead"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.cleanupWorkspaceWriteTempManifests(context.Background())
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("manifested temp file survived cleanup: %v", err)
	}
	if _, err := os.Stat(user); err != nil {
		t.Fatalf("user file with matching prefix was removed: %v", err)
	}
	if _, err := m.readRuntimeLimit("tmp/.at-write-manifest-dead", 64); err == nil {
		t.Fatal("manifest was not removed")
	}
}

func TestImageExistsCanceledContextDoesNotCache(t *testing.T) {
	cli, err := client.NewClientWithOpts(client.WithHost("unix:///nonexistent-ai-terminal-test.sock"), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := &Manager{cfg: &config.Config{SandboxImage: "missing:test"}, runtimeMode: "docker"}
	m.cli.Store(cli)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if m.ImageExists(ctx) {
		t.Fatal("canceled context reported image exists")
	}
	m.imageMu.Lock()
	checked := m.imageChecked
	m.imageMu.Unlock()
	if !checked.IsZero() {
		t.Fatal("canceled request poisoned image cache")
	}
}

func TestFinalizeJobDoesNotOverwriteKilledStatus(t *testing.T) {
	m := newLocalTestManager(t)
	id := "finalize-race"
	owner := db.JobOwner{UserID: func() *int64 { v := int64(1); return &v }()}
	if err := m.store.CreateJob(id, DefaultID, "true", time.Now().Unix(), owner); err != nil {
		t.Fatal(err)
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := m.store.SetJobFinished(id, "killed", -1, time.Now().Unix()); err != nil || !ok {
		t.Fatalf("mark killed: ok=%v err=%v", ok, err)
	}
	if m.finalizeJob(context.Background(), job, "finished", 0, time.Now().Unix()) {
		t.Fatal("finalizeJob reported success for an already terminal job")
	}
	got, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "killed" {
		t.Fatalf("status = %q, want killed", got.Status)
	}
}

func TestFinalizeJobKeepsRunningWhenDBUpdateFails(t *testing.T) {
	m := newLocalTestManager(t)
	id := "finalize-dberr"
	if err := m.store.CreateJob(id, DefaultID, "true", time.Now().Unix(), db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.Close(); err != nil {
		t.Fatal(err)
	}
	if m.finalizeJob(context.Background(), job, "finished", 0, time.Now().Unix()) {
		t.Fatal("finalizeJob reported success after database failure")
	}
}

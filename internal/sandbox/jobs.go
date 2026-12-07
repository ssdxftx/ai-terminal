package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

const runtimeContainerDir = "/run/ai-terminal"

var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// JobAccess identifies who is allowed to inspect or terminate a job.
type JobAccess struct {
	UserID int64
	KeyID  *int64
	Admin  bool
}

// JobView is the panel/MCP representation of a background job.
type JobView struct {
	ID         string `json:"id"`
	Command    string `json:"command"`
	Status     string `json:"status"`
	ExitCode   *int64 `json:"exit_code"`
	CreatedAt  int64  `json:"created_at"`
	FinishedAt *int64 `json:"finished_at"`
	Output     string `json:"output"`
	Truncated  bool   `json:"truncated"`
}

func (a JobAccess) canSee(job *db.Job) bool {
	if a.Admin {
		return true
	}
	return job.UserID != nil && *job.UserID == a.UserID
}

func (a JobAccess) owner() db.JobOwner {
	id := a.UserID
	return db.JobOwner{UserID: &id, KeyID: a.KeyID}
}

// StartBackground writes a wrapper script and launches it detached.
func (m *Manager) StartBackground(ctx context.Context, command string, access JobAccess) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", errors.New("command is empty")
	}
	meta, err := m.Ensure(ctx)
	if err != nil {
		return "", err
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		return "", err
	}
	id, err := auth.RandomID(12)
	if err != nil {
		return "", err
	}
	script := "#!/bin/sh\n(\n" + command + "\n)\nprintf '%s' \"$?\" > " +
		runtimeContainerDir + "/jobs/" + id + ".exit\n"
	if err := m.writeRuntime("jobs/"+id+".sh", []byte(script), 0o755); err != nil {
		return "", err
	}

	wrapper := fmt.Sprintf(
		"setsid sh %s/jobs/%s.sh > %s/jobs/%s.log 2>&1 < /dev/null & echo $! > %s/jobs/%s.pid",
		runtimeContainerDir, id, runtimeContainerDir, id, runtimeContainerDir, id)
	if _, code, err := m.execRaw(ctx, meta.ContainerID, []string{"sh", "-c", wrapper}); err != nil {
		return "", err
	} else if code != 0 {
		return "", fmt.Errorf("failed to start background job (exit %d)", code)
	}

	if err := m.store.CreateJob(id, DefaultID, command, time.Now().Unix(), access.owner()); err != nil {
		return "", err
	}
	m.touch()
	return id, nil
}

// JobStatus returns a job view, refreshing its state from the sandbox files.
func (m *Manager) JobStatus(ctx context.Context, id string) (*JobView, error) {
	if !jobIDPattern.MatchString(id) {
		return nil, db.ErrNotFound
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		return nil, err
	}
	return m.refreshJob(ctx, job)
}

func (m *Manager) refreshJob(ctx context.Context, job *db.Job) (*JobView, error) {
	id := job.ID
	if job.Status == "running" {
		if b, err := m.readRuntime("jobs/" + id + ".exit"); err == nil {
			code, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
			if perr == nil {
				now := time.Now().Unix()
				_ = m.store.FinishJob(id, code, now)
				job.Status = "finished"
				job.ExitCode = &code
				job.FinishedAt = &now
			}
		} else if m.jobGone(ctx, id, job) {
			code := int64(-1)
			now := time.Now().Unix()
			_ = m.store.SetJobFinished(id, "failed", code, now)
			job.Status = "failed"
			job.ExitCode = &code
			job.FinishedAt = &now
		}
	}
	out, truncated := m.readTailRuntime("jobs/"+id+".log", 8000)
	m.touch()
	return &JobView{
		ID: job.ID, Command: job.Command, Status: job.Status, ExitCode: job.ExitCode,
		CreatedAt: job.CreatedAt, FinishedAt: job.FinishedAt, Output: out, Truncated: truncated,
	}, nil
}

// JobStatusFor returns a job only when the caller owns it or is an administrator.
func (m *Manager) JobStatusFor(ctx context.Context, id string, access JobAccess) (*JobView, error) {
	job, err := m.store.GetJob(id)
	if err != nil {
		return nil, err
	}
	if !access.canSee(job) {
		return nil, db.ErrNotFound
	}
	return m.JobStatus(ctx, id)
}

func (m *Manager) jobGone(ctx context.Context, id string, job *db.Job) bool {
	if m.cli == nil || time.Since(time.Unix(job.CreatedAt, 0)) < time.Minute {
		return false
	}
	b, err := m.readRuntime("jobs/" + id + ".pid")
	if err != nil {
		return true
	}
	pid, err := parsePID(string(b))
	if err != nil {
		return true
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := m.execRaw(checkCtx, meta.ContainerID, []string{"sh", "-c", fmt.Sprintf("kill -0 %d", pid)})
	return err == nil && code != 0
}

func parsePID(raw string) (int, error) {
	pid, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	return pid, nil
}

// JobKill terminates a running background job.
func (m *Manager) JobKill(ctx context.Context, id string) error {
	if !jobIDPattern.MatchString(id) {
		return db.ErrNotFound
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		return err
	}
	return m.killJob(ctx, id, job)
}

// JobKillFor terminates a job only when the caller owns it or is an administrator.
func (m *Manager) JobKillFor(ctx context.Context, id string, access JobAccess) error {
	if !jobIDPattern.MatchString(id) {
		return db.ErrNotFound
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		return err
	}
	if !access.canSee(job) {
		return db.ErrNotFound
	}
	return m.killJob(ctx, id, job)
}

func (m *Manager) killJob(ctx context.Context, id string, job *db.Job) error {
	if job.Status != "running" {
		return nil
	}
	pidBytes, err := m.readRuntime("jobs/" + id + ".pid")
	if err == nil {
		if pid, perr := parsePID(string(pidBytes)); perr == nil {
			if meta, e := m.store.GetSandbox(DefaultID); e == nil && meta.ContainerID != "" {
				killCmd := fmt.Sprintf("kill -TERM -%d 2>/dev/null || kill -TERM %d 2>/dev/null || true", pid, pid)
				_, _, _ = m.execRaw(ctx, meta.ContainerID, []string{"sh", "-c", killCmd})
			}
		}
	}
	now := time.Now().Unix()
	_ = m.store.SetJobFinished(id, "killed", -1, now)
	m.touch()
	return nil
}

// ListJobs returns recent jobs for administrators and cleanup.
func (m *Manager) ListJobs(ctx context.Context, limit int) ([]*JobView, error) {
	jobs, err := m.store.ListJobs(limit)
	if err != nil {
		return nil, err
	}
	return m.enrichJobs(ctx, jobs), nil
}

// ListJobsFor returns recent jobs owned by the caller.
func (m *Manager) ListJobsFor(ctx context.Context, access JobAccess, limit int) ([]*JobView, error) {
	var (
		jobs []*db.Job
		err  error
	)
	if access.Admin {
		jobs, err = m.store.ListJobs(limit)
	} else {
		jobs, err = m.store.ListJobsForUser(access.UserID, limit)
	}
	if err != nil {
		return nil, err
	}
	return m.enrichJobs(ctx, jobs), nil
}

func (m *Manager) enrichJobs(ctx context.Context, jobs []*db.Job) []*JobView {
	out := make([]*JobView, 0, len(jobs))
	for _, j := range jobs {
		v, err := m.refreshJob(ctx, j)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

// CleanupJobs deletes finished jobs older than olderThan and their files.
func (m *Manager) CleanupJobs(olderThan time.Duration) (int, error) {
	cutoff := time.Now().Add(-olderThan).Unix()
	jobs, err := m.store.ListJobs(200)
	if err != nil {
		return 0, err
	}
	root, rootErr := m.openRuntimeRoot()
	if rootErr == nil {
		defer root.Close()
	}
	removed := 0
	for _, j := range jobs {
		if j.Status == "running" || j.FinishedAt == nil || *j.FinishedAt >= cutoff {
			continue
		}
		if err := m.store.DeleteJob(j.ID); err != nil {
			continue
		}
		if rootErr == nil {
			for _, ext := range []string{".sh", ".log", ".exit", ".pid"} {
				_ = root.Remove(filepath.Join("jobs", j.ID+ext))
			}
		}
		removed++
	}
	return removed, nil
}

func (m *Manager) readTailRuntime(name string, n int64) (string, bool) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return "", false
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		return "", false
	}
	defer f.Close()
	return readTailFile(f, n)
}

func readTailFile(f *os.File, n int64) (string, bool) {
	st, err := f.Stat()
	if err != nil {
		return "", false
	}
	size := st.Size()
	truncated := false
	offset := int64(0)
	if size > n {
		offset = size - n
		truncated = true
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", truncated
	}
	buf := make([]byte, size-offset)
	if _, err := io.ReadFull(f, buf); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return string(buf), truncated
	}
	return string(buf), truncated
}

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
)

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

func (m *Manager) jobsDir() string {
	return filepath.Join(m.cfg.SandboxWorkspace, ".jobs")
}

// StartBackground writes a wrapper script and launches it detached.
func (m *Manager) StartBackground(ctx context.Context, command string) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", errors.New("command is empty")
	}
	meta, err := m.Ensure(ctx)
	if err != nil {
		return "", err
	}
	id, err := auth.RandomID(12)
	if err != nil {
		return "", err
	}
	dir := m.jobsDir()
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return "", err
	}
	script := "#!/bin/sh\n" + command + "\nprintf '%s' \"$?\" > /workspace/.jobs/" + id + ".exit\n"
	if err := os.WriteFile(filepath.Join(dir, id+".sh"), []byte(script), 0o777); err != nil {
		return "", err
	}

	wrapper := fmt.Sprintf(
		"setsid sh /workspace/.jobs/%s.sh > /workspace/.jobs/%s.log 2>&1 < /dev/null & echo $! > /workspace/.jobs/%s.pid",
		id, id, id)
	if _, code, err := m.execRaw(ctx, meta.ContainerID, []string{"sh", "-c", wrapper}); err != nil {
		return "", err
	} else if code != 0 {
		return "", fmt.Errorf("failed to start background job (exit %d)", code)
	}

	if err := m.store.CreateJob(id, DefaultID, command, time.Now().Unix()); err != nil {
		return "", err
	}
	m.touch()
	return id, nil
}

// JobStatus returns a job view, refreshing its state from the sandbox files.
func (m *Manager) JobStatus(ctx context.Context, id string) (*JobView, error) {
	job, err := m.store.GetJob(id)
	if err != nil {
		return nil, err
	}
	if job.Status == "running" {
		exitPath := filepath.Join(m.jobsDir(), id+".exit")
		if b, err := os.ReadFile(exitPath); err == nil {
			code, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
			if perr == nil {
				now := time.Now().Unix()
				_ = m.store.FinishJob(id, code, now)
				job.Status = "finished"
				job.ExitCode = &code
				job.FinishedAt = &now
			}
		}
	}
	out, truncated := readTail(filepath.Join(m.jobsDir(), id+".log"), 8000)
	return &JobView{
		ID: job.ID, Command: job.Command, Status: job.Status, ExitCode: job.ExitCode,
		CreatedAt: job.CreatedAt, FinishedAt: job.FinishedAt, Output: out, Truncated: truncated,
	}, nil
}

// JobKill terminates a running background job.
func (m *Manager) JobKill(ctx context.Context, id string) error {
	job, err := m.store.GetJob(id)
	if err != nil {
		return err
	}
	if job.Status != "running" {
		return nil
	}
	pidBytes, err := os.ReadFile(filepath.Join(m.jobsDir(), id+".pid"))
	if err == nil {
		pid := strings.TrimSpace(string(pidBytes))
		if pid != "" {
			if meta, e := m.store.GetSandbox(DefaultID); e == nil && meta.ContainerID != "" {
				killCmd := fmt.Sprintf("kill -TERM -%s 2>/dev/null || kill -TERM %s 2>/dev/null || true", pid, pid)
				_, _, _ = m.execRaw(ctx, meta.ContainerID, []string{"sh", "-c", killCmd})
			}
		}
	}
	now := time.Now().Unix()
	_ = m.store.SetJobFinished(id, "killed", -1, now)
	return nil
}

// ListJobs returns recent jobs enriched with live status.
func (m *Manager) ListJobs(ctx context.Context, limit int) ([]*JobView, error) {
	jobs, err := m.store.ListJobs(limit)
	if err != nil {
		return nil, err
	}
	out := make([]*JobView, 0, len(jobs))
	for _, j := range jobs {
		v, err := m.JobStatus(ctx, j.ID)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// CleanupJobs deletes finished jobs older than olderThan and their files.
func (m *Manager) CleanupJobs(olderThan time.Duration) (int, error) {
	cutoff := time.Now().Add(-olderThan).Unix()
	jobs, err := m.store.ListJobs(200)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, j := range jobs {
		if j.Status == "running" || j.FinishedAt == nil || *j.FinishedAt >= cutoff {
			continue
		}
		if err := m.store.DeleteJob(j.ID); err != nil {
			continue
		}
		for _, ext := range []string{".sh", ".log", ".exit", ".pid"} {
			_ = os.Remove(filepath.Join(m.jobsDir(), j.ID+ext))
		}
		removed++
	}
	return removed, nil
}

func readTail(path string, n int64) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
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
	if _, err := f.Seek(offset, 0); err != nil {
		return "", truncated
	}
	buf := make([]byte, size-offset)
	if _, err := io.ReadFull(f, buf); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return string(buf), truncated
	}
	return string(buf), truncated
}

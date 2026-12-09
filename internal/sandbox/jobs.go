package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

const (
	runtimeContainerDir = "/run/ai-terminal"
	// maxJobLogBytes caps a background job's log file. The wrapper keeps
	// draining the command's output after the cap so the process is never
	// killed by SIGPIPE; only the first bytes are persisted.
	maxJobLogBytes      = 8 << 20
	maxJobCommandBytes  = 64 << 10
	maxJobsStorageBytes = 1 << 30
	maxJobsPerUser      = 100
	maxJobsTotal        = 1000
)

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
	if len(command) > maxJobCommandBytes {
		return "", fmt.Errorf("command exceeds %d bytes", maxJobCommandBytes)
	}
	if err := m.checkJobQuota(access.UserID); err != nil {
		return "", err
	}
	m.lifecycle.RLock()
	meta, err := m.Ensure(ctx)
	if err == nil {
		m.beginActivity()
	}
	m.lifecycle.RUnlock()
	if err != nil {
		return "", err
	}
	defer m.endActivity()
	if err := m.ensureRuntimeDirs(); err != nil {
		return "", err
	}
	id, err := auth.RandomID(12)
	if err != nil {
		return "", err
	}
	m.jobQuotaMu.Lock()
	if err := m.checkJobQuota(access.UserID); err != nil {
		m.jobQuotaMu.Unlock()
		return "", err
	}
	created, err := m.store.CreateJobLimited(id, DefaultID, command, time.Now().Unix(), access.owner(), maxJobsPerUser, maxJobsTotal)
	m.jobQuotaMu.Unlock()
	if err != nil {
		return "", err
	}
	if !created {
		return "", errors.New("job quota exceeded; retry after old jobs finish")
	}
	runtimeDir := m.runtimeExecDir()
	script := "#!/bin/sh\n(\n" + command + "\n)\nprintf '%s' \"$?\" > " +
		shellQuote(runtimeDir+"/jobs/"+id+".exit") + "\n"
	reserve := int64(len(script)) + maxJobLogBytes
	if err := m.reserveJobStorage(id, reserve); err != nil {
		_ = m.store.DeleteJob(id)
		return "", err
	}
	started := false
	defer func() {
		if !started {
			m.releaseJobStorage(id)
		}
	}()
	if err := m.writeRuntime("jobs/"+id+".sh", []byte(script), 0o755); err != nil {
		_ = m.store.DeleteJob(id)
		return "", err
	}

	inner := fmt.Sprintf(
		"sh %s 2>&1 | { head -c %d; cat >/dev/null; } >> %s",
		shellQuote(runtimeDir+"/jobs/"+id+".sh"), maxJobLogBytes, shellQuote(runtimeDir+"/jobs/"+id+".log"))
	wrapper := fmt.Sprintf(
		"setsid sh -c '%s' >/dev/null 2>&1 < /dev/null & echo $! > %s",
		strings.ReplaceAll(inner, "'", `'\''`), shellQuote(runtimeDir+"/jobs/"+id+".pid"))

	// Launch with a detached context: once the wrapper has started, a
	// canceled request must not make the caller delete a live job.
	launchCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, code, err := m.execRaw(launchCtx, meta.ContainerID, []string{"sh", "-c", wrapper}); err != nil {
		if m.jobStarted(context.WithoutCancel(launchCtx), meta.ContainerID, id) {
			started = true
			m.touch()
			return id, nil
		}
		_ = m.store.DeleteJob(id)
		m.removeJobFiles(id)
		return "", err
	} else if code != 0 {
		if m.jobStarted(context.WithoutCancel(launchCtx), meta.ContainerID, id) {
			started = true
			m.touch()
			return id, nil
		}
		_ = m.store.DeleteJob(id)
		m.removeJobFiles(id)
		return "", fmt.Errorf("failed to start background job (exit %d)", code)
	}
	started = true
	m.touch()
	return id, nil
}

// jobsStorageUsage returns the total size of files under the jobs runtime
// directory. It intentionally counts only regular files.
func (m *Manager) jobsStorageUsage() (int64, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var total int64
	err = fs.WalkDir(root.FS(), "jobs", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func (m *Manager) reserveJobStorage(id string, size int64) error {
	if size <= 0 || size > maxJobsStorageBytes {
		return errors.New("job runtime storage limit exceeded")
	}
	m.jobStorageMu.Lock()
	defer m.jobStorageMu.Unlock()
	usage, err := m.jobsStorageUsage()
	if err != nil {
		return err
	}
	if usage+m.jobStorageReserved+size > maxJobsStorageBytes {
		return errors.New("job runtime storage limit exceeded")
	}
	if m.jobStorage == nil {
		m.jobStorage = make(map[string]int64)
	}
	if old, ok := m.jobStorage[id]; ok {
		m.jobStorageReserved -= old
	}
	m.jobStorage[id] = size
	m.jobStorageReserved += size
	return nil
}

func (m *Manager) releaseJobStorage(id string) {
	m.jobStorageMu.Lock()
	if size, ok := m.jobStorage[id]; ok {
		m.jobStorageReserved -= size
		delete(m.jobStorage, id)
	}
	m.jobStorageMu.Unlock()
}

func (m *Manager) resetJobStorage() {
	m.jobStorageMu.Lock()
	m.jobStorage = nil
	m.jobStorageReserved = 0
	m.jobStorageMu.Unlock()
}

func (m *Manager) checkJobQuota(userID int64) error {
	if userID != 0 {
		n, err := m.store.CountRunningJobsForUser(userID)
		if err != nil {
			return err
		}
		if n >= maxJobsPerUser {
			return fmt.Errorf("too many running background jobs for this user (max %d)", maxJobsPerUser)
		}
	}
	n, err := m.store.CountJobs()
	if err != nil {
		return err
	}
	if n >= maxJobsTotal {
		return fmt.Errorf("too many background jobs (max %d); clean up old jobs first", maxJobsTotal)
	}
	return nil
}

// jobStarted reports whether the wrapper left either an exit marker or a live
// pid behind, which means the background command actually started.
func (m *Manager) jobStarted(ctx context.Context, containerID, id string) bool {
	if _, err := m.readRuntimeLimit("jobs/"+id+".exit", 64); err == nil {
		return true
	}
	b, err := m.readRuntimeLimit("jobs/"+id+".pid", 64)
	if err != nil {
		return false
	}
	pid, err := parsePID(string(b))
	if err != nil {
		return false
	}
	ok, _ := m.jobPIDMatches(ctx, containerID, id, pid)
	return ok
}

// jobPIDMatches verifies that pid still belongs to this job's wrapper. A job
// can die without writing .exit, after which the container may reuse its PID.
func (m *Manager) jobPIDMatches(ctx context.Context, containerID, id string, pid int) (bool, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	script := fmt.Sprintf(`p=%d
id='%s'
kill -0 "$p" 2>/dev/null || exit 1
cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || exit 1
case "$cmd" in
  *"jobs/$id.sh"*) exit 0 ;;
esac
exit 1`, pid, id)
	_, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", script})
	if err != nil {
		return false, err
	}
	return code == 0, nil
}

// jobStatus returns a job view, refreshing its state from the sandbox files.
func (m *Manager) jobStatus(ctx context.Context, id string) (*JobView, error) {
	if !jobIDPattern.MatchString(id) {
		return nil, db.ErrNotFound
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		return nil, err
	}
	return m.refreshJob(ctx, job, true)
}

func (m *Manager) refreshJob(ctx context.Context, job *db.Job, probeGone bool) (*JobView, error) {
	m.refreshJobState(ctx, job, probeGone)
	out, truncated := m.readTailRuntime("jobs/"+job.ID+".log", 8000)
	if job.Status == "running" {
		m.touch()
	}
	return &JobView{
		ID: job.ID, Command: job.Command, Status: job.Status, ExitCode: job.ExitCode,
		CreatedAt: job.CreatedAt, FinishedAt: job.FinishedAt, Output: out, Truncated: truncated,
	}, nil
}

// refreshJobState updates a running job without touching the idle timestamp so
// the background reconciler does not keep the sandbox awake forever. List
// views skip the liveness probe: it costs an exec per running job, and the
// background reconciler will mark genuinely dead jobs within a minute.
func (m *Manager) refreshJobState(ctx context.Context, job *db.Job, probeGone bool) {
	if job.Status != "running" {
		return
	}
	id := job.ID
	if b, err := m.readRuntimeLimit("jobs/"+id+".exit", 64); err == nil {
		code, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if perr == nil {
			now := time.Now().Unix()
			_ = m.store.FinishJob(id, code, now)
			m.releaseJobStorage(id)
			job.Status = "finished"
			job.ExitCode = &code
			job.FinishedAt = &now
			return
		}
	} else if errors.Is(err, ErrNotRegular) || errors.Is(err, ErrFileTooBig) {
		now := time.Now().Unix()
		code := int64(-1)
		_ = m.store.SetJobFinished(id, "failed", code, now)
		m.releaseJobStorage(id)
		job.Status = "failed"
		job.ExitCode = &code
		job.FinishedAt = &now
		return
	}
	if probeGone && m.jobGone(ctx, id, job) {
		code := int64(-1)
		now := time.Now().Unix()
		_ = m.store.SetJobFinished(id, "failed", code, now)
		m.releaseJobStorage(id)
		job.Status = "failed"
		job.ExitCode = &code
		job.FinishedAt = &now
	}
}

// RefreshRunningJobs reconciles all running jobs from their runtime state.
func (m *Manager) RefreshRunningJobs(ctx context.Context) {
	const pageSize = 500
	var (
		cursorTime int64
		cursorID   string
	)
	for {
		jobs, err := m.store.ListRunningJobsAfter(cursorTime, cursorID, pageSize)
		if err != nil {
			return
		}
		for _, j := range jobs {
			m.refreshJobState(ctx, j, true)
		}
		if len(jobs) < pageSize {
			return
		}
		last := jobs[len(jobs)-1]
		cursorTime, cursorID = last.CreatedAt, last.ID
	}
}

// StartJobCleaner periodically removes old terminal jobs so their database
// rows and runtime files cannot grow without bound.
func (m *Manager) StartJobCleaner(ctx context.Context, olderThan time.Duration) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		_, _ = m.CleanupJobs(olderThan)
		_ = m.CleanupOrphanSessions(ctx, 24*time.Hour)
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = m.CleanupJobs(olderThan)
				_ = m.CleanupOrphanSessions(ctx, 24*time.Hour)
			}
		}
	}()
}

// StartJobReconciler periodically reconciles jobs that are no longer polled by
// clients, so stale running rows cannot block idle reclaim forever.
func (m *Manager) StartJobReconciler(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.RefreshRunningJobs(ctx)
			}
		}
	}()
}

// JobStatusFor returns a job only when the caller owns it or is an administrator.
func (m *Manager) JobStatusFor(ctx context.Context, id string, access JobAccess) (*JobView, error) {
	if !jobIDPattern.MatchString(id) {
		return nil, db.ErrNotFound
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		return nil, err
	}
	if !access.canSee(job) {
		return nil, db.ErrNotFound
	}
	return m.refreshJob(ctx, job, true)
}

func (m *Manager) jobGone(ctx context.Context, id string, job *db.Job) bool {
	if (!m.isLocal() && m.docker() == nil) || time.Since(time.Unix(job.CreatedAt, 0)) < time.Minute {
		return false
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	b, err := m.readRuntimeLimit("jobs/"+id+".pid", 64)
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
	ok, err := m.jobPIDMatches(ctx, meta.ContainerID, id, pid)
	if err != nil {
		return false
	}
	return !ok
}

func parsePID(raw string) (int, error) {
	pid, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	return pid, nil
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
		m.releaseJobStorage(id)
		return nil
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	pidBytes, pidErr := m.readRuntimeLimit("jobs/"+id+".pid", 64)
	var pid int
	if pidErr == nil {
		pid, pidErr = parsePID(string(pidBytes))
	}
	if pidErr != nil {
		// The pid file can be missing or replaced while the wrapper is still
		// starting. Only report "killed" when an exit marker proves the job is
		// already gone; otherwise leave it running so the caller can retry.
		if b, err := m.readRuntimeLimit("jobs/"+id+".exit", 64); err == nil {
			code, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
			if perr != nil {
				return errors.New("job exit marker is invalid; cannot confirm termination")
			}
			now := time.Now().Unix()
			_ = m.store.FinishJob(id, code, now)
			m.releaseJobStorage(id)
			m.touch()
			return nil
		}
		return errors.New("job pid is unavailable; cannot confirm termination")
	}
	meta, e := m.store.GetSandbox(DefaultID)
	if e != nil || meta.ContainerID == "" {
		return errors.New("sandbox is not running; cannot confirm job termination")
	}
	ok, err := m.jobPIDMatches(ctx, meta.ContainerID, id, pid)
	if err != nil {
		return fmt.Errorf("check job pid: %w", err)
	}
	if !ok {
		return errors.New("job pid no longer belongs to this job")
	}
	killCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	script := fmt.Sprintf(`kill -TERM -%d 2>/dev/null || kill -TERM %d 2>/dev/null || true
i=0
while kill -0 %d 2>/dev/null; do
  i=$((i+1))
  [ "$i" -ge 30 ] && break
  sleep 0.1
done
if kill -0 %d 2>/dev/null; then
  kill -KILL -%d 2>/dev/null || kill -KILL %d 2>/dev/null || true
  sleep 0.2
fi
kill -0 %d 2>/dev/null && exit 1
exit 0`, pid, pid, pid, pid, pid, pid, pid)
	_, code, err := m.execRaw(killCtx, meta.ContainerID, []string{"sh", "-c", script})
	if err != nil {
		return fmt.Errorf("terminate job: %w", err)
	}
	if code != 0 {
		return errors.New("job is still running after SIGKILL")
	}
	now := time.Now().Unix()
	_ = m.store.SetJobFinished(id, "killed", -1, now)
	m.releaseJobStorage(id)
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
		v, err := m.refreshJob(ctx, j, false)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

// CleanupJobs deletes finished jobs whose completion time is older than
// olderThan. Running jobs are reconciled first and skipped while still alive,
// so a long-running service is never removed just because it was created early.
func (m *Manager) CleanupJobs(olderThan time.Duration) (int, error) {
	return m.cleanupJobs(olderThan, 0)
}

// CleanupJobsForUser removes only the caller's finished jobs.
func (m *Manager) CleanupJobsForUser(userID int64, olderThan time.Duration) (int, error) {
	if userID == 0 {
		return 0, errors.New("user id is required")
	}
	return m.cleanupJobs(olderThan, userID)
}

func (m *Manager) cleanupJobs(olderThan time.Duration, userID int64) (int, error) {
	cutoff := time.Now().Add(-olderThan).Unix()
	reconcileCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m.RefreshRunningJobs(reconcileCtx)

	root, rootErr := m.openRuntimeRoot()
	if rootErr != nil {
		return 0, fmt.Errorf("open runtime root: %w", rootErr)
	}
	defer root.Close()
	removed := 0
	for batches := 0; batches < 100; batches++ {
		var (
			jobs []*db.Job
			err  error
		)
		if userID == 0 {
			jobs, err = m.store.ListFinishedJobsBefore(cutoff, 500)
		} else {
			jobs, err = m.store.ListFinishedJobsForUserBefore(userID, cutoff, 500)
		}
		if err != nil {
			return removed, err
		}
		if len(jobs) == 0 {
			break
		}
		for _, j := range jobs {
			if err := removeJobFilesRoot(root, j.ID); err != nil {
				// Keep the database row so the files can be retried later.
				continue
			}
			if err := m.store.DeleteJob(j.ID); err != nil {
				continue
			}
			m.releaseJobStorage(j.ID)
			removed++
		}
	}
	return removed, nil
}

func (m *Manager) readTailRuntime(name string, n int64) (string, bool) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return "", false
	}
	defer root.Close()
	f, _, err := openRegularFile(root, name, os.O_RDONLY)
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

func (m *Manager) removeJobFiles(id string) {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid"} {
		_ = m.removeRuntime("jobs/" + id + ext)
	}
}

func removeJobFilesRoot(root *os.Root, id string) error {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid"} {
		if err := root.Remove(filepath.Join("jobs", id+ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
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
	maxJobLogBytes        = 8 << 20
	maxJobCommandBytes    = 64 << 10
	maxJobsStorageBytes   = 1 << 30
	maxJobsStoragePerUser = 256 << 20
	maxJobsPerUser        = 100
	maxJobsTotal          = 1000
	maxRuntimeScanEntries = 100000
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
	if err != nil {
		m.lifecycle.RUnlock()
		return "", err
	}
	m.beginActivity()
	defer m.endActivity()
	// Hold the read lock through script creation and launch so Reset cannot
	// remove the runtime directory or replace the container in between.
	defer m.lifecycle.RUnlock()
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
	if err := m.reserveJobStorage(id, access.UserID, reserve); err != nil {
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

func validJobFileName(name string) bool {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid"} {
		if strings.HasSuffix(name, ext) {
			return jobIDPattern.MatchString(strings.TrimSuffix(name, ext))
		}
	}
	return false
}

// jobsStorageUsage returns the total size of files under the jobs runtime
// directory. Unexpected entries are removed instead of letting them block every
// new background job with a permanent scan-limit error.
func (m *Manager) jobsStorageUsage() (int64, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var total int64
	entries := 0
	err = fs.WalkDir(root.FS(), "jobs", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if p == "jobs" {
			return nil
		}
		if !validJobFileName(d.Name()) || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			_ = root.RemoveAll(p)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		entries++
		if entries > maxRuntimeScanEntries {
			return errors.New("job runtime contains too many entries")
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

func (m *Manager) reserveJobStorage(id string, userID, size int64) error {
	if size <= 0 || size > maxJobsStorageBytes {
		return errors.New("job runtime storage limit exceeded")
	}
	m.jobStorageMu.Lock()
	defer m.jobStorageMu.Unlock()
	usage, err := m.jobsStorageUsage()
	if err != nil {
		return err
	}
	if m.jobStorage == nil {
		m.jobStorage = make(map[string]int64)
	}
	if m.jobStorageOwner == nil {
		m.jobStorageOwner = make(map[string]int64)
	}
	if m.jobStorageUserReserved == nil {
		m.jobStorageUserReserved = make(map[int64]int64)
	}
	old := m.jobStorage[id]
	oldUser := m.jobStorageOwner[id]
	userUsage := int64(0)
	if oldUser != 0 {
		userUsage = m.jobStorageUserReserved[oldUser]
		if userUsage < old {
			userUsage = old
		}
	}
	// Charge the actual on-disk files for this user as well. Reservations
	// alone would forget jobs that survived a restart.
	if userID != 0 {
		actual, err := m.jobsStorageUsageForUser(userID)
		if err != nil {
			return err
		}
		userUsage = actual + m.jobStorageUserReserved[userID] - old
		if userID != oldUser {
			userUsage = actual + m.jobStorageUserReserved[userID]
		}
		if userUsage < 0 {
			userUsage = 0
		}
		if userUsage+size > maxJobsStoragePerUser {
			return fmt.Errorf("job runtime storage limit exceeded for this user (max %d bytes)", maxJobsStoragePerUser)
		}
	}
	if usage+m.jobStorageReserved-old+size > maxJobsStorageBytes {
		return errors.New("job runtime storage limit exceeded")
	}
	m.jobStorageReserved -= old
	m.jobStorage[id] = size
	m.jobStorageOwner[id] = userID
	m.jobStorageReserved += size
	if oldUser != 0 {
		m.jobStorageUserReserved[oldUser] -= old
	}
	if userID != 0 {
		m.jobStorageUserReserved[userID] += size
	}
	return nil
}

func (m *Manager) releaseJobStorage(id string) {
	m.jobStorageMu.Lock()
	if size, ok := m.jobStorage[id]; ok {
		m.jobStorageReserved -= size
		userID := m.jobStorageOwner[id]
		if userID != 0 {
			m.jobStorageUserReserved[userID] -= size
			if m.jobStorageUserReserved[userID] <= 0 {
				delete(m.jobStorageUserReserved, userID)
			}
		}
		delete(m.jobStorage, id)
		delete(m.jobStorageOwner, id)
	}
	m.jobStorageMu.Unlock()
}

func (m *Manager) resetJobStorage() {
	m.jobStorageMu.Lock()
	m.jobStorage = nil
	m.jobStorageOwner = nil
	m.jobStorageUserReserved = nil
	m.jobStorageReserved = 0
	m.jobStorageMu.Unlock()
}

func (m *Manager) jobsStorageUsageForUser(userID int64) (int64, error) {
	if userID == 0 {
		return 0, nil
	}
	ids, err := m.store.ListJobIDsForUser(userID)
	if err != nil {
		return 0, err
	}
	root, err := m.openRuntimeRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var total int64
	for _, id := range ids {
		for _, ext := range []string{".sh", ".log", ".exit", ".pid"} {
			info, err := root.Lstat(filepath.Join("jobs", id+ext))
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				continue
			}
			total += info.Size()
		}
	}
	return total, nil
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
	n, err := m.store.CountRunningJobs()
	if err != nil {
		return err
	}
	if n >= maxJobsTotal {
		return fmt.Errorf("too many running background jobs (max %d); retry after jobs finish", maxJobsTotal)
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
		// A writable runtime directory lets a command create an exit marker
		// while its wrapper is still alive. Only accept the marker after the
		// wrapper PID is gone or no longer matches.
		if !m.jobExitStillRunning(ctx, job) {
			now := time.Now().Unix()
			status := "finished"
			if perr != nil {
				status = "failed"
				code = -1
			}
			_ = m.store.SetJobFinished(id, status, code, now)
			m.releaseJobStorage(id)
			job.Status = status
			job.ExitCode = &code
			job.FinishedAt = &now
			return
		}
	} else if errors.Is(err, ErrNotRegular) || errors.Is(err, ErrFileTooBig) {
		if !m.jobExitStillRunning(ctx, job) {
			now := time.Now().Unix()
			code := int64(-1)
			_ = m.store.SetJobFinished(id, "failed", code, now)
			m.releaseJobStorage(id)
			job.Status = "failed"
			job.ExitCode = &code
			job.FinishedAt = &now
			return
		}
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

func (m *Manager) jobExitStillRunning(ctx context.Context, job *db.Job) bool {
	if !m.isLocal() && m.docker() == nil {
		// Without Docker we cannot inspect the container. Treat the job as
		// unresolved instead of crashing the reconciler or marking it dead.
		return true
	}
	b, err := m.readRuntimeLimit("jobs/"+job.ID+".pid", 64)
	if err != nil {
		// Without a pid file, scan the process table for the wrapper script.
		// A command that deletes its pid file must not make a live job look
		// finished, but a genuinely exited job must still be recoverable.
		alive, scanErr := m.jobProcessAlive(ctx, job.ID)
		if scanErr != nil {
			return true
		}
		return alive
	}
	pid, err := parsePID(string(b))
	if err != nil {
		alive, scanErr := m.jobProcessAlive(ctx, job.ID)
		if scanErr != nil {
			return true
		}
		return alive
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" {
		return false
	}
	ok, err := m.jobPIDMatches(ctx, meta.ContainerID, job.ID, pid)
	if err != nil {
		return true
	}
	return ok
}

// jobProcessAlive scans /proc for a process whose command line references the
// job wrapper. It is used when the writable .pid file is missing or malformed.
func (m *Manager) jobProcessAlive(ctx context.Context, id string) (bool, error) {
	if !m.isLocal() && m.docker() == nil {
		return false, ErrDockerUnavailable
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" {
		return false, nil
	}
	script := fmt.Sprintf(`found=0
self=$$
for p in /proc/[0-9]*; do
  [ "${p##*/}" = "$self" ] && continue
  [ -r "$p/cmdline" ] || continue
  cmd=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null) || continue
  case "$cmd" in
    *"jobs/%s.sh"*) found=1; break ;;
  esac
done
[ "$found" = 1 ]`, id)
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := m.execRaw(checkCtx, meta.ContainerID, []string{"sh", "-c", script})
	if err != nil {
		return false, err
	}
	return code == 0, nil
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
		defer func() {
			if r := recover(); r != nil {
				slog.Error("job reconciler panic", "panic", r)
			}
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !m.isLocal() && m.docker() == nil {
					continue
				}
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
		alive, scanErr := m.jobProcessAlive(ctx, id)
		return scanErr == nil && !alive
	}
	pid, err := parsePID(string(b))
	if err != nil {
		alive, scanErr := m.jobProcessAlive(ctx, id)
		return scanErr == nil && !alive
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
		// A command can delete or replace .pid. Fall back to the actual process
		// table instead of permanently refusing to terminate the job.
		if !m.isLocal() && m.docker() == nil {
			return ErrDockerUnavailable
		}
		meta, e := m.store.GetSandbox(DefaultID)
		if e != nil || meta.ContainerID == "" {
			return errors.New("sandbox is not running; cannot confirm job termination")
		}
		killCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		alive, err := m.killJobProcesses(killCtx, meta.ContainerID, id)
		if err != nil {
			return fmt.Errorf("terminate job: %w", err)
		}
		if alive {
			return errors.New("job is still running after SIGKILL")
		}
		now := time.Now().Unix()
		_ = m.store.SetJobFinished(id, "killed", -1, now)
		m.releaseJobStorage(id)
		m.touch()
		return nil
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

// killJobProcesses terminates every process whose command line references the
// job wrapper and reports whether any process is still alive afterwards.
func (m *Manager) killJobProcesses(ctx context.Context, containerID, id string) (bool, error) {
	script := fmt.Sprintf(`pids=""
self=$$
for p in /proc/[0-9]*; do
  [ "${p##*/}" = "$self" ] && continue
  [ -r "$p/cmdline" ] || continue
  cmd=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null) || continue
  case "$cmd" in
    *"jobs/%s.sh"*) pids="$pids $p" ;;
  esac
done
for p in $pids; do
  kill -TERM -"$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null || true
done
i=0
while [ "$i" -lt 30 ]; do
  left=""
  for p in $pids; do
    kill -0 "$p" 2>/dev/null && left="$left $p"
  done
  [ -z "$left" ] && exit 0
  i=$((i+1))
  sleep 0.1
done
for p in $pids; do
  kill -KILL -"$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null || true
done
sleep 0.2
for p in $pids; do
  kill -0 "$p" 2>/dev/null && exit 1
done
exit 0`, id)
	_, code, err := m.execRaw(ctx, containerID, []string{"sh", "-c", script})
	if err != nil {
		return false, err
	}
	return code != 0, nil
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
	return m.cleanupJobs(olderThan, 0, true)
}

// CleanupJobsForUser removes only the caller's finished jobs. It deliberately
// skips the global running-job reconciliation: a user-triggered cleanup must
// not become a cheap way to amplify expensive sandbox execs.
func (m *Manager) CleanupJobsForUser(userID int64, olderThan time.Duration) (int, error) {
	if userID == 0 {
		return 0, errors.New("user id is required")
	}
	return m.cleanupJobs(olderThan, userID, false)
}

func (m *Manager) cleanupJobs(olderThan time.Duration, userID int64, reconcile bool) (int, error) {
	cutoff := time.Now().Add(-olderThan).Unix()
	if reconcile {
		reconcileCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		m.RefreshRunningJobs(reconcileCtx)
	}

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
		removedThisBatch := 0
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
			removedThisBatch++
		}
		if removedThisBatch == 0 {
			break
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
		if err := root.RemoveAll(filepath.Join("jobs", id+ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

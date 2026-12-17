package sandbox

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

const (
	runtimeContainerDir = "/run/ai-terminal"
	// maxJobLogBytes caps a background job's log file. The wrapper keeps
	// draining the command's output after the cap so the process is never
	// killed by SIGPIPE; only the first bytes are persisted.
	maxJobLogBytes             = 8 << 20
	maxJobCommandBytes         = 64 << 10
	maxJobsStorageBytes        = 1 << 30
	maxJobsStoragePerUser      = 256 << 20
	maxJobsStorageUnattributed = 64 << 20
	maxJobsPerUser             = 100
	maxJobsTotal               = 1000
	maxJobHistoryPerUser       = 1000
	maxRuntimeScanEntries      = 100000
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

func (m *Manager) jobLock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &m.jobOpLocks[h.Sum32()%uint32(len(m.jobOpLocks))]
}

// StartBackground writes a wrapper script and launches it detached.
func (m *Manager) StartBackground(ctx context.Context, command string, access JobAccess) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", errors.New("command is empty")
	}
	if len(command) > maxJobCommandBytes {
		return "", fmt.Errorf("command exceeds %d bytes", maxJobCommandBytes)
	}
	releaseUser, err := m.beginUserOperation(access.UserID)
	if err != nil {
		return "", err
	}
	defer releaseUser()
	if err := m.checkJobQuota(access.UserID); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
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
	jobLock := m.jobLock(id)
	jobLock.Lock()
	defer jobLock.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	created, err := m.store.CreateJobLimited(id, DefaultID, command, time.Now().Unix(), access.owner(), maxJobsPerUser, maxJobsTotal)
	if err != nil {
		return "", err
	}
	if !created {
		return "", errors.New("job quota exceeded; retry after old jobs finish")
	}
	runtimeDir := m.runtimeExecDir()
	cancelPath := runtimeDir + "/jobs/" + id + ".cancel"
	script := "#!/bin/sh\nAT_JOB_ID=" + shellQuote(id) + "\nexport AT_JOB_ID\n" +
		// A failed start aborts the wrapper before it launches the command,
		// even if the cancellation arrives slightly after the launch call.
		"if [ -e " + shellQuote(cancelPath) + " ]; then exit 0; fi\n" +
		// Run the command in its own session so background children can be
		// terminated as a group when the foreground command returns. The
		// wrapper pipeline must keep running long enough to persist output.
		"setsid sh -c " + shellQuote(command) + " &\n" +
		"jobpid=$!\n" +
		"wait \"$jobpid\"\n" +
		"status=$?\n" +
		"kill -KILL -\"$jobpid\" 2>/dev/null || true\n" +
		"self=$$\n" +
		"for p in /proc/[0-9]*; do\n" +
		"  pid=${p##*/}\n" +
		"  [ \"$pid\" = \"$self\" ] && continue\n" +
		"  envs=$(tr '\\000' '\\n' < \"$p/environ\" 2>/dev/null) || envs=\"\"\n" +
		"  printf '%s\\n' \"$envs\" | grep -Fqx \"AT_JOB_ID=$AT_JOB_ID\" && kill -KILL \"$pid\" 2>/dev/null || true\n" +
		"done\n" +
		"printf '%s' \"$status\" > " + shellQuote(runtimeDir+"/jobs/"+id+".exit") + "\n"
	reserve := int64(len(script)) + maxJobLogBytes
	if err := m.reserveJobStorage(ctx, id, access.UserID, reserve); err != nil {
		_ = m.store.DeleteJob(id)
		return "", err
	}
	started := false
	defer func() {
		if !started {
			m.releaseJobStorage(id)
		}
	}()
	// Pre-create every job control file and bind its inode in the database.
	// Files created later by a command in the shared jobs mount will not match
	// the recorded inode and are charged to the unattributed bucket instead of
	// being attributed to another user's job by filename.
	if err := m.prepareJobRuntimeFiles(id, []byte(script)); err != nil {
		_ = m.store.DeleteJob(id)
		return "", err
	}

	inner := fmt.Sprintf(
		"sh %s 2>&1 | { head -c %d; cat >/dev/null; } >> %s",
		shellQuote(runtimeDir+"/jobs/"+id+".sh"), maxJobLogBytes, shellQuote(runtimeDir+"/jobs/"+id+".log"))
	// Prefer a child-subreaper supervisor so descendants that clear their
	// environment and call setsid remain part of a killable process tree.
	// The supervisor is mandatory: falling back to a wrapper without a
	// subreaper would let escaped descendants survive cancellation.
	requireHardening := "0"
	if !m.isLocal() {
		requireHardening = "1"
	}
	wrapper := fmt.Sprintf(
		"command -v python3 >/dev/null 2>&1 || { echo 'python3 is required for sandbox jobs' >&2; exit 1; }; "+
			"AT_SUPERVISOR_REQUIRE_HARDENING=%s setsid python3 -c %s %s >/dev/null 2>&1 < /dev/null & echo $! > %s",
		requireHardening, shellQuote(supervisorLoopScript), shellQuote(inner), shellQuote(runtimeDir+"/jobs/"+id+".pid"))

	if err := ctx.Err(); err != nil {
		m.abortBackgroundStart(meta.ContainerID, id)
		return "", err
	}
	// Bind launch to the caller context so credential revocation or shutdown
	// cancels a start that has not published its wrapper yet.
	launchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	defer waitCancel()
	if _, code, err := m.execRawWithCgroup(launchCtx, meta.ContainerID, []string{"sh", "-c", wrapper}, "job-"+id, true); err != nil {
		if ctx.Err() == nil && m.waitJobStarted(waitCtx, meta.ContainerID, id) {
			started = true
			m.touch()
			return id, nil
		}
		m.abortBackgroundStart(meta.ContainerID, id)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	} else if code != 0 {
		if ctx.Err() == nil && m.waitJobStarted(waitCtx, meta.ContainerID, id) {
			started = true
			m.touch()
			return id, nil
		}
		m.abortBackgroundStart(meta.ContainerID, id)
		return "", fmt.Errorf("failed to start background job (exit %d)", code)
	}
	if !m.waitJobStarted(waitCtx, meta.ContainerID, id) {
		m.abortBackgroundStart(meta.ContainerID, id)
		return "", errors.New("background job wrapper did not start")
	}
	started = true
	m.touch()
	return id, nil
}

func (m *Manager) prepareJobRuntimeFiles(id string, script []byte) error {
	for _, spec := range []struct {
		ext  string
		data []byte
		perm os.FileMode
	}{
		{".sh", script, 0o755},
		{".log", nil, 0o660},
		{".exit", nil, 0o660},
		{".pid", nil, 0o660},
	} {
		if err := m.writeRuntime("jobs/"+id+spec.ext, spec.data, spec.perm); err != nil {
			return err
		}
		if err := m.recordJobRuntimeFile(id, spec.ext); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) recordJobRuntimeFile(id, ext string) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(filepath.Join("jobs", id+ext))
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("job runtime file has no stat identity")
	}
	return m.store.SetJobRuntimeFile(id, ext, int64(st.Dev), int64(st.Ino))
}

func (m *Manager) writeJobControlFile(id, ext string, data []byte, perm os.FileMode) error {
	if err := m.writeRuntime("jobs/"+id+ext, data, perm); err != nil {
		return err
	}
	if err := m.recordJobRuntimeFile(id, ext); err != nil {
		slog.Warn("record job runtime file failed", "err", err, "job_id", id, "ext", ext)
	}
	return nil
}

// abortBackgroundStart cancels a wrapper whose launch did not become visible
// in time. The cancel marker stops a late-starting wrapper; when the process
// scan cannot confirm termination the job row and marker are retained so the
// reconciler can retry instead of leaving an untracked process.
func (m *Manager) abortBackgroundStart(containerID, id string) {
	if err := m.writeJobControlFile(id, ".cancel", []byte("1"), 0o600); err != nil {
		slog.Warn("write job cancel marker failed", "err", err, "job_id", id)
	}
	confirmed := false
	for i := 0; i < 10; i++ {
		killCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		alive, err := m.killJobProcesses(killCtx, containerID, id)
		cancel()
		if err == nil && !alive {
			confirmed = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if confirmed {
		_ = m.store.DeleteJob(id)
		m.removeJobFilesKeepCancel(id)
		return
	}
	// Keep the running row and cancel marker so the reconciler can retry
	// process cleanup instead of forgetting a potentially live wrapper.
}

func validJobFileName(name string) bool {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid", ".cancel"} {
		if strings.HasSuffix(name, ext) {
			return jobIDPattern.MatchString(strings.TrimSuffix(name, ext))
		}
	}
	return false
}

// jobsStorageUsage returns the total size of files under the jobs runtime
// directory and the subset that cannot be attributed to a database job.
// Sandbox users can create valid-looking job files directly; charging those to
// an unattributed bucket prevents one user from exhausting the global budget
// without appearing in any per-user total. Unknown entries are left in place
// and surface as unattributed usage instead of being deleted silently.
func (m *Manager) jobsStorageUsage(ctx context.Context) (int64, int64, map[string]int64, error) {
	knownIDs, err := m.store.ListJobIDs()
	if err != nil {
		return 0, 0, nil, err
	}
	known := make(map[string]struct{}, len(knownIDs))
	for _, id := range knownIDs {
		known[id] = struct{}{}
	}
	records, err := m.store.ListJobRuntimeFiles()
	if err != nil {
		return 0, 0, nil, err
	}
	root, err := m.openRuntimeRoot()
	if err != nil {
		return 0, 0, nil, err
	}
	defer root.Close()
	var total, unattributed int64
	actual := make(map[string]int64)
	entries := 0
	err = walkRoot(ctx, root, "jobs", func(p string, d fs.DirEntry) error {
		entries++
		if entries > maxRuntimeScanEntries {
			return ErrUsageScanTruncated
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		size := info.Size()
		total += size
		attributed := false
		if info.Mode().IsRegular() {
			if id, ext, ok := jobFileParts(d.Name()); ok {
				if _, exists := known[id]; exists {
					if record, recorded := records[id][ext]; recorded {
						if st, ok := info.Sys().(*syscall.Stat_t); ok &&
							int64(st.Dev) == record.Dev && int64(st.Ino) == record.Ino {
							attributed = true
							actual[id] += size
						}
					}
				}
			}
		}
		if !attributed {
			unattributed += size
		}
		return nil
	})
	return total, unattributed, actual, err
}

func (m *Manager) reserveJobStorage(ctx context.Context, id string, userID, size int64) error {
	if size <= 0 || size > maxJobsStorageBytes {
		return errors.New("job runtime storage limit exceeded")
	}
	m.jobStorageMu.Lock()
	defer m.jobStorageMu.Unlock()
	usage, unattributed, actual, err := m.jobsStorageUsage(ctx)
	needsCleanup := errors.Is(err, ErrUsageScanTruncated)
	if err == nil && unattributed+size > maxJobsStorageUnattributed {
		needsCleanup = true
	}
	if needsCleanup {
		// Filesystem cleanup can be expensive; do not hold jobStorageMu while
		// walking attacker-controlled directory trees.
		m.jobStorageMu.Unlock()
		cleanupErr := m.cleanupJobDir(ctx, true)
		m.jobStorageMu.Lock()
		if cleanupErr != nil {
			return cleanupErr
		}
		usage, unattributed, actual, err = m.jobsStorageUsage(ctx)
	}
	if err != nil {
		if errors.Is(err, ErrUsageScanTruncated) {
			return errors.New("job runtime contains too many entries to verify storage quota")
		}
		return err
	}
	if unattributed+size > maxJobsStorageUnattributed {
		return fmt.Errorf("job runtime contains too much unattributed storage (max %d bytes)", maxJobsStorageUnattributed)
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
	// Charge actual on-disk files plus reservations that have not landed on
	// disk yet. Adding the full reservation to actual usage would count the
	// same files twice and reject jobs far below the configured limit.
	if userID != 0 {
		actualUser, err := m.jobsStorageUsageForUser(userID)
		if err != nil {
			return err
		}
		pendingUser := int64(0)
		for jobID, reserved := range m.jobStorage {
			if m.jobStorageOwner[jobID] != userID {
				continue
			}
			if reserved > actual[jobID] {
				pendingUser += reserved - actual[jobID]
			}
		}
		if userID == oldUser && old > actual[id] {
			pendingUser -= old - actual[id]
		}
		if pendingUser < 0 {
			pendingUser = 0
		}
		userUsage = actualUser + pendingUser
		if userUsage+size > maxJobsStoragePerUser {
			return fmt.Errorf("job runtime storage limit exceeded for this user (max %d bytes)", maxJobsStoragePerUser)
		}
	}
	pending := int64(0)
	for jobID, reserved := range m.jobStorage {
		if reserved > actual[jobID] {
			pending += reserved - actual[jobID]
		}
	}
	oldPending := int64(0)
	if old > actual[id] {
		oldPending = old - actual[id]
	}
	if usage+pending-oldPending+size > maxJobsStorageBytes {
		return errors.New("job runtime storage limit exceeded")
	}
	m.jobStorage[id] = size
	m.jobStorageOwner[id] = userID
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
	_, _, actual, err := m.jobsStorageUsage(context.Background())
	if err != nil {
		return 0, err
	}
	var total int64
	for _, id := range ids {
		total += actual[id]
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

// waitJobStarted gives the detached wrapper time to publish its pid file.
// execRaw can return before the shell has written jobs/<id>.pid, and deleting
// the row at that moment would orphan a live process.
func (m *Manager) waitJobStarted(ctx context.Context, containerID, id string) bool {
	for i := 0; i < 20; i++ {
		if m.jobStarted(ctx, containerID, id) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return false
}

// jobStarted reports whether the wrapper left either an exit marker or a live
// pid behind, which means the background command actually started.
func (m *Manager) jobStarted(ctx context.Context, containerID, id string) bool {
	if b, err := m.readRuntimeLimit("jobs/"+id+".exit", 64); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		return true
	}
	b, err := m.readRuntimeLimit("jobs/"+id+".pid", 64)
	if err != nil {
		alive, scanErr := m.jobProcessAlive(ctx, id)
		return scanErr == nil && alive
	}
	pid, err := parsePID(string(b))
	if err != nil {
		alive, scanErr := m.jobProcessAlive(ctx, id)
		return scanErr == nil && alive
	}
	ok, _ := m.jobPIDMatches(ctx, containerID, id, pid)
	return ok
}

// jobPIDMatches verifies that pid still belongs to this job's wrapper. A job
// can die without writing .exit, after which the container may reuse its PID.
func (m *Manager) jobPIDMatches(ctx context.Context, containerID, id string, pid int) (bool, error) {
	cacheKey := fmt.Sprintf("%s|%d", id, pid)
	m.jobScanMu.Lock()
	if e, ok := m.jobPIDCache[cacheKey]; ok && time.Since(e.at) < 2*time.Second {
		m.jobScanMu.Unlock()
		return e.alive, e.err
	}
	m.jobScanMu.Unlock()
	if m.isLocal() {
		alive := false
		if err := syscall.Kill(pid, 0); err == nil {
			alive = localPIDMatchesJob(pid, id)
		}
		m.jobScanMu.Lock()
		if m.jobPIDCache == nil || len(m.jobPIDCache) >= 4096 {
			m.jobPIDCache = make(map[string]jobScanCacheEntry)
		}
		m.jobPIDCache[cacheKey] = jobScanCacheEntry{alive: alive, at: time.Now()}
		m.jobScanMu.Unlock()
		return alive, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	script := fmt.Sprintf(`p=%d
id='%s'
kill -0 "$p" 2>/dev/null || exit 1
cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || cmd=""
case "$cmd" in
  *"jobs/$id.sh"*) exit 0 ;;
esac
envs=$(tr '\000' '\n' < /proc/"$p"/environ 2>/dev/null) || envs=""
printf '%%s\n' "$envs" | grep -Fqx "AT_JOB_ID=$id" && exit 0
exit 1`, pid, id)
	_, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", script})
	alive := err == nil && code == 0
	m.jobScanMu.Lock()
	if m.jobPIDCache == nil || len(m.jobPIDCache) >= 4096 {
		m.jobPIDCache = make(map[string]jobScanCacheEntry)
	}
	m.jobPIDCache[cacheKey] = jobScanCacheEntry{alive: alive, err: err, at: time.Now()}
	m.jobScanMu.Unlock()
	if err != nil {
		return false, err
	}
	return alive, nil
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
	b, exitErr := m.readRuntimeLimit("jobs/"+id+".exit", 64)
	if exitErr == nil && len(strings.TrimSpace(string(b))) > 0 {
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
			m.finalizeJob(ctx, job, status, code, now)
			return
		}
	} else if exitErr != nil && (errors.Is(exitErr, ErrNotRegular) || errors.Is(exitErr, ErrFileTooBig)) {
		if !m.jobExitStillRunning(ctx, job) {
			now := time.Now().Unix()
			m.finalizeJob(ctx, job, "failed", -1, now)
			return
		}
	}
	if probeGone && m.jobGone(ctx, id, job) {
		now := time.Now().Unix()
		m.finalizeJob(ctx, job, "failed", -1, now)
	}
}

func (m *Manager) finalizeJob(ctx context.Context, job *db.Job, status string, code, now int64) bool {
	// Ensure descendants that escaped the wrapper process group are gone
	// before releasing storage and declaring the job terminal.
	if err := ctx.Err(); err != nil {
		return false
	}
	m.lifecycle.RLock()
	jobLock := m.jobLock(job.ID)
	jobLock.Lock()
	containerID := localID
	if !m.isLocal() {
		if m.docker() == nil {
			jobLock.Unlock()
			m.lifecycle.RUnlock()
			return false
		}
		meta, err := m.store.GetSandbox(DefaultID)
		if err != nil || meta.ContainerID == "" {
			jobLock.Unlock()
			m.lifecycle.RUnlock()
			return false
		}
		containerID = meta.ContainerID
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	alive, killErr := m.killJobProcesses(cleanupCtx, containerID, job.ID)
	cancel()
	m.lifecycle.RUnlock()
	jobLock.Unlock()
	if killErr != nil || alive {
		return false
	}

	// Quota checks run without lifecycle or job locks. Acquiring lifecycle
	// while still holding jobLock caused a lock-order inversion against
	// killJob (lifecycle -> jobLock) and Reset (lifecycle.Lock).
	quotaCtx, quotaCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer quotaCancel()
	m.invalidateWorkspaceUsage()
	m.invalidateSessionQuota()
	if err := m.enforceWorkspaceQuota(); err != nil && errors.Is(err, ErrQuotaExceeded) {
		status = "failed"
		code = -1
	} else if err := m.enforceSessionStorageQuotaFor(quotaCtx, ""); err != nil && errors.Is(err, ErrQuotaExceeded) {
		status = "failed"
		code = -1
	}
	jobsOver := false
	var actual map[string]int64
	if over, used, err := m.jobsStorageExceeded(quotaCtx, jobUserID(job)); err != nil {
		if errors.Is(err, ErrUsageScanTruncated) {
			jobsOver = true
		} else {
			slog.Warn("check job storage quota failed", "err", err, "job_id", job.ID)
		}
	} else if over {
		jobsOver = true
		actual = used
	}
	if jobsOver {
		if actual[job.ID] > maxJobLogBytes+maxJobCommandBytes+4096 {
			status = "failed"
			code = -1
			_ = m.removeJobFilesForJob(quotaCtx, job.ID)
		}
	}

	jobLock.Lock()
	updated, err := m.store.SetJobFinished(job.ID, status, code, now)
	jobLock.Unlock()
	if err != nil {
		slog.Warn("finalize job failed", "err", err, "job_id", job.ID)
		return false
	}
	if !updated {
		// Another path (for example job_kill) already finalized the row.
		// Refresh the caller's snapshot so it does not return a stale running
		// status.
		if fresh, ferr := m.store.GetJob(job.ID); ferr == nil {
			*job = *fresh
		}
		return false
	}
	m.releaseJobStorage(job.ID)
	m.trimJobHistoryForUser(quotaCtx, job.UserID)
	job.Status = status
	job.ExitCode = &code
	job.FinishedAt = &now
	return true
}

func jobUserID(job *db.Job) int64 {
	if job != nil && job.UserID != nil {
		return *job.UserID
	}
	return 0
}

// jobsStorageExceeded reports whether the on-disk jobs runtime exceeds the
// global, unattributed or per-user limit. It returns the per-job attribution
// map so callers can remove an oversized job's files.
func (m *Manager) jobsStorageExceeded(ctx context.Context, userID int64) (bool, map[string]int64, error) {
	total, unattributed, actual, err := m.jobsStorageUsage(ctx)
	if err != nil {
		if errors.Is(err, ErrUsageScanTruncated) {
			return true, actual, nil
		}
		return false, actual, err
	}
	if total > maxJobsStorageBytes || unattributed > maxJobsStorageUnattributed {
		return true, actual, nil
	}
	if userID != 0 {
		used, err := m.jobsStorageUsageForUser(userID)
		if err != nil {
			return false, actual, err
		}
		if used > maxJobsStoragePerUser {
			return true, actual, nil
		}
	}
	return false, actual, nil
}

func (m *Manager) removeJobFilesForJob(ctx context.Context, id string) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	return removeJobFilesRoot(ctx, root, id)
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
	containerID := localID
	if !m.isLocal() {
		meta, err := m.store.GetSandbox(DefaultID)
		if err != nil || meta.ContainerID == "" {
			return true
		}
		containerID = meta.ContainerID
	}
	ok, err := m.jobPIDMatches(ctx, containerID, job.ID, pid)
	if err != nil {
		return true
	}
	return ok
}

// jobProcessAlive limits concurrent /proc scans and caches results briefly.
// A user can delete .pid and poll job_status; without this, every poll would
// spawn a full process-table scan.
func (m *Manager) jobProcessAlive(ctx context.Context, id string) (bool, error) {
	m.jobScanMu.Lock()
	if e, ok := m.jobScanCache[id]; ok && time.Since(e.at) < 2*time.Second {
		m.jobScanMu.Unlock()
		return e.alive, e.err
	}
	if m.jobScanSem == nil {
		m.jobScanSem = make(chan struct{}, 4)
	}
	sem := m.jobScanSem
	m.jobScanMu.Unlock()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	alive, err := m.jobProcessAliveUncached(ctx, id)
	<-sem

	m.jobScanMu.Lock()
	if m.jobScanCache == nil || len(m.jobScanCache) >= 4096 {
		m.jobScanCache = make(map[string]jobScanCacheEntry)
	}
	m.jobScanCache[id] = jobScanCacheEntry{alive: alive, err: err, at: time.Now()}
	m.jobScanMu.Unlock()
	return alive, err
}

// jobProcessAliveUncached scans /proc for a process whose command line or
// environment references the job wrapper. It is used when the writable .pid
// file is missing or malformed.
func (m *Manager) jobProcessAliveUncached(ctx context.Context, id string) (bool, error) {
	if m.isLocal() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return len(scanLocalProcesses(func(pid int) bool { return localPIDMatchesJob(pid, id) })) > 0, nil
	}
	if !m.isLocal() && m.docker() == nil {
		return false, ErrDockerUnavailable
	}
	containerID := localID
	if !m.isLocal() {
		meta, err := m.store.GetSandbox(DefaultID)
		if err != nil {
			return false, err
		}
		if meta.ContainerID == "" {
			return false, errors.New("sandbox container is not available")
		}
		containerID = meta.ContainerID
	}
	script := fmt.Sprintf(`found=0
self=$$
for p in /proc/[0-9]*; do
  [ "${p##*/}" = "$self" ] && continue
  cmd=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null) || cmd=""
  case "$cmd" in
    *"jobs/%s.sh"*) found=1; break ;;
  esac
  envs=$(tr '\000' '\n' < "$p/environ" 2>/dev/null) || continue
  printf '%%s\n' "$envs" | grep -Fqx "AT_JOB_ID=%s" && { found=1; break; }
done
[ "$found" = 1 ]`, id, id)
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", script})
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
	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		m.cleanupWorkspaceWriteTempManifests(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		_, _ = m.CleanupJobs(ctx, olderThan)
		_ = m.CleanupOrphanSessions(ctx, 24*time.Hour)
		m.cleanupStaleRuntimeTemps(ctx, time.Hour)
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = m.CleanupJobs(ctx, olderThan)
				_ = m.CleanupOrphanSessions(ctx, 24*time.Hour)
				m.cleanupStaleRuntimeTemps(ctx, time.Hour)
			}
		}
	}()
}

// StartJobReconciler periodically reconciles jobs that are no longer polled by
// clients, so stale running rows cannot block idle reclaim forever.
func (m *Manager) StartJobReconciler(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	quotaTicker := time.NewTicker(10 * time.Second)
	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		defer ticker.Stop()
		defer quotaTicker.Stop()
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
				func() {
					defer func() {
						if r := recover(); r != nil {
							slog.Error("job reconciler panic", "panic", r)
						}
					}()
					m.RefreshRunningJobs(ctx)
				}()
			case <-quotaTicker.C:
				if !m.isLocal() && m.docker() == nil {
					continue
				}
				func() {
					defer func() {
						if r := recover(); r != nil {
							slog.Error("runtime quota reconciler panic", "panic", r)
						}
					}()
					quotaCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
					defer cancel()
					m.enforceRuntimeStorageQuota(quotaCtx)
				}()
			}
		}
	}()
}

func (m *Manager) liveSessionIDs() []string {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	ids := make([]string, 0, len(m.sessions))
	for id, s := range m.sessions {
		if s != nil && !s.isClosed() {
			ids = append(ids, id)
		}
	}
	return ids
}

// enforceJobsStorageQuota bounds the shared jobs runtime and removes files
// that do not match a control-created job inode or exceed the per-job budget.
func (m *Manager) enforceJobsStorageQuota() error {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	check := func() (int64, int64, map[string]int64, error) {
		return m.jobsStorageUsage(ctx)
	}
	total, unattributed, actual, err := check()
	wasOver := errors.Is(err, ErrUsageScanTruncated) ||
		(err == nil && (total > maxJobsStorageBytes || unattributed > maxJobsStorageUnattributed))
	ownOver := false
	for _, used := range actual {
		if used > maxJobLogBytes+maxJobCommandBytes+4096 {
			ownOver = true
		}
	}
	if errors.Is(err, ErrUsageScanTruncated) {
		_ = m.cleanupJobDir(ctx, true)
		total, unattributed, actual, err = check()
	}
	if err == nil && (total > maxJobsStorageBytes || unattributed > maxJobsStorageUnattributed) {
		_ = m.cleanupJobDir(ctx, true)
		total, unattributed, actual, err = check()
	}
	if err != nil {
		if errors.Is(err, ErrUsageScanTruncated) {
			return fmt.Errorf("%w: job runtime contains too many entries", ErrQuotaExceeded)
		}
		return fmt.Errorf("measure job runtime storage: %w", err)
	}
	for id, used := range actual {
		if used <= maxJobLogBytes+maxJobCommandBytes+4096 {
			continue
		}
		ownOver = true
		if rerr := m.removeJobFilesForJob(ctx, id); rerr == nil {
			m.releaseJobStorage(id)
		}
	}
	if ownOver || wasOver {
		total, unattributed, _, err = check()
		if err == nil && (total > maxJobsStorageBytes || unattributed > maxJobsStorageUnattributed) {
			return fmt.Errorf("%w: runtime jobs exceed %d bytes (unattributed %d)", ErrQuotaExceeded, maxJobsStorageBytes, unattributed)
		}
		if err != nil {
			return fmt.Errorf("measure job runtime storage: %w", err)
		}
		return fmt.Errorf("%w: job runtime exceeded storage limits", ErrQuotaExceeded)
	}
	return nil
}

// enforceRuntimeStorageQuota bounds the writable runtime mounts even while a
// background job or persistent session is still running. It runs periodically
// from StartJobReconciler; quota exhaustion first trims finished history and
// then terminates running jobs/sessions that keep the runtime over budget.
func (m *Manager) enforceRuntimeStorageQuota(ctx context.Context) {
	// Jobs are checked unconditionally. Foreground commands and sessions can
	// write the shared jobs mount even when no background job is running.
	total, unattributed, actual, err := m.jobsStorageUsage(ctx)
	if errors.Is(err, ErrUsageScanTruncated) {
		_ = m.cleanupJobDir(ctx, true)
		total, unattributed, actual, err = m.jobsStorageUsage(ctx)
	}
	if err == nil && (total > maxJobsStorageBytes || unattributed > maxJobsStorageUnattributed) {
		_ = m.cleanupJobDir(ctx, true)
		total, unattributed, actual, err = m.jobsStorageUsage(ctx)
	}
	if err == nil {
		// Trim finished history first. Only jobs whose own verified files
		// exceed the per-job budget are finalized; unattributed or other
		// users' storage must not terminate innocent running jobs.
		_, _ = m.cleanupJobs(ctx, 0, 0, false)
		total, unattributed, actual, err = m.jobsStorageUsage(ctx)
	}
	if err == nil {
		for id, used := range actual {
			if used <= maxJobLogBytes+maxJobCommandBytes+4096 {
				continue
			}
			job, jerr := m.store.GetJob(id)
			if jerr == nil {
				if job.Status == "running" {
					m.finalizeJob(ctx, job, "failed", -1, time.Now().Unix())
				} else {
					if rerr := m.removeJobFilesForJob(ctx, id); rerr == nil {
						m.releaseJobStorage(id)
					}
				}
			}
		}
	}
	// Sessions: reclaim invalid files and truncate oversized output without
	// closing every live session. Close only the largest live sessions until
	// the global budget is satisfied.
	over, total, per, serr := m.sessionStorageOverLimitLocked(ctx, "")
	if serr == nil && over {
		_ = m.reclaimSessionStorageLocked(ctx)
		over, total, per, serr = m.sessionStorageOverLimitLocked(ctx, "")
	}
	if serr == nil && over {
		ids := m.liveSessionIDs()
		sort.Slice(ids, func(i, j int) bool { return per[ids[i]] > per[ids[j]] })
		for _, id := range ids {
			if total <= maxSessionStorageBytes {
				break
			}
			if per[id] <= 0 {
				continue
			}
			if cerr := m.CloseSession(ctx, id, SessionAccess{Admin: true}); cerr == nil {
				total -= per[id]
			}
		}
	}
}

func (m *Manager) isJobStorageOverQuota(ctx context.Context, job *db.Job) bool {
	if job == nil {
		return false
	}
	_, _, actual, err := m.jobsStorageUsage(ctx)
	if err != nil {
		return errors.Is(err, ErrUsageScanTruncated)
	}
	return actual[job.ID] > maxJobLogBytes+maxJobCommandBytes+4096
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
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	jobLock := m.jobLock(id)
	jobLock.Lock()
	defer jobLock.Unlock()
	if !m.isLocal() && m.docker() == nil {
		return ErrDockerUnavailable
	}
	meta, e := m.store.GetSandbox(DefaultID)
	if e != nil || meta.ContainerID == "" {
		return errors.New("sandbox is not running; cannot confirm job termination")
	}
	// Write the cancel marker before probing. A wrapper that is still between
	// script creation and exec observes it and exits instead of starting.
	if err := m.writeJobControlFile(id, ".cancel", []byte("1"), 0o600); err != nil {
		return fmt.Errorf("write job cancel marker: %w", err)
	}
	killCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Always scan by job id, including terminal jobs. A command can use setsid
	// to detach children from the wrapper process group, and a previous failed
	// kill must be retried instead of being skipped because the row was marked
	// terminal.
	alive, err := m.killJobProcesses(killCtx, meta.ContainerID, id)
	if err != nil {
		return fmt.Errorf("terminate job: %w", err)
	}
	if alive {
		return errors.New("job is still running after SIGKILL")
	}
	if job.Status == "running" {
		now := time.Now().Unix()
		updated, err := m.store.SetJobFinished(id, "killed", -1, now)
		if err != nil {
			return fmt.Errorf("mark job killed: %w", err)
		}
		if updated {
			m.touch()
		}
	}
	m.releaseJobStorage(id)
	m.invalidateWorkspaceUsage()
	m.invalidateSessionQuota()
	return nil
}

// killJobProcesses terminates every process whose command line references the
// job wrapper and reports whether any process is still alive afterwards.
func (m *Manager) killJobProcesses(ctx context.Context, containerID, id string) (bool, error) {
	if m.isLocal() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		cgroupOK := killLocalCgroup("job-" + id)
		pids := scanLocalProcesses(func(pid int) bool { return localPIDMatchesJob(pid, id) })
		return killLocalPIDs(pids) || !cgroupOK, nil
	}
	script := fmt.Sprintf(`pids=""
self=$$
for p in /proc/[0-9]*; do
  [ "${p##*/}" = "$self" ] && continue
  match=0
  cmd=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null) || cmd=""
  case "$cmd" in
    *"jobs/%s.sh"*) match=1 ;;
  esac
  if [ "$match" = 0 ]; then
    envs=$(tr '\000' '\n' < "$p/environ" 2>/dev/null) || envs=""
    printf '%%s\n' "$envs" | grep -Fqx "AT_JOB_ID=%s" && match=1
  fi
  [ "$match" = 1 ] && pids="$pids ${p##*/}"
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
exit 0`, id, id)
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

// ListJobsForSummary returns recent jobs without reading their log tails. The
// panel polls this list and fetches output only for expanded rows.
func (m *Manager) ListJobsForSummary(ctx context.Context, access JobAccess, limit int) ([]*JobView, error) {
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
	out := make([]*JobView, 0, len(jobs))
	for _, j := range jobs {
		m.refreshJobState(ctx, j, false)
		out = append(out, &JobView{
			ID: j.ID, Command: j.Command, Status: j.Status, ExitCode: j.ExitCode,
			CreatedAt: j.CreatedAt, FinishedAt: j.FinishedAt,
		})
	}
	return out, nil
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
func (m *Manager) CleanupJobs(ctx context.Context, olderThan time.Duration) (int, error) {
	return m.cleanupJobs(ctx, olderThan, 0, true)
}

// CleanupJobsForUser removes only the caller's finished jobs. It deliberately
// skips the global running-job reconciliation: a user-triggered cleanup must
// not become a cheap way to amplify expensive sandbox execs.
func (m *Manager) CleanupJobsForUser(ctx context.Context, userID int64, olderThan time.Duration) (int, error) {
	if userID == 0 {
		return 0, errors.New("user id is required")
	}
	return m.cleanupJobs(ctx, olderThan, userID, false)
}

func (m *Manager) trimJobHistoryForUser(ctx context.Context, userID *int64) {
	if userID == nil {
		return
	}
	count, err := m.store.CountFinishedJobsForUser(*userID)
	if err != nil || count <= maxJobHistoryPerUser {
		return
	}
	ids, err := m.store.ListExcessFinishedJobsForUser(*userID, maxJobHistoryPerUser)
	if err != nil || len(ids) == 0 {
		return
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	root, err := m.openRuntimeRoot()
	if err != nil {
		return
	}
	defer root.Close()
	for _, id := range ids {
		if err := removeJobFilesRoot(ctx, root, id); err != nil {
			continue
		}
		if err := m.store.DeleteJob(id); err != nil {
			continue
		}
		m.releaseJobStorage(id)
	}
}

func jobFileID(name string) (string, bool) {
	id, _, ok := jobFileParts(name)
	return id, ok
}

func jobFileParts(name string) (string, string, bool) {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid", ".cancel"} {
		if strings.HasSuffix(name, ext) {
			id := strings.TrimSuffix(name, ext)
			if jobIDPattern.MatchString(id) {
				return id, ext, true
			}
		}
	}
	return "", "", false
}

func (m *Manager) cleanupJobDir(ctx context.Context, force bool) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	if force {
		// Forced recovery runs while reserveJobStorage holds jobStorageMu.
		// Remove valid-looking orphans as well as invalid names, but do not
		// call releaseJobStorage from this path.
		return m.cleanupOrphanJobFiles(ctx, root, true, false)
	}
	return m.cleanupInvalidJobEntries(ctx, root, false)
}

// cleanupInvalidJobEntries removes names that cannot belong to any job. It
// deliberately avoids releaseJobStorage so it is safe under jobStorageMu.
func (m *Manager) cleanupInvalidJobEntries(ctx context.Context, root *os.Root, force bool) error {
	cutoff := time.Now().Add(-2 * time.Minute)
	entries := 0
	return walkRoot(ctx, root, "jobs", func(p string, d fs.DirEntry) error {
		entries++
		if entries > maxRuntimeScanEntries {
			return ErrUsageScanTruncated
		}
		if d.IsDir() {
			info, ierr := d.Info()
			if force || (ierr == nil && info.ModTime().Before(cutoff)) {
				_ = removeAllContext(ctx, root, p)
			}
			return fs.SkipDir
		}
		if validJobFileName(d.Name()) {
			return nil
		}
		info, ierr := d.Info()
		if force || (ierr == nil && info.ModTime().Before(cutoff)) {
			_ = root.Remove(p)
		}
		return nil
	})
}

func (m *Manager) cleanupOrphanJobFiles(ctx context.Context, root *os.Root, force, release bool) error {
	known, err := m.store.ListJobIDs()
	if err != nil {
		return err
	}
	ids := make(map[string]struct{}, len(known))
	for _, id := range known {
		ids[id] = struct{}{}
	}
	records, err := m.store.ListJobRuntimeFiles()
	if err != nil {
		return err
	}
	entries := 0
	return walkRoot(ctx, root, "jobs", func(p string, d fs.DirEntry) error {
		entries++
		if entries > maxRuntimeScanEntries {
			return ErrUsageScanTruncated
		}
		if d.IsDir() {
			// jobs/ contains flat control files only. A directory is either
			// junk or a nested attack tree; remove it after a short grace
			// period, or immediately during forced recovery.
			info, ierr := d.Info()
			if force || (ierr == nil && info.ModTime().Before(time.Now().Add(-2*time.Minute))) {
				if err := removeAllContext(ctx, root, p); err != nil {
					return err
				}
			}
			return fs.SkipDir
		}
		id, ext, ok := jobFileParts(d.Name())
		if !ok {
			// Invalid names cannot belong to a real job. Remove them so a user
			// cannot fill the unattributed bucket forever.
			info, ierr := d.Info()
			if force || (ierr == nil && info.ModTime().Before(time.Now().Add(-2*time.Minute))) {
				if err := root.Remove(p); err != nil {
					return err
				}
			}
			return nil
		}
		if _, knownJob := ids[id]; knownJob {
			info, ierr := d.Info()
			matches := false
			if ierr == nil && info.Mode().IsRegular() {
				if rec, recorded := records[id][ext]; recorded {
					if st, ok := info.Sys().(*syscall.Stat_t); ok &&
						int64(st.Dev) == rec.Dev && int64(st.Ino) == rec.Ino {
						matches = true
					}
				}
			}
			if matches {
				return nil
			}
			// A file using a real job id but not the inode created by the
			// control process was created or replaced by the sandbox. It is
			// unattributed and must not remain a permanent quota bypass.
			if force || (ierr == nil && info.ModTime().Before(time.Now().Add(-2*time.Minute))) {
				if err := root.Remove(p); err != nil {
					return err
				}
			}
			return nil
		}
		if _, err := m.store.GetJob(id); err == nil {
			return nil
		} else if !errors.Is(err, db.ErrNotFound) {
			return err
		}
		if strings.HasSuffix(d.Name(), ".cancel") {
			if info, ierr := d.Info(); ierr == nil && info.ModTime().After(time.Now().Add(-2*time.Minute)) {
				return nil
			}
		}
		if err := removeAllContext(ctx, root, p); err != nil {
			return err
		}
		if release {
			m.releaseJobStorage(id)
		}
		return nil
	})
}

func (m *Manager) cleanupJobs(ctx context.Context, olderThan time.Duration, userID int64, reconcile bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-olderThan).Unix()
	if reconcile {
		reconcileCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		m.RefreshRunningJobs(reconcileCtx)
	}

	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	root, rootErr := m.openRuntimeRoot()
	if rootErr != nil {
		return 0, fmt.Errorf("open runtime root: %w", rootErr)
	}
	defer root.Close()
	removed := 0
	for batches := 0; batches < 100; batches++ {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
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
			if err := ctx.Err(); err != nil {
				return removed, err
			}
			if err := removeJobFilesRoot(ctx, root, j.ID); err != nil {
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
	if userID == 0 {
		if err := m.cleanupOrphanJobFiles(ctx, root, false, true); err != nil && ctx.Err() != nil {
			return removed, ctx.Err()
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
	f, _, err := openRegularFileNoSymlinks(root, name, os.O_RDONLY)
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
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return string(buf[:read]), truncated
	}
	return string(buf[:read]), truncated
}

func (m *Manager) removeJobFiles(id string) {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid", ".cancel"} {
		_ = m.removeRuntime("jobs/" + id + ext)
	}
}

func (m *Manager) removeJobFilesKeepCancel(id string) {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid"} {
		_ = m.removeRuntime("jobs/" + id + ext)
	}
}

func removeJobFilesRoot(ctx context.Context, root *os.Root, id string) error {
	for _, ext := range []string{".sh", ".log", ".exit", ".pid", ".cancel"} {
		if err := removeAllContext(ctx, root, filepath.Join("jobs", id+ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

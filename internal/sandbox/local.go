package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

const maxLocalPIDFiles = 512

func (m *Manager) localEnv() []string {
	workspace := m.workspacePath()
	path := os.Getenv("PATH")
	if strings.TrimSpace(path) == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	env := []string{
		"PATH=" + path,
		"HOME=" + workspace,
		"PWD=" + workspace,
		"TERM=xterm-256color",
		"TMPDIR=/tmp",
		"LANG=" + envOrDefault("LANG", "C.UTF-8"),
	}
	// Pass only a small allowlist. Copying the control process environment
	// would expose platform credentials and internal settings to every command.
	for _, key := range []string{"LC_ALL", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	if user := m.LocalCommandUser(); user != "" {
		env = append(env, "USER="+user, "LOGNAME="+user)
	}
	return env
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// localCgroup places one command and all of its children, including processes
// that call setsid or double-fork, in a dedicated cgroup. This closes the
// timeout escape that a plain process-group kill leaves open.
type localCgroup struct {
	path    string
	dir     *os.File
	created bool
}

func newLocalCgroup() *localCgroup {
	return newLocalCgroupNamed("")
}

func newLocalCgroupNamed(name string) *localCgroup {
	if os.Geteuid() != 0 {
		return nil
	}
	base := fmt.Sprintf("ai-terminal-exec-%d-%d", os.Getpid(), time.Now().UnixNano())
	if name != "" {
		base = "ai-terminal-" + name
	}
	path := filepath.Join("/sys/fs/cgroup", base)
	created := true
	if err := os.Mkdir(path, 0o755); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil
		}
		created = false
		// Reusing an empty cgroup left behind by a crashed run is unsafe on
		// some kernels: a previously killed cgroup can terminate new members.
		// Remove empty stale cgroups and create a fresh one; keep non-empty
		// cgroups so an in-flight session/job can still be terminated.
		if data, rerr := os.ReadFile(filepath.Join(path, "cgroup.procs")); rerr == nil && strings.TrimSpace(string(data)) == "" {
			if os.Remove(path) == nil {
				if os.Mkdir(path, 0o755) == nil {
					created = true
				} else {
					return nil
				}
			}
		}
	}
	dir, err := os.Open(path)
	if err != nil {
		if created {
			_ = os.Remove(path)
		}
		return nil
	}
	return &localCgroup{path: path, dir: dir, created: created}
}

func (c *localCgroup) attach(cmd *exec.Cmd) {
	if c == nil || c.dir == nil || cmd.SysProcAttr == nil {
		return
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(c.dir.Fd())
}

func (c *localCgroup) closeDir() {
	if c != nil && c.dir != nil {
		_ = c.dir.Close()
		c.dir = nil
	}
}

// detach closes the directory handle while leaving the cgroup and its
// processes alive for a persistent session or background job.
func (c *localCgroup) detach() {
	if c != nil {
		c.closeDir()
	}
}

func (c *localCgroup) kill() {
	if c == nil || c.path == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(c.path, "cgroup.kill"), []byte("1"), 0o644); err == nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(c.path, "cgroup.procs"))
	if err != nil {
		return
	}
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func (c *localCgroup) cleanup() {
	if c == nil || c.path == "" {
		return
	}
	c.closeDir()
	if !c.created {
		return
	}
	c.kill()
	// A killed process can take a moment to leave the cgroup. Try briefly on
	// the command path, then finish the bounded retries asynchronously so a
	// slow kernel cleanup does not delay command completion.
	for i := 0; i < 4; i++ {
		if err := os.Remove(c.path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	path := c.path
	go func() {
		for i := 0; i < 20; i++ {
			if err := os.Remove(path); err == nil || os.IsNotExist(err) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
}

func (m *Manager) localCommand(ctx context.Context, useCgroup bool, cgroupName string, name string, args ...string) (*exec.Cmd, *localCgroup) {
	argv := make([]string, 0, 1+len(args))
	argv = append(argv, name)
	argv = append(argv, args...)
	var cmd *exec.Cmd
	if len(m.localRunner) > 0 {
		workspace := m.workspacePath()
		user := m.LocalCommandUser()
		full := make([]string, 0, len(m.localRunner)-1+5+len(argv))
		full = append(full, m.localRunner[1:]...)
		full = append(full, m.localEnvPath,
			"HOME="+workspace,
			"PWD="+workspace,
			"USER="+user,
			"LOGNAME="+user,
		)
		full = append(full, argv...)
		cmd = exec.CommandContext(ctx, m.localRunner[0], full...)
	} else {
		cmd = exec.CommandContext(ctx, name, args...)
	}
	cmd.Dir = m.workspacePath()
	cmd.Env = m.localEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	var cg *localCgroup
	if useCgroup {
		cg = newLocalCgroupNamed(cgroupName)
		cg.attach(cmd)
	}
	cmd.Cancel = func() error {
		if cg != nil && cg.created {
			cg.kill()
		}
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd, cg
}

func (m *Manager) startLocalCommand(ctx context.Context, withCgroup bool, name string, args []string, setup func(*exec.Cmd)) (*exec.Cmd, *localCgroup, error) {
	return m.startLocalCommandCgroup(ctx, withCgroup, "", name, args, setup)
}

func (m *Manager) startLocalCommandCgroup(ctx context.Context, withCgroup bool, cgroupName, name string, args []string, setup func(*exec.Cmd)) (*exec.Cmd, *localCgroup, error) {
	cmd, cg := m.localCommand(ctx, withCgroup, cgroupName, name, args...)
	if setup != nil {
		setup(cmd)
	}
	err := cmd.Start()
	if err != nil && cg != nil {
		// CLONE_INTO_CGROUP can be unavailable on older kernels or restricted
		// cgroup hierarchies. Retry without it rather than failing local mode.
		cg.cleanup()
		cmd, cg = m.localCommand(ctx, false, "", name, args...)
		if setup != nil {
			setup(cmd)
		}
		err = cmd.Start()
	}
	if err != nil {
		if cg != nil {
			cg.cleanup()
		}
		return nil, nil, err
	}
	if cg != nil {
		cg.closeDir()
	}
	return cmd, cg, nil
}

func (m *Manager) trackLocalProc(pid int) func() {
	m.localProcMu.Lock()
	if m.localProcs == nil {
		m.localProcs = make(map[int]struct{})
	}
	m.localProcs[pid] = struct{}{}
	m.localProcMu.Unlock()
	return func() {
		m.localProcMu.Lock()
		delete(m.localProcs, pid)
		m.localProcMu.Unlock()
	}
}

func (m *Manager) localProcCount() int {
	m.localProcMu.Lock()
	defer m.localProcMu.Unlock()
	return len(m.localProcs)
}

func (m *Manager) execLocal(ctx context.Context, command string, timeout time.Duration, start time.Time) (*ExecResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	max := int(m.cfg.MaxOutputBytes)
	if max <= 0 {
		max = 4 << 20
	}
	var stdout, stderr limitedBuffer
	stdout.max = max
	stderr.max = max
	cmd, cg, err := m.startLocalCommand(runCtx, true, "sh", []string{"-c", command}, func(cmd *exec.Cmd) {
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
	})
	if err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}
	defer cg.cleanup()

	release := m.trackLocalProc(cmd.Process.Pid)
	defer release()

	err = cmd.Wait()
	elapsed := time.Since(start)
	code := 0
	switch {
	case err == nil:
	case runCtx.Err() != nil:
		code = 137
	default:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
			if code < 0 {
				code = 137
			}
		} else {
			return nil, fmt.Errorf("run command: %w", err)
		}
	}
	out := stdout.String()
	errOut := stderr.String()
	truncated := stdout.truncated || stderr.truncated
	if m.cfg.OutputLimit > 0 {
		if len(out) > m.cfg.OutputLimit {
			out = truncateUTF8(out, m.cfg.OutputLimit)
			truncated = true
		}
		if len(errOut) > m.cfg.OutputLimit {
			errOut = truncateUTF8(errOut, m.cfg.OutputLimit)
			truncated = true
		}
	}
	res := &ExecResult{
		ExitCode:   code,
		Stdout:     out,
		Stderr:     errOut,
		Truncated:  truncated,
		DurationMS: elapsed.Milliseconds(),
	}
	if runCtx.Err() == context.DeadlineExceeded || (code == 137 && elapsed >= timeout) {
		res.TimedOut = true
	}
	m.touch()
	return res, nil
}

func (m *Manager) execRawLocal(ctx context.Context, argv []string) (string, int, error) {
	return m.execRawLocalNamed(ctx, argv, "", false)
}

func (m *Manager) execRawLocalNamed(ctx context.Context, argv []string, cgroupName string, keepCgroup bool) (string, int, error) {
	if len(argv) == 0 {
		return "", -1, errors.New("empty command")
	}
	max := int(m.cfg.MaxOutputBytes)
	if max <= 0 {
		max = 4 << 20
	}
	var stdout, stderr limitedBuffer
	stdout.max = max
	stderr.max = max
	cmd, cg, err := m.startLocalCommandCgroup(ctx, cgroupName != "", cgroupName, argv[0], argv[1:], func(cmd *exec.Cmd) {
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
	})
	if err != nil {
		return "", -1, err
	}
	if keepCgroup {
		defer cg.detach()
	} else {
		defer cg.cleanup()
	}
	release := m.trackLocalProc(cmd.Process.Pid)
	defer release()
	err = cmd.Wait()
	out := stdout.String() + stderr.String()
	if ctx.Err() != nil {
		return out, -1, ctx.Err()
	}
	if err == nil {
		return out, 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code < 0 {
			code = 137
		}
		return out, code, nil
	}
	return out, -1, err
}

func (m *Manager) ensureLocal(ctx context.Context, touch bool) (*db.SandboxMeta, error) {
	if err := m.ensureWorkspaceDir(); err != nil {
		return nil, err
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}
	if err := m.prepareLocalDirs(); err != nil {
		return nil, err
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	if meta == nil || meta.ContainerID == "" {
		if !touch {
			return nil, ErrSandboxNotRunning
		}
	} else {
		if meta.ContainerID != localID || meta.Image != "local" {
			meta.ContainerID = localID
			meta.Image = "local"
			meta.NetworkMode = m.Network()
			if err := m.store.UpsertSandbox(meta); err != nil {
				return nil, err
			}
		}
		return m.markRunning(meta, touch), nil
	}
	now := time.Now().Unix()
	meta = &db.SandboxMeta{
		ID:          DefaultID,
		Image:       "local",
		NetworkMode: m.Network(),
		ContainerID: localID,
		Status:      "running",
		CreatedAt:   now,
		LastUsedAt:  now,
	}
	if err := m.store.UpsertSandbox(meta); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
	return meta, nil
}

// prepareLocalDirs supports direct root execution outside the image entrypoint.
// The image entrypoint performs the same operation and sets AT_LOCAL_PREPARED.
func (m *Manager) prepareLocalDirs() error {
	if os.Geteuid() != 0 || m.localUID <= 0 || os.Getenv("AT_LOCAL_PREPARED") == "1" {
		return nil
	}
	m.localDirsMu.Lock()
	defer m.localDirsMu.Unlock()
	if m.localDirsDone {
		return nil
	}
	// The data directory needs group traversal for the workspace and runtime
	// paths below it. The image entrypoint does this explicitly; direct root
	// execution has to apply the same ownership or sandboxed commands cannot
	// reach absolute paths such as <data>/workspace.
	if info, err := os.Lstat(m.cfg.DataDir); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("data dir %s is not a directory", m.cfg.DataDir)
	}
	if err := os.Lchown(m.cfg.DataDir, 0, m.localGID); err != nil {
		return fmt.Errorf("chown data dir: %w", err)
	}
	if err := os.Chmod(m.cfg.DataDir, 0o710); err != nil {
		return fmt.Errorf("chmod data dir: %w", err)
	}
	for _, root := range []string{m.cfg.SandboxWorkspace, m.runtimeRootDir()} {
		runtimeRoot := filepath.Clean(root) == filepath.Clean(m.runtimeRootDir())
		mounts, err := mountPointsChecked()
		if err != nil {
			return fmt.Errorf("read mount table: %w", err)
		}
		rootDir, err := openBeneathNoSymlinks(root, ".",
			os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		rootInfo, err := rootDir.Stat()
		if err != nil {
			rootDir.Close()
			return err
		}
		if !runtimeRoot {
			if err := rootDir.Chown(m.localUID, m.localGID); err != nil {
				rootDir.Close()
				return err
			}
			if err := rootDir.Chmod(0o770 | os.ModeSetgid); err != nil {
				rootDir.Close()
				return err
			}
		}
		deadline := time.Now().Add(30 * time.Second)
		entries := 0
		if err := m.prepareLocalDirFD(rootDir, root, rootInfo, runtimeRoot, mounts, ".", &entries, deadline); err != nil {
			rootDir.Close()
			return err
		}
		rootDir.Close()
	}
	m.localDirsDone = true
	return nil
}

// prepareLocalDirFD walks a directory tree using already-open directory fds.
// It never follows symlinks, does not chmod through path names, and bounds the
// work so a sandbox user cannot pin a reset behind a huge directory tree.
func (m *Manager) prepareLocalDirFD(dir *os.File, rootPath string, rootInfo os.FileInfo, runtimeRoot bool, mounts map[string]struct{}, rel string, entries *int, deadline time.Time) error {
	for {
		part, err := dir.ReadDir(256)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		for _, entry := range part {
			if time.Now().After(deadline) {
				return errors.New("local directory preparation timed out")
			}
			*entries++
			if *entries > maxWorkspaceScanEntries {
				return ErrUsageScanTruncated
			}
			name := entry.Name()
			if entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			childRel := name
			if rel != "." {
				childRel = filepath.Join(rel, name)
			}
			childPath := filepath.Join(rootPath, childRel)
			if isMountPoint(mounts, childPath) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !sameDevice(rootInfo, info) {
				continue
			}
			if runtimeRoot {
				if rel == "." && (name == "transfers" || name == "tmp") {
					continue
				}
				if name == "owner" {
					continue
				}
			}
			isControlTop := runtimeRoot && rel == "." && (name == "jobs" || name == "sessions")
			if info.IsDir() {
				child, err := openBeneathNoSymlinks(rootPath, filepath.ToSlash(childRel),
					os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
				if err != nil {
					return err
				}
				if !isControlTop {
					if err := child.Chown(m.localUID, m.localGID); err != nil {
						child.Close()
						return err
					}
					if err := child.Chmod(0o770 | os.ModeSetgid); err != nil {
						child.Close()
						return err
					}
				}
				if err := m.prepareLocalDirFD(child, rootPath, rootInfo, runtimeRoot, mounts, childRel, entries, deadline); err != nil {
					child.Close()
					return err
				}
				child.Close()
				continue
			}
			if isControlTop {
				continue
			}
			if err := unix.Fchownat(int(dir.Fd()), name, m.localUID, m.localGID, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
		}
	}
}

func (m *Manager) localStatus(ctx context.Context) Status {
	st := Status{
		Available: true,
		Runtime:   "local",
		Image:     "local",
		Network:   m.Network(),
		Workspace: m.cfg.SandboxWorkspace,
	}
	st.State = "running"
	st.Running = true
	runtimeRoot := m.runtimeRootDir()
	for _, dir := range []string{m.workspacePath(), runtimeRoot, m.jobsDir(),
		filepath.Join(runtimeRoot, "sessions"), filepath.Join(runtimeRoot, "transfers"), filepath.Join(runtimeRoot, "tmp")} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			st.State = "degraded"
			st.Running = false
			break
		}
	}
	if !st.Running {
		return st
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta == nil || meta.ContainerID == "" {
		return st
	}
	st.ContainerID = meta.ContainerID
	st.CreatedAt = meta.CreatedAt
	st.LastUsedAt = meta.LastUsedAt
	return st
}

func (m *Manager) resetLocal(ctx context.Context, wipe bool) error {
	if _, err := parseMemory(m.cfg.SandboxMemory); err != nil {
		return err
	}
	if err := m.ensureWorkspaceDir(); err != nil {
		return err
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); ok {
		m.cancelLifecycleOperations()
	}
	if err := m.lifecycle.LockContext(ctx); err != nil {
		return fmt.Errorf("acquire sandbox reset lock: %w", err)
	}
	defer m.lifecycle.Unlock()
	// Persist the replacement metadata before killing processes or wiping the
	// workspace. If the database write fails, the caller still has all live
	// state; only after it succeeds do we start destructive cleanup.
	now := time.Now().Unix()
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
	meta := &db.SandboxMeta{
		ID: DefaultID, Image: "local", NetworkMode: m.Network(),
		ContainerID: localID, Status: "running", CreatedAt: now, LastUsedAt: now,
	}
	if err := m.store.UpsertSandbox(meta); err != nil {
		return err
	}
	m.killLocalProcesses()
	m.killLocalUserProcesses()
	killAllLocalCgroups()
	if err := m.resetRuntimeState(ctx); err != nil {
		return err
	}
	if err := m.resetTransfers(ctx); err != nil {
		return err
	}
	if wipe {
		if err := wipeWorkspace(ctx, m.cfg.SandboxWorkspace); err != nil {
			return err
		}
		if err := m.wipeRuntime(ctx); err != nil {
			return err
		}
		m.invalidateWorkspaceUsage()
	}
	return nil
}

func (m *Manager) killLocalProcesses() {
	var pids []int
	m.localProcMu.Lock()
	for pid := range m.localProcs {
		pids = append(pids, pid)
	}
	m.localProcs = make(map[int]struct{})
	m.localProcMu.Unlock()
	for _, pid := range pids {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	deadline := time.Now().Add(5 * time.Second)
	m.killRuntimePIDs("jobs", ".pid", "jobs/", deadline)
	dir, err := openDirBeneathNoSymlinks(m.runtimeRootDir(), "sessions")
	if err != nil {
		return
	}
	entries, _ := dir.ReadDir(maxLocalPIDFiles + 1)
	dir.Close()
	if len(entries) > maxLocalPIDFiles {
		entries = entries[:maxLocalPIDFiles]
	}
	for _, entry := range entries {
		if time.Now().After(deadline) {
			return
		}
		if !entry.IsDir() {
			continue
		}
		marker := "sessions/" + entry.Name()
		for _, name := range []string{"shell.pid", "keep.pid"} {
			if b, err := m.readRuntimeLimit(marker+"/"+name, 64); err == nil {
				if pid, err := parsePID(string(b)); err == nil {
					killLocalPIDUntil(pid, marker, deadline)
				}
			}
		}
	}
}

// killLocalUserProcesses terminates every process owned by the sandbox UID.
// It catches setsid, double-fork and background children that are no longer in
// the tracked PID map. It only runs when the control process is root and the
// sandbox UID differs from the control UID.
func (m *Manager) killLocalUserProcesses() {
	if os.Geteuid() != 0 || m.localUID <= 0 || m.localUID == os.Geteuid() {
		return
	}
	// Enumerating /proc by UID is only safe inside a private PID namespace.
	// On a developer host the same UID can own unrelated login processes, so
	// require the image to opt in explicitly. Host users can still reset known
	// jobs and sessions, but not every process sharing the sandbox UID.
	if os.Getenv("AT_LOCAL_CONTAINER") != "1" || !localPID1IsTini() {
		return
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == os.Getpid() {
			continue
		}
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			continue
		}
		uid := -1
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, "Uid:") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				uid, _ = strconv.Atoi(fields[1])
			}
			break
		}
		if uid != m.localUID {
			continue
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func localPID1IsTini() bool {
	b, err := os.ReadFile("/proc/1/comm")
	if err != nil || strings.TrimSpace(string(b)) != "tini" {
		return false
	}
	root, err := os.Stat("/")
	if err != nil {
		return false
	}
	initRoot, err := os.Stat("/proc/1/root")
	if err != nil {
		return false
	}
	// With --pid=host, PID 1 can be the host init. Its root differs from the
	// container root, so UID-wide /proc cleanup would be unsafe.
	return os.SameFile(root, initRoot)
}

func (m *Manager) killRuntimePIDs(dir, suffix, markerPrefix string, deadline time.Time) {
	handle, err := openDirBeneathNoSymlinks(m.runtimeRootDir(), dir)
	if err != nil {
		return
	}
	entries, _ := handle.ReadDir(maxLocalPIDFiles + 1)
	handle.Close()
	if len(entries) > maxLocalPIDFiles {
		entries = entries[:maxLocalPIDFiles]
	}
	for _, entry := range entries {
		if time.Now().After(deadline) {
			return
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		b, err := m.readRuntimeLimit(dir+"/"+entry.Name(), 64)
		if err != nil {
			continue
		}
		pid, err := parsePID(string(b))
		if err != nil {
			continue
		}
		marker := markerPrefix + strings.TrimSuffix(entry.Name(), suffix) + ".sh"
		killLocalPIDUntil(pid, marker, deadline)
	}
}

// containsPathMarker reports whether data contains marker followed by a path
// boundary. A plain substring check would let "sessions/a" match "sessions/ab".
func containsPathMarker(data, marker string) bool {
	if marker == "" {
		return false
	}
	for offset := 0; offset <= len(data)-len(marker); {
		idx := strings.Index(data[offset:], marker)
		if idx < 0 {
			return false
		}
		end := offset + idx + len(marker)
		if end == len(data) || data[end] == '/' || data[end] == 0 || data[end] == ' ' {
			return true
		}
		offset += idx + 1
	}
	return false
}

func killLocalPID(pid int, marker string) {
	killLocalPIDUntil(pid, marker, time.Now().Add(500*time.Millisecond))
}

func killLocalPIDUntil(pid int, marker string, deadline time.Time) {
	if pid <= 0 {
		return
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err != nil {
		return
	}
	if marker != "" {
		// cmd.Start can return before the child has completed exec and applied
		// its stdin redirection. Retry briefly so a fresh session shell is not
		// missed while it still has the pre-exec /dev/null descriptor.
		matched := false
		probeDeadline := deadline
		if probeDeadline.IsZero() || probeDeadline.After(time.Now().Add(500*time.Millisecond)) {
			probeDeadline = time.Now().Add(500 * time.Millisecond)
		}
		for {
			data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
			if err == nil && containsPathMarker(string(data), marker) {
				matched = true
				break
			}
			if err != nil && os.IsNotExist(err) {
				// The process exited between the /proc check and this read.
				return
			}
			fd0, ferr := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", pid))
			if ferr == nil && strings.Contains(fd0, marker+"/in") {
				matched = true
				break
			}
			if time.Now().After(probeDeadline) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !matched {
			return
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func cgroupPathForName(name string) string {
	return filepath.Join("/sys/fs/cgroup", "ai-terminal-"+name)
}

// killLocalCgroup kills every process in a named persistent local cgroup and
// removes it once empty. It reports whether no process remains.
func killLocalCgroup(name string) bool {
	path := cgroupPathForName(name)
	if _, err := os.Stat(path); err != nil {
		return os.IsNotExist(err)
	}
	if err := os.WriteFile(filepath.Join(path, "cgroup.kill"), []byte("1"), 0o644); err != nil {
		data, rerr := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if rerr != nil {
			return os.IsNotExist(rerr)
		}
		for _, field := range strings.Fields(string(data)) {
			if pid, perr := strconv.Atoi(field); perr == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if err != nil {
			return os.IsNotExist(err)
		}
		if strings.TrimSpace(string(data)) == "" {
			_ = os.Remove(path)
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func killAllLocalCgroups() {
	entries, err := os.ReadDir("/sys/fs/cgroup")
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "ai-terminal-") {
			continue
		}
		path := filepath.Join("/sys/fs/cgroup", name)
		_ = os.WriteFile(filepath.Join(path, "cgroup.kill"), []byte("1"), 0o644)
		_ = os.Remove(path)
	}
}

func (m *Manager) localStats(ctx context.Context) (*Stats, error) {
	out := &Stats{Scope: "host"}
	if mem, err := parseMemory(m.cfg.SandboxMemory); err == nil {
		out.MemLimit = mem
	}
	// Direct host execution shares the host cgroup and network namespace.
	// Reporting those numbers as sandbox metrics is misleading, so only read
	// them when the process is actually inside the single-image container.
	if os.Getenv("AT_LOCAL_CONTAINER") == "1" {
		out.Scope = "container"
		if b, err := os.ReadFile("/sys/fs/cgroup/memory.current"); err == nil {
			out.MemUsage, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		}
		if b, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
			if v := strings.TrimSpace(string(b)); v != "max" {
				if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
					out.MemLimit = n
				}
			}
		}
		if out.MemLimit > 0 {
			out.MemPercent = float64(out.MemUsage) / float64(out.MemLimit) * 100
		}
		if b, err := os.ReadFile("/sys/fs/cgroup/pids.current"); err == nil {
			out.PIDs, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		}
		if usage, err := readCgroupCPUUsage(); err == nil {
			now := time.Now()
			m.localStatsMu.Lock()
			if !m.localCPUTime.IsZero() && usage >= m.localCPU {
				elapsed := now.Sub(m.localCPUTime).Seconds()
				if elapsed > 0 {
					out.CPUPercent = float64(usage-m.localCPU) / 1e6 / elapsed * 100
				}
			}
			m.localCPU = usage
			m.localCPUTime = now
			m.localStatsMu.Unlock()
		}
		out.NetRx, out.NetTx = readLocalNetwork()
	} else {
		out.PIDs = int64(m.localProcCount())
	}
	return out, nil
}

func readCgroupCPUUsage() (uint64, error) {
	b, err := os.ReadFile("/sys/fs/cgroup/cpu.stat")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			n, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return n, nil
		}
	}
	return 0, errors.New("usage_usec not found")
}

func readLocalNetwork() (rx, tx int64) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		name := strings.TrimSpace(line[:idx])
		if name == "" || name == "lo" {
			continue
		}
		fields := strings.Fields(line[idx+1:])
		if len(fields) < 9 {
			continue
		}
		r, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		t, err := strconv.ParseInt(fields[8], 10, 64)
		if err != nil {
			continue
		}
		rx += r
		tx += t
	}
	return rx, tx
}

// readProcArgs returns the NUL-separated /proc/<pid> files as space-separated
// text, matching the shell scripts this helper replaces.
func readProcArgs(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for i := range b {
		if b[i] == 0 {
			b[i] = ' '
		}
	}
	return string(b)
}

func readProcEnviron(path string) []byte {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return b
}

func environHas(data []byte, needle string) bool {
	if len(data) == 0 {
		return false
	}
	for _, entry := range strings.Split(string(data), "\x00") {
		if entry == needle {
			return true
		}
	}
	return false
}

func cmdContainsToken(cmd, token string) bool {
	if token == "" {
		return false
	}
	for offset := 0; offset <= len(cmd)-len(token); {
		idx := strings.Index(cmd[offset:], token)
		if idx < 0 {
			return false
		}
		end := offset + idx + len(token)
		if end == len(cmd) || cmd[end] == ' ' {
			return true
		}
		offset += idx + 1
	}
	return false
}

func localPIDMatchesSession(pid int, sessionID string) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	cmd := readProcArgs(fmt.Sprintf("/proc/%d/cmdline", pid))
	if cmdContainsToken(cmd, "sessions/"+sessionID) {
		return true
	}
	if target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", pid)); err == nil && strings.Contains(target, "sessions/"+sessionID+"/in") {
		return true
	}
	return environHas(readProcEnviron(fmt.Sprintf("/proc/%d/environ", pid)), "AT_SESSION_ID="+sessionID)
}

func localPIDMatchesJob(pid int, jobID string) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	cmd := readProcArgs(fmt.Sprintf("/proc/%d/cmdline", pid))
	if strings.Contains(cmd, "jobs/"+jobID+".sh") {
		return true
	}
	return environHas(readProcEnviron(fmt.Sprintf("/proc/%d/environ", pid)), "AT_JOB_ID="+jobID)
}

func localProcParent(pid int) (int, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	r := strings.LastIndexByte(string(data), ')')
	if r < 0 || r+2 >= len(data) {
		return 0, false
	}
	fields := strings.Fields(string(data[r+2:]))
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

func localProcessTree(roots []int) []int {
	if len(roots) == 0 {
		return nil
	}
	parent := make(map[int]int)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return roots
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if ppid, ok := localProcParent(pid); ok {
			parent[pid] = ppid
		}
	}
	all := make(map[int]struct{}, len(roots))
	queue := append([]int(nil), roots...)
	for _, pid := range roots {
		all[pid] = struct{}{}
	}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for pid, ppid := range parent {
			if ppid != p {
				continue
			}
			if _, seen := all[pid]; seen {
				continue
			}
			all[pid] = struct{}{}
			queue = append(queue, pid)
		}
	}
	out := make([]int, 0, len(all))
	for pid := range all {
		out = append(out, pid)
	}
	return out
}

// scanLocalProcesses finds matching processes and also returns their
// descendants. Descendant relationships are read from /proc/<pid>/stat, which
// does not require ptrace access to another UID's environ or file descriptors.
func scanLocalProcesses(match func(pid int) bool) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if match(pid) {
			pids = append(pids, pid)
		}
	}
	return localProcessTree(pids)
}

func killLocalPIDs(pids []int) bool {
	if len(pids) == 0 {
		return false
	}
	for _, pid := range pids {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		left := false
		for _, pid := range pids {
			if err := syscall.Kill(pid, 0); err == nil {
				left = true
				break
			}
		}
		if !left {
			return false
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, pid := range pids {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	time.Sleep(200 * time.Millisecond)
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); err == nil {
			return true
		}
	}
	return false
}

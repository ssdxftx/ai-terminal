package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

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

func (m *Manager) localCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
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
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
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
	cmd := m.localCommand(runCtx, "sh", "-c", command)

	max := int(m.cfg.MaxOutputBytes)
	if max <= 0 {
		max = 4 << 20
	}
	var stdout, stderr limitedBuffer
	stdout.max = max
	stderr.max = max
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}
	release := m.trackLocalProc(cmd.Process.Pid)
	defer release()

	err := cmd.Wait()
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
	if len(argv) == 0 {
		return "", -1, errors.New("empty command")
	}
	cmd := m.localCommand(ctx, argv[0], argv[1:]...)
	max := int(m.cfg.MaxOutputBytes)
	if max <= 0 {
		max = 4 << 20
	}
	var stdout, stderr limitedBuffer
	stdout.max = max
	stderr.max = max
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", -1, err
	}
	release := m.trackLocalProc(cmd.Process.Pid)
	defer release()
	err := cmd.Wait()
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
	if err := ensureHostDir(m.cfg.SandboxWorkspace, "workspace"); err != nil {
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
	m.localDirsOnce.Do(func() {
		for _, root := range []string{m.cfg.SandboxWorkspace, m.runtimeRootDir()} {
			err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Type()&os.ModeSymlink != 0 {
					return nil
				}
				if d.Name() == "owner" {
					return nil
				}
				if err := os.Lchown(path, m.localUID, m.localGID); err != nil {
					return err
				}
				if d.IsDir() {
					return os.Chmod(path, 0o770|os.ModeSetgid)
				}
				return nil
			})
			if err != nil {
				m.localDirsErr = err
				return
			}
		}
	})
	return m.localDirsErr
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
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	m.killLocalProcesses()
	m.killLocalUserProcesses()
	_ = m.store.DeleteSandbox(DefaultID)
	if err := m.resetRuntimeState(ctx); err != nil {
		return err
	}
	if wipe {
		if err := ensureHostDir(m.cfg.SandboxWorkspace, "workspace"); err != nil {
			return err
		}
		if err := wipeWorkspace(ctx, m.cfg.SandboxWorkspace); err != nil {
			return err
		}
		if err := m.wipeRuntime(ctx); err != nil {
			return err
		}
		m.invalidateWorkspaceUsage()
	}
	if err := ensureHostDir(m.cfg.SandboxWorkspace, "workspace"); err != nil {
		return err
	}
	now := time.Now().Unix()
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
	meta := &db.SandboxMeta{
		ID: DefaultID, Image: "local", NetworkMode: m.Network(),
		ContainerID: localID, Status: "running", CreatedAt: now, LastUsedAt: now,
	}
	return m.store.UpsertSandbox(meta)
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
	m.killRuntimePIDs("jobs", ".pid", "jobs/")
	sessionsDir := filepath.Join(m.runtimeRootDir(), "sessions")
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		marker := "sessions/" + entry.Name()
		for _, name := range []string{"shell.pid", "keep.pid"} {
			if b, err := m.readRuntimeLimit(marker+"/"+name, 64); err == nil {
				if pid, err := parsePID(string(b)); err == nil {
					killLocalPID(pid, marker)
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

func (m *Manager) killRuntimePIDs(dir, suffix, markerPrefix string) {
	entries, err := os.ReadDir(filepath.Join(m.runtimeRootDir(), dir))
	if err != nil {
		return
	}
	for _, entry := range entries {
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
		killLocalPID(pid, marker)
	}
}

func killLocalPID(pid int, marker string) {
	if pid <= 0 {
		return
	}
	if marker != "" {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil || !strings.Contains(string(data), marker) {
			return
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func (m *Manager) localStats(ctx context.Context) (*Stats, error) {
	out := &Stats{}
	if mem, err := parseMemory(m.cfg.SandboxMemory); err == nil {
		out.MemLimit = mem
	}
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
	} else {
		out.PIDs = int64(m.localProcCount())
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

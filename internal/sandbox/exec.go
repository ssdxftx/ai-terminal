package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

const maxExecCommandBytes = 64 << 10

// execEnvironment keeps interactive commands aligned with the container
// environment: the rootfs is read-only and /tmp is the writable tmpfs, so
// HOME must point there instead of the unwritable /root directory.
func execEnvironment() []string {
	return []string{"HOME=/tmp", "TMPDIR=/tmp", "TERM=xterm-256color"}
}

// execSubreaperScript runs the command under a Python child subreaper. All
// descendants, including processes that clear their environment and call
// setsid, are reparented to the supervisor when their immediate parent exits,
// so the supervisor can kill the complete tree on timeout, cancellation or
// command exit.
const execSubreaperScript = `import ctypes, os, signal, subprocess, sys, time
` + pythonSupervisorHardening + `
try:
    libc.prctl(36, 1, 0, 0, 0)
except Exception:
    pass
cmd = sys.argv[1]
try:
    timeout = float(sys.argv[2])
except Exception:
    timeout = 0.0
exec_token = sys.argv[3] if len(sys.argv) > 3 else ''
stop = False
def on_signal(signum, frame):
    global stop
    stop = True
for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
    try:
        signal.signal(sig, on_signal)
    except Exception:
        pass
def descendants(root):
    ppid = {}
    try:
        names = os.listdir('/proc')
    except Exception:
        return []
    for name in names:
        if not name.isdigit():
            continue
        pid = int(name)
        try:
            with open('/proc/%d/stat' % pid, 'rb') as f:
                data = f.read()
        except Exception:
            continue
        r = data.rfind(b')')
        if r < 0:
            continue
        fields = data[r+2:].split()
        if len(fields) < 2 or fields[0] == b'Z':
            continue
        try:
            ppid[pid] = int(fields[1])
        except Exception:
            continue
    roots = {root}
    out = []
    changed = True
    while changed:
        changed = False
        for pid, parent in list(ppid.items()):
            if pid in roots:
                continue
            if parent in roots:
                roots.add(pid)
                out.append(pid)
                changed = True
    return out
def kill_tree(root):
    for pid in descendants(root):
        try:
            os.kill(pid, signal.SIGTERM)
        except Exception:
            pass
    deadline = time.time() + 0.5
    while time.time() < deadline:
        if not descendants(root):
            return
        time.sleep(0.02)
    for pid in descendants(root):
        try:
            os.kill(pid, signal.SIGKILL)
        except Exception:
            pass
env = {k: v for k, v in os.environ.items() if not k.startswith('AT_EXEC_') and k not in ('AT_EXEC_COMMAND', 'AT_EXEC_SECS', 'AT_SUPERVISOR_REQUIRE_HARDENING')}
hardened = _hardening_prepare()
if _hardening_required and not hardened:
    sys.stderr.write('sandbox supervisor hardening unavailable\n')
    sys.exit(111)
if exec_token:
    env['AT_EXEC_TOKEN'] = exec_token
p = subprocess.Popen(['sh', '-lc', cmd], start_new_session=True, env=env, preexec_fn=_make_preexec(hardened))
timed_out = False
started = time.monotonic()
code = 0
while True:
    if stop:
        kill_tree(os.getpid())
        try:
            p.kill()
        except Exception:
            pass
        try:
            p.wait(timeout=1)
        except Exception:
            pass
        code = 143
        break
    try:
        rc = p.wait(timeout=0.1)
        code = rc if rc >= 0 else 128 - rc
        break
    except subprocess.TimeoutExpired:
        if timeout > 0 and time.monotonic() - started >= timeout:
            timed_out = True
            try:
                p.kill()
            except Exception:
                pass
            try:
                p.wait(timeout=1)
            except Exception:
                pass
            code = 124
            break
        continue
try:
    os.killpg(p.pid, signal.SIGKILL)
except Exception:
    pass
kill_tree(os.getpid())
tmp = 0
if code < 0:
    code = 128 + (-code)
elif timed_out:
    tmp = 0
sys.exit(code)`

const execSubreaperWrapper = `exec python3 -c "$AT_EXEC_PY" "$AT_EXEC_COMMAND" "$AT_EXEC_SECS" "$AT_EXEC_TOKEN"`

// ExecResult is the outcome of a synchronous command.
type ExecResult struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	TimedOut   bool   `json:"timed_out"`
	Truncated  bool   `json:"truncated"`
	DurationMS int64  `json:"duration_ms"`
}

// limitedBuffer collects up to max bytes and discards the rest while counting.
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() < l.max {
		remain := l.max - l.buf.Len()
		if len(p) <= remain {
			l.buf.Write(p)
		} else {
			l.buf.Write(p[:remain])
			l.truncated = true
		}
	} else if len(p) > 0 {
		l.truncated = true
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

// Exec runs a command inside the sandbox and waits for it to finish.
func (m *Manager) Exec(ctx context.Context, command string, timeout time.Duration) (res *ExecResult, retErr error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("command is empty")
	}
	if len(command) > maxExecCommandBytes {
		return nil, fmt.Errorf("command exceeds %d bytes", maxExecCommandBytes)
	}
	if timeout <= 0 {
		timeout = m.cfg.ExecTimeout
	}
	timeout = clampExecTimeout(timeout)
	release, err := m.execSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	m.lifecycle.RLock()
	opCtx, releaseOp := m.operationContext(ctx)
	defer releaseOp()
	meta, err := m.Ensure(opCtx)
	if err == nil {
		m.beginActivity()
	}
	if err != nil {
		m.lifecycle.RUnlock()
		return nil, err
	}
	defer m.endActivity()
	releaseLifecycle := sync.OnceFunc(m.lifecycle.RUnlock)
	defer func() {
		releaseLifecycle()
		m.invalidateWorkspaceUsage()
		m.invalidateSessionQuota()
		if err := m.enforceWorkspaceQuota(); err != nil && retErr == nil {
			res, retErr = nil, err
		}
		if err := m.enforceSessionStorageQuota(); err != nil && retErr == nil {
			res, retErr = nil, err
		}
		if err := m.enforceJobsStorageQuota(); err != nil && retErr == nil {
			res, retErr = nil, err
		}
	}()
	secs := timeout.Seconds()
	if secs < 0.001 {
		secs = 0.001
	}

	start := time.Now()
	runCtx, cancel := context.WithTimeout(opCtx, timeout+10*time.Second)
	defer cancel()
	if m.isLocal() {
		localRes, err := m.execLocal(opCtx, command, timeout, start)
		if err != nil {
			return nil, err
		}
		return localRes, nil
	}
	token, err := randomToken(8)
	if err != nil {
		return nil, err
	}
	secsText := fmt.Sprintf("%.3f", secs)
	execCfg := container.ExecOptions{
		Cmd:          []string{"sh", "-c", execSubreaperWrapper},
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   "/workspace",
		Env: append(execEnvironment(),
			"AT_SUPERVISOR_REQUIRE_HARDENING=1",
			"AT_EXEC_TOKEN="+token,
			"AT_EXEC_COMMAND="+command,
			"AT_EXEC_SECS="+secsText,
			"AT_EXEC_PY="+execSubreaperScript),
	}
	created, err := m.docker().ContainerExecCreate(runCtx, meta.ContainerID, execCfg)
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	resp, err := m.docker().ContainerExecAttach(runCtx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}
	defer resp.Close()

	var stdout, stderr limitedBuffer
	stdout.max = int(m.cfg.MaxOutputBytes)
	stderr.max = int(m.cfg.MaxOutputBytes)

	done := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(&stdout, &stderr, resp.Reader)
		done <- err
	}()

	select {
	case <-done:
	case <-runCtx.Done():
		cleanupErr := m.killContainerExec(meta.ContainerID, created.ID, token)
		resp.Close()
		<-done
		if cleanupErr != nil {
			return nil, errors.Join(runCtx.Err(), cleanupErr)
		}
	}

	var inspect container.ExecInspect
	var ierr error
	inspectDeadline := time.Now().Add(2 * time.Second)
	for {
		inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 5*time.Second)
		inspect, ierr = m.docker().ContainerExecInspect(inspectCtx, created.ID)
		inspectCancel()
		if ierr != nil {
			cleanupErr := m.killContainerExec(meta.ContainerID, created.ID, token)
			return nil, errors.Join(fmt.Errorf("exec inspect: %w", ierr), cleanupErr)
		}
		if !inspect.Running {
			break
		}
		if time.Now().After(inspectDeadline) {
			cleanupErr := m.killContainerExec(meta.ContainerID, created.ID, token)
			if err := runCtx.Err(); err != nil {
				return nil, errors.Join(fmt.Errorf("exec canceled but still running: %w", err), cleanupErr)
			}
			return nil, errors.Join(errors.New("exec attach closed while the command is still running"), cleanupErr)
		}
		select {
		case <-runCtx.Done():
			cleanupErr := m.killContainerExec(meta.ContainerID, created.ID, token)
			return nil, errors.Join(runCtx.Err(), cleanupErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
	exitCode := inspect.ExitCode
	elapsed := time.Since(start)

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

	res = &ExecResult{
		ExitCode:   exitCode,
		Stdout:     out,
		Stderr:     errOut,
		Truncated:  truncated,
		DurationMS: elapsed.Milliseconds(),
	}
	if exitCode == 124 || (exitCode == 137 && elapsed >= timeout) {
		res.TimedOut = true
		if err := m.killContainerExec(meta.ContainerID, created.ID, token); err != nil {
			slog.Warn("cleanup timed-out exec failed", "err", err)
		}
	}
	// Keep the lifecycle read lock through the container exec so a reset
	// cannot replace the container or wipe the workspace under a running
	// command. The deferred cleanup releases it before the quota checks, which
	// take the lock themselves.
	m.touch()
	return res, nil
}

func execKillTokenScript(token string) string {
	return execKillTokenScriptForPID(token, 0)
}

func execKillTokenScriptForPID(token string, rootPID int) string {
	return fmt.Sprintf(`self=$$
token=%s
envneedle=%s
rootpid=%d
pids=""
for p in /proc/[0-9]*; do
  pid=${p##*/}
  [ "$pid" = "$self" ] && continue
  cmd=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null) || cmd=""
  match=0
  case " $cmd " in *" $token "*) match=1 ;; esac
  if [ "$match" = 0 ]; then
    envs=$(tr '\000' '\n' < "$p/environ" 2>/dev/null) || envs=""
    printf '%%s\n' "$envs" | grep -Fqx "$envneedle" && match=1
  fi
  [ "$match" = 1 ] && pids="$pids $pid"
done
allpids="$pids"
if [ -n "$pids" ]; then
  changed=1
  while [ "$changed" = 1 ]; do
    changed=0
    for s in /proc/[0-9]*/stat; do
      pid=${s#/proc/}
      pid=${pid%%/*}
      [ "$pid" = "$self" ] && continue
      case " $allpids " in *" $pid "*) continue ;; esac
      data=$(cat "$s" 2>/dev/null) || continue
      rest=${data##*) }
      set -- $rest
      ppid=${2:-}
      case " $allpids " in *" $ppid "*) allpids="$allpids $pid"; changed=1 ;; esac
    done
  done
fi
alive_pid() {
  [ -d "/proc/$1" ] || return 1
  data=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
  rest=${data##*) }
  set -- $rest
  [ "${1:-Z}" = "Z" ] && return 1
  return 0
}
for pid in $allpids; do
  kill -TERM "$pid" 2>/dev/null || true
done
i=0
while [ "$i" -lt 60 ]; do
  left=""
  for pid in $allpids; do
    alive_pid "$pid" && left="$left $pid"
  done
  [ -z "$left" ] && exit 0
  i=$((i+1))
  sleep 0.05
done
for pid in $allpids; do
  kill -KILL "$pid" 2>/dev/null || true
done
sleep 0.2
for pid in $allpids; do
  alive_pid "$pid" && exit 1
done
exit 0`, shellQuote(token), shellQuote("AT_EXEC_TOKEN="+token), rootPID)
}

type execCleanupCtxKey struct{}

func (m *Manager) killContainerExec(containerID, execID, token string) error {
	if token == "" {
		return nil
	}
	pid := 0
	if execID != "" && m.docker() != nil {
		inspectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if inspect, err := m.docker().ContainerExecInspect(inspectCtx, execID); err == nil {
			pid = inspect.Pid
		}
		cancel()
	}
	script := execKillTokenScriptForPID(token, pid)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		// Mark the cleanup script context so a failing cleanup exec does not
		// launch another cleanup exec recursively.
		ctx = context.WithValue(ctx, execCleanupCtxKey{}, true)
		out, code, err := m.execRaw(ctx, containerID, []string{"sh", "-c", script})
		cancel()
		if err == nil && code == 0 {
			return nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("cleanup exited %d: %s", code, strings.TrimSpace(out))
		}
	}
	slog.Warn("container exec cleanup failed", "err", lastErr, "container_id", containerID)
	return fmt.Errorf("container exec cleanup failed: %w", lastErr)
}

// execRawWithCgroup runs an internal command, placing local-mode children in
// a named persistent cgroup when requested. Docker mode ignores the extra
// cgroup arguments because the container already isolates the process tree.
func (m *Manager) execRawWithCgroup(ctx context.Context, containerID string, argv []string, cgroupName string, keepCgroup bool) (string, int, error) {
	if m.isLocal() {
		return m.execRawLocalNamed(ctx, argv, cgroupName, keepCgroup)
	}
	return m.execRaw(ctx, containerID, argv)
}

// execRaw runs argv inside the container and returns combined output. It is used
// for internal housekeeping commands (never for AI-provided shell strings).
func (m *Manager) execRaw(ctx context.Context, containerID string, argv []string) (string, int, error) {
	if m.isLocal() {
		return m.execRawLocal(ctx, argv)
	}
	if m.docker() == nil {
		return "", -1, ErrDockerUnavailable
	}
	cleanupOnError := ctx.Value(execCleanupCtxKey{}) == nil
	token, err := randomToken(8)
	if err != nil {
		return "", -1, err
	}
	created, err := m.docker().ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd: argv, AttachStdout: true, AttachStderr: true, WorkingDir: "/workspace",
		Env: append(execEnvironment(), "AT_EXEC_TOKEN="+token),
	})
	if err != nil {
		return "", -1, err
	}
	resp, err := m.docker().ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		if cleanupOnError {
			if cleanupErr := m.killContainerExec(containerID, created.ID, token); cleanupErr != nil {
				return "", -1, errors.Join(err, cleanupErr)
			}
		}
		return "", -1, err
	}
	defer resp.Close()
	max := int(m.cfg.MaxOutputBytes)
	if max <= 0 {
		max = 4 << 20
	}
	var buf limitedBuffer
	buf.max = max
	done := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(&buf, &buf, resp.Reader)
		done <- err
	}()
	select {
	case <-done:
	case <-ctx.Done():
		var cleanupErr error
		if cleanupOnError {
			cleanupErr = m.killContainerExec(containerID, created.ID, token)
		}
		resp.Close()
		<-done
		return buf.String(), -1, errors.Join(ctx.Err(), cleanupErr)
	}
	// An attach stream can close before the process exits. Poll the exec state
	// so a still-running command is never reported as completed with a default
	// exit code.
	var inspect container.ExecInspect
	inspectDeadline := time.Now().Add(2 * time.Second)
	for {
		inspectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		inspect, err = m.docker().ContainerExecInspect(inspectCtx, created.ID)
		cancel()
		if err != nil {
			var cleanupErr error
			if cleanupOnError {
				cleanupErr = m.killContainerExec(containerID, created.ID, token)
			}
			return buf.String(), -1, errors.Join(err, cleanupErr)
		}
		if !inspect.Running {
			break
		}
		if time.Now().After(inspectDeadline) {
			var cleanupErr error
			if cleanupOnError {
				cleanupErr = m.killContainerExec(containerID, created.ID, token)
			}
			if err := ctx.Err(); err != nil {
				return buf.String(), -1, errors.Join(err, cleanupErr)
			}
			return buf.String(), -1, errors.Join(errors.New("exec attach closed while the command is still running"), cleanupErr)
		}
		select {
		case <-ctx.Done():
			var cleanupErr error
			if cleanupOnError {
				cleanupErr = m.killContainerExec(containerID, created.ID, token)
			}
			return buf.String(), -1, errors.Join(ctx.Err(), cleanupErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return buf.String(), inspect.ExitCode, nil
}

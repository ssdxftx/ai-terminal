package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

const maxExecCommandBytes = 64 << 10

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
func (m *Manager) Exec(ctx context.Context, command string, timeout time.Duration) (*ExecResult, error) {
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
	meta, err := m.Ensure(ctx)
	if err == nil {
		m.beginActivity()
	}
	if err != nil {
		m.lifecycle.RUnlock()
		return nil, err
	}
	defer m.endActivity()
	releaseLifecycle := sync.OnceFunc(m.lifecycle.RUnlock)
	defer releaseLifecycle()
	secs := timeout.Seconds()
	if secs < 0.001 {
		secs = 0.001
	}

	start := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()
	if m.isLocal() {
		res, err := m.execLocal(ctx, command, timeout, start, releaseLifecycle)
		if err != nil {
			return nil, err
		}
		if err := m.enforceWorkspaceQuota(); err != nil {
			return nil, err
		}
		return res, nil
	}
	releaseLifecycle()

	token, err := randomToken(8)
	if err != nil {
		return nil, err
	}
	pidPath := "/tmp/.at-exec-" + token + ".pid"
	inner := fmt.Sprintf("echo $$ > %s; exec timeout -s KILL %.3fs sh -lc %s",
		shellQuote(pidPath), secs, shellQuote(command))
	execCfg := container.ExecOptions{
		// setsid puts timeout and its command in their own process group. On
		// cancel the control process kills that group instead of leaving the
		// command running until its own timeout.
		Cmd:          []string{"setsid", "sh", "-c", inner},
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   "/workspace",
		Env:          []string{"HOME=/root", "TERM=xterm-256color"},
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
		m.killContainerExec(meta.ContainerID, pidPath)
		resp.Close()
		<-done
	}
	defer m.removeContainerExecPID(meta.ContainerID, pidPath)

	var inspect container.ExecInspect
	var ierr error
	inspectDeadline := time.Now().Add(2 * time.Second)
	for {
		inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 5*time.Second)
		inspect, ierr = m.docker().ContainerExecInspect(inspectCtx, created.ID)
		inspectCancel()
		if ierr != nil {
			return nil, fmt.Errorf("exec inspect: %w", ierr)
		}
		if !inspect.Running {
			break
		}
		if time.Now().After(inspectDeadline) {
			if err := runCtx.Err(); err != nil {
				return nil, fmt.Errorf("exec canceled but still running: %w", err)
			}
			return nil, errors.New("exec attach closed while the command is still running")
		}
		time.Sleep(50 * time.Millisecond)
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

	res := &ExecResult{
		ExitCode:   exitCode,
		Stdout:     out,
		Stderr:     errOut,
		Truncated:  truncated,
		DurationMS: elapsed.Milliseconds(),
	}
	if exitCode == 124 || (exitCode == 137 && elapsed >= timeout) {
		res.TimedOut = true
	}
	m.invalidateWorkspaceUsage()
	m.touch()
	if err := m.enforceWorkspaceQuota(); err != nil {
		return nil, err
	}
	return res, nil
}

func (m *Manager) killContainerExec(containerID, pidPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	script := fmt.Sprintf(`p=$(cat %s 2>/dev/null) || exit 0
case "$p" in ''|*[!0-9]*) exit 0 ;; esac
kill -KILL -"$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null || true`, shellQuote(pidPath))
	_, _, _ = m.execRaw(ctx, containerID, []string{"sh", "-c", script})
}

func (m *Manager) removeContainerExecPID(containerID, pidPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, _ = m.execRaw(ctx, containerID, []string{"sh", "-c", "rm -f " + shellQuote(pidPath)})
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
	created, err := m.docker().ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd: argv, AttachStdout: true, AttachStderr: true, WorkingDir: "/workspace",
	})
	if err != nil {
		return "", -1, err
	}
	resp, err := m.docker().ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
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
		resp.Close()
		<-done
		return buf.String(), -1, ctx.Err()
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
			return buf.String(), -1, err
		}
		if !inspect.Running {
			break
		}
		if time.Now().After(inspectDeadline) {
			if err := ctx.Err(); err != nil {
				return buf.String(), -1, err
			}
			return buf.String(), -1, errors.New("exec attach closed while the command is still running")
		}
		select {
		case <-ctx.Done():
			return buf.String(), -1, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return buf.String(), inspect.ExitCode, nil
}

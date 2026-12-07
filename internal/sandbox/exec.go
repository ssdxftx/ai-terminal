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
	total     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.total += len(p)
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
	meta, err := m.Ensure(ctx)
	if err != nil {
		return nil, err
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
	m.beginActivity()
	defer m.endActivity()
	secs := int(timeout.Seconds())
	if secs < 1 {
		secs = 1
	}

	start := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()

	execCfg := container.ExecOptions{
		Cmd:          []string{"timeout", "-s", "KILL", fmt.Sprintf("%ds", secs), "sh", "-lc", command},
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   "/workspace",
		Env:          []string{"HOME=/root", "TERM=xterm-256color"},
	}
	created, err := m.cli.ContainerExecCreate(runCtx, meta.ContainerID, execCfg)
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	resp, err := m.cli.ContainerExecAttach(runCtx, created.ID, container.ExecAttachOptions{})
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

	var copyErr error
	select {
	case copyErr = <-done:
	case <-runCtx.Done():
		resp.Close()
		<-done
	}

	inspect, ierr := m.cli.ContainerExecInspect(context.Background(), created.ID)
	if ierr != nil && copyErr != nil {
		return nil, fmt.Errorf("exec inspect: %w", ierr)
	}
	exitCode := inspect.ExitCode
	elapsed := time.Since(start)

	out := stdout.String()
	errOut := stderr.String()
	truncated := stdout.truncated || stderr.truncated
	if m.cfg.OutputLimit > 0 {
		if len(out) > m.cfg.OutputLimit {
			out = out[:m.cfg.OutputLimit]
			truncated = true
		}
		if len(errOut) > m.cfg.OutputLimit {
			errOut = errOut[:m.cfg.OutputLimit]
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
	m.touch()
	return res, nil
}

// execRaw runs argv inside the container and returns combined output. It is used
// for internal housekeeping commands (never for AI-provided shell strings).
func (m *Manager) execRaw(ctx context.Context, containerID string, argv []string) (string, int, error) {
	created, err := m.cli.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd: argv, AttachStdout: true, AttachStderr: true, WorkingDir: "/workspace",
	})
	if err != nil {
		return "", -1, err
	}
	resp, err := m.cli.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", -1, err
	}
	defer resp.Close()
	var buf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = stdcopy.StdCopy(&buf, &buf, resp.Reader)
	}()
	wg.Wait()
	inspect, err := m.cli.ContainerExecInspect(ctx, created.ID)
	if err != nil {
		return buf.String(), -1, err
	}
	return buf.String(), inspect.ExitCode, nil
}

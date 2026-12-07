package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const maxSessionCommandBytes = 60 << 10

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type shellSession struct {
	id string
	mu sync.Mutex
}

func (m *Manager) sessionState(id string) *shellSession {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	if m.sessions == nil {
		m.sessions = make(map[string]*shellSession)
	}
	s := m.sessions[id]
	if s == nil {
		s = &shellSession{id: id}
		m.sessions[id] = s
	}
	return s
}

func (m *Manager) sessionDir(id string) string {
	return filepath.Join(m.cfg.SandboxWorkspace, ".sessions", id)
}

// ExecSession runs a command inside a persistent shell. The shell keeps cd,
// exported variables and other state between calls that share a session id.
func (m *Manager) ExecSession(ctx context.Context, command, sessionID string, timeout time.Duration) (*ExecResult, error) {
	if !sessionIDPattern.MatchString(sessionID) {
		return nil, errors.New("session_id must match [A-Za-z0-9_-]{1,64}")
	}
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("command is empty")
	}
	if len(command) > maxSessionCommandBytes {
		return nil, fmt.Errorf("command exceeds %d bytes; use exec for large commands", maxSessionCommandBytes)
	}
	meta, err := m.Ensure(ctx)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = m.cfg.ExecTimeout
	}

	session := m.sessionState(sessionID)
	session.mu.Lock()
	defer session.mu.Unlock()

	dir := m.sessionDir(sessionID)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return nil, fmt.Errorf("create session dir: %w", err)
	}
	if err := m.ensureSessionShell(ctx, meta.ContainerID, sessionID); err != nil {
		return nil, err
	}

	outPath := filepath.Join(dir, "out")
	startSize := int64(0)
	if st, err := os.Stat(outPath); err == nil {
		startSize = st.Size()
	}

	token, err := randomToken(8)
	if err != nil {
		return nil, err
	}
	begin := "__AT_BEGIN_" + token + "__"
	end := "__AT_END_" + token + "__:"
	payload := fmt.Sprintf("printf '%s\\n'\n%s\nprintf '%s%%s\\n' \"$?\"\n", begin, command, end)
	if len(payload) > maxSessionCommandBytes {
		return nil, fmt.Errorf("wrapped command exceeds %d bytes", maxSessionCommandBytes)
	}

	start := time.Now()
	writeDeadline := time.Now().Add(10 * time.Second)
	if err := writeFIFO(filepath.Join(dir, "in"), []byte(payload), writeDeadline); err != nil {
		m.killSession(ctx, sessionID)
		return nil, fmt.Errorf("write session: %w", err)
	}

	deadline := time.Now().Add(timeout)
	for {
		chunk, truncated, err := readWindow(outPath, startSize, int64(m.cfg.MaxOutputBytes)*2)
		if err == nil {
			if exitCode, output, done := parseSessionOutput(chunk, begin, end); done {
				elapsed := time.Since(start)
				out := output
				limited := truncated
				if m.cfg.OutputLimit > 0 && len(out) > m.cfg.OutputLimit {
					out = out[:m.cfg.OutputLimit]
					limited = true
				}
				m.touch()
				return &ExecResult{
					ExitCode:   exitCode,
					Stdout:     out,
					Stderr:     "",
					Truncated:  limited,
					DurationMS: elapsed.Milliseconds(),
				}, nil
			}
		}
		if time.Now().After(deadline) {
			chunk, _, _ := readWindow(outPath, startSize, int64(m.cfg.MaxOutputBytes))
			output := partialSessionOutput(chunk, begin)
			m.killSession(ctx, sessionID)
			if m.cfg.OutputLimit > 0 && len(output) > m.cfg.OutputLimit {
				output = output[:m.cfg.OutputLimit]
			}
			return &ExecResult{
				ExitCode:   -1,
				Stdout:     output,
				Stderr:     "",
				TimedOut:   true,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		}
		select {
		case <-ctx.Done():
			m.killSession(ctx, sessionID)
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (m *Manager) ensureSessionShell(ctx context.Context, containerID, id string) error {
	dir := m.sessionDir(id)
	script := sessionScript(id)
	scriptPath := filepath.Join(dir, "start.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		return fmt.Errorf("write session script: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, code, err := m.execRaw(runCtx, containerID, []string{"sh", "/workspace/.sessions/" + id + "/start.sh"})
	if err != nil {
		return fmt.Errorf("start session shell: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("start session shell failed (exit %d): %s", code, strings.TrimSpace(out))
	}
	return nil
}

func sessionScript(id string) string {
	return `#!/bin/sh
dir=/workspace/.sessions/` + id + `
mkdir -p "$dir" || exit 1
[ -p "$dir/in" ] || mkfifo "$dir/in" || exit 1
start_keep() {
  if [ -f "$dir/keep.pid" ] && kill -0 "$(cat "$dir/keep.pid" 2>/dev/null)" 2>/dev/null; then return 0; fi
  setsid sh -c 'exec 3>"$0/in"; while :; do sleep 3600; done' "$dir" >/dev/null 2>&1 &
  echo $! > "$dir/keep.pid"
}
start_shell() {
  if [ -f "$dir/shell.pid" ] && kill -0 "$(cat "$dir/shell.pid" 2>/dev/null)" 2>/dev/null; then return 0; fi
  setsid sh -c 'exec sh < "$0/in" >> "$0/out" 2>&1' "$dir" >/dev/null 2>&1 &
  echo $! > "$dir/shell.pid"
}
start_keep
start_shell
`
}

func writeFIFO(path string, data []byte, deadline time.Time) error {
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_, werr := f.Write(data)
			_ = f.Close()
			return werr
		}
		if !errors.Is(err, syscall.ENXIO) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("session shell is not ready")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func readWindow(path string, start, max int64) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if st.Size() <= start {
		return "", false, nil
	}
	offset := start
	truncated := false
	if max > 0 && st.Size()-start > max {
		offset = st.Size() - max
		truncated = true
	}
	if _, err := f.Seek(offset, 0); err != nil {
		return "", truncated, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return string(data), truncated, nil
	}
	return string(data), truncated, nil
}

// parseSessionOutput extracts the command output and exit code between markers.
func partialSessionOutput(chunk, begin string) string {
	idx := strings.LastIndex(chunk, begin)
	if idx < 0 {
		return ""
	}
	return strings.TrimPrefix(chunk[idx+len(begin):], "\n")
}

func parseSessionOutput(chunk, begin, end string) (int, string, bool) {
	endIdx := strings.Index(chunk, end)
	if endIdx < 0 {
		return 0, "", false
	}
	beginIdx := strings.LastIndex(chunk[:endIdx], begin)
	if beginIdx < 0 {
		return 0, "", false
	}
	output := chunk[beginIdx+len(begin) : endIdx]
	output = strings.TrimPrefix(output, "\n")
	rest := chunk[endIdx+len(end):]
	codeStr := rest
	if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
		codeStr = rest[:idx]
	}
	code, err := strconv.Atoi(strings.TrimSpace(codeStr))
	if err != nil {
		code = -1
	}
	return code, output, true
}

// CloseSession terminates a persistent shell and removes its session files.
func (m *Manager) CloseSession(ctx context.Context, sessionID string) error {
	if !sessionIDPattern.MatchString(sessionID) {
		return errors.New("session_id must match [A-Za-z0-9_-]{1,64}")
	}
	session := m.sessionState(sessionID)
	session.mu.Lock()
	defer session.mu.Unlock()
	m.killSession(ctx, sessionID)
	if err := os.RemoveAll(m.sessionDir(sessionID)); err != nil {
		return err
	}
	m.sessMu.Lock()
	delete(m.sessions, sessionID)
	m.sessMu.Unlock()
	return nil
}

func (m *Manager) killSession(ctx context.Context, sessionID string) {
	dir := m.sessionDir(sessionID)
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" || m.cli == nil {
		return
	}
	for _, name := range []string{"shell.pid", "keep.pid"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		pid := strings.TrimSpace(string(b))
		if pid == "" {
			continue
		}
		killCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _, _ = m.execRaw(killCtx, meta.ContainerID, []string{"sh", "-c",
			fmt.Sprintf("kill -KILL -%s 2>/dev/null || kill -KILL %s 2>/dev/null || true", pid, pid)})
		cancel()
		_ = os.Remove(filepath.Join(dir, name))
	}
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

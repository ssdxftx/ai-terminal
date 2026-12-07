package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxSessionCommandBytes = 60 << 10
	maxSessions            = 128
	maxSessionOutputBytes  = 8 << 20
)

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type shellSession struct {
	id string
	mu sync.Mutex
}

func (m *Manager) getSession(id string) *shellSession {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	return m.sessions[id]
}

func (m *Manager) sessionState(id string) (*shellSession, error) {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	if m.sessions == nil {
		m.sessions = make(map[string]*shellSession)
	}
	if s := m.sessions[id]; s != nil {
		return s, nil
	}
	if len(m.sessions) >= maxSessions {
		return nil, fmt.Errorf("too many sessions (max %d); close unused sessions first", maxSessions)
	}
	s := &shellSession{id: id}
	m.sessions[id] = s
	return s, nil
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
	if timeout <= 0 {
		timeout = m.cfg.ExecTimeout
	}
	timeout = clampExecTimeout(timeout)
	meta, err := m.Ensure(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}
	release, err := m.execSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	m.beginActivity()
	defer m.endActivity()

	session, err := m.sessionState(sessionID)
	if err != nil {
		return nil, err
	}
	session.mu.Lock()
	defer session.mu.Unlock()

	if err := m.writeRuntime("sessions/"+sessionID+"/start.sh", []byte(sessionScript(sessionID)), 0o755); err != nil {
		return nil, fmt.Errorf("write session script: %w", err)
	}
	if err := m.ensureSessionShell(ctx, meta.ContainerID, sessionID); err != nil {
		return nil, err
	}
	m.truncateSessionOutput(sessionID)

	outName := "sessions/" + sessionID + "/out"
	startSize := int64(0)
	if st, err := m.statRuntime(outName); err == nil {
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
	if err := m.writeFIFO("sessions/"+sessionID+"/in", []byte(payload), writeDeadline); err != nil {
		m.killSession(ctx, sessionID)
		return nil, fmt.Errorf("write session: %w", err)
	}

	deadline := time.Now().Add(timeout)
	for {
		chunk, truncated, err := m.readWindowRuntime(outName, startSize, int64(m.cfg.MaxOutputBytes)*2)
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
			chunk, _, _ := m.readWindowRuntime(outName, startSize, int64(m.cfg.MaxOutputBytes))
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
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, code, err := m.execRaw(runCtx, containerID, []string{"sh", runtimeContainerDir + "/sessions/" + id + "/start.sh"})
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
dir=/run/ai-terminal/sessions/` + id + `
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

func (m *Manager) writeFIFO(name string, data []byte, deadline time.Time) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	for {
		f, err := root.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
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

func (m *Manager) readWindowRuntime(name string, start, max int64) (string, bool, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	f, err := root.Open(name)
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
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", truncated, err
	}
	data, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return string(data), truncated, nil
	}
	return string(data), truncated, nil
}

func (m *Manager) statRuntime(name string) (os.FileInfo, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Stat(name)
}

func (m *Manager) truncateSessionOutput(id string) {
	name := "sessions/" + id + "/out"
	st, err := m.statRuntime(name)
	if err != nil || st.Size() <= maxSessionOutputBytes {
		return
	}
	root, err := m.openRuntimeRoot()
	if err != nil {
		return
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	_ = f.Truncate(0)
	_ = f.Close()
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
	if session := m.getSession(sessionID); session != nil {
		session.mu.Lock()
		defer session.mu.Unlock()
	}
	m.killSession(ctx, sessionID)
	if err := m.removeRuntimeAll("sessions/" + sessionID); err != nil {
		return err
	}
	m.sessMu.Lock()
	delete(m.sessions, sessionID)
	m.sessMu.Unlock()
	return nil
}

func (m *Manager) killSession(ctx context.Context, sessionID string) {
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" || m.cli == nil {
		return
	}
	for _, name := range []string{"shell.pid", "keep.pid"} {
		b, err := m.readRuntime("sessions/" + sessionID + "/" + name)
		if err != nil {
			continue
		}
		pid, err := parsePID(string(b))
		if err != nil {
			continue
		}
		killCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _, _ = m.execRaw(killCtx, meta.ContainerID, []string{"sh", "-c",
			fmt.Sprintf("kill -KILL -%d 2>/dev/null || kill -KILL %d 2>/dev/null || true", pid, pid)})
		cancel()
		_ = m.removeRuntime("sessions/" + sessionID + "/" + name)
	}
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

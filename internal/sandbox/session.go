package sandbox

import (
	"bytes"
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

	"github.com/ssdxftx/ai-terminal/internal/db"
)

const (
	maxSessionCommandBytes = 60 << 10
	maxSessions            = 128
	maxSessionsPerUser     = 32
	maxSessionOutputBytes  = 8 << 20
	sessionReadWindow      = 256 << 10
	sessionLivenessPeriod  = 5 * time.Second
)

var (
	sessionIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	ErrSessionForbidden = errors.New("session belongs to another user")
	errSessionClosed    = errors.New("session was closed")
	errSessionShellGone = errors.New("session shell exited")
)

// SessionAccess identifies who may use a persistent session.
type SessionAccess struct {
	UserID int64
	KeyID  *int64
	Admin  bool
}

type shellSession struct {
	id         string
	generation string
	userID     int64
	keyID      *int64

	stateMu    sync.Mutex
	closed     bool
	lastUsed   time.Time
	cancels    map[uint64]context.CancelFunc
	nextCancel uint64

	setupMu sync.Mutex
	execSem chan struct{}
}

func newShellSession(id string, userID int64, keyID *int64) *shellSession {
	return &shellSession{
		id:         id,
		generation: newSessionGeneration(),
		userID:     userID,
		keyID:      keyID,
		lastUsed:   time.Now(),
		cancels:    make(map[uint64]context.CancelFunc),
		execSem:    make(chan struct{}, 1),
	}
}

func newSessionGeneration() string {
	token, err := randomToken(8)
	if err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return token
}

func (s *shellSession) isClosed() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.closed
}

func (s *shellSession) touch() {
	s.stateMu.Lock()
	s.lastUsed = time.Now()
	s.stateMu.Unlock()
}

func (s *shellSession) idleFor(now time.Time) time.Duration {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.lastUsed.IsZero() {
		return 0
	}
	return now.Sub(s.lastUsed)
}

func (s *shellSession) markClosed() {
	s.stateMu.Lock()
	s.closed = true
	cancels := make([]context.CancelFunc, 0, len(s.cancels))
	for _, cancel := range s.cancels {
		cancels = append(cancels, cancel)
	}
	s.cancels = nil
	s.stateMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// setCancel registers a cancellation function and returns a token used to
// remove only that function later. A session may have several queued callers.
func (s *shellSession) setCancel(cancel context.CancelFunc) uint64 {
	s.stateMu.Lock()
	s.nextCancel++
	token := s.nextCancel
	closed := s.closed
	if !closed {
		if s.cancels == nil {
			s.cancels = make(map[uint64]context.CancelFunc)
		}
		s.cancels[token] = cancel
	}
	s.stateMu.Unlock()
	if closed {
		cancel()
	}
	return token
}

func (s *shellSession) clearCancel(token uint64) {
	s.stateMu.Lock()
	delete(s.cancels, token)
	s.stateMu.Unlock()
}

func (s *shellSession) acquire(ctx context.Context) error {
	select {
	case s.execSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *shellSession) tryAcquire(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case s.execSem <- struct{}{}:
		return true
	case <-timer.C:
		return false
	}
}

func (s *shellSession) release() { <-s.execSem }

func (a SessionAccess) canUse(s *shellSession) bool {
	if a.Admin {
		return true
	}
	return a.UserID != 0 && s.userID == a.UserID
}

func (m *Manager) getSession(id string) *shellSession {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	return m.sessions[id]
}

// sessionCurrent reports whether s is still the live session registered for id.
func (m *Manager) sessionCurrent(id string, s *shellSession) bool {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	return m.sessions[id] == s
}

func (m *Manager) sessionRuntimeExists(id string) bool {
	st, err := m.statRuntime("sessions/" + id)
	if err != nil {
		return false
	}
	return st.IsDir() || st.Mode()&os.ModeSymlink != 0
}

func (m *Manager) sessionState(id string, access SessionAccess) (*shellSession, error) {
	m.sessMu.Lock()
	if s := m.sessions[id]; s != nil {
		defer m.sessMu.Unlock()
		if !access.canUse(s) {
			return nil, ErrSessionForbidden
		}
		if s.isClosed() {
			return nil, errSessionClosed
		}
		return s, nil
	}
	m.sessMu.Unlock()

	// Serialize creation and orphan cleanup so the owner file cannot be
	// written while CloseSession is removing the same directory.
	m.sessInitMu.Lock()
	defer m.sessInitMu.Unlock()

	m.sessMu.Lock()
	if m.sessions == nil {
		m.sessions = make(map[string]*shellSession)
	}
	if s := m.sessions[id]; s != nil {
		m.sessMu.Unlock()
		if !access.canUse(s) {
			return nil, ErrSessionForbidden
		}
		if s.isClosed() {
			return nil, errSessionClosed
		}
		return s, nil
	}
	if len(m.sessions) >= maxSessions {
		m.sessMu.Unlock()
		return nil, fmt.Errorf("too many sessions (max %d); close unused sessions first", maxSessions)
	}
	// Enforce the per-user quota before touching the disk. Otherwise a rejected
	// request would still create an owner directory and leak it.
	if !access.Admin && m.countSessionsForUserLocked(access.UserID) >= maxSessionsPerUser {
		m.sessMu.Unlock()
		return nil, fmt.Errorf("too many sessions for this user (max %d); close unused sessions first", maxSessionsPerUser)
	}
	m.sessMu.Unlock()

	// Disk I/O happens outside sessMu so one slow filesystem cannot block all
	// session lookups.
	existed := m.sessionRuntimeExists(id)
	ownerID, ownerErr := m.store.GetSessionOwner(id)
	if ownerErr != nil && !errors.Is(ownerErr, db.ErrNotFound) {
		return nil, fmt.Errorf("read session owner: %w", ownerErr)
	}
	// The database owner is authoritative. If the runtime directory vanished,
	// keep the binding so another user cannot claim the id after deleting it;
	// the original owner can still recreate the directory.
	if errors.Is(ownerErr, db.ErrNotFound) {
		// Upgrade path for sessions created before owners were stored in the
		// database. The file is only used once to seed the database; later
		// changes made inside the sandbox are ignored.
		if b, err := m.readRuntimeLimit("sessions/"+id+"/owner", 64); err == nil {
			if parsed, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && parsed > 0 {
				ownerID = parsed
			}
		}
		if ownerID == 0 {
			if existed && !access.Admin {
				return nil, ErrSessionForbidden
			}
			ownerID = access.UserID
		}
		if err := m.store.SetSessionOwner(id, ownerID); err != nil {
			return nil, fmt.Errorf("persist session owner: %w", err)
		}
	}
	if !access.Admin && ownerID != access.UserID {
		return nil, ErrSessionForbidden
	}
	if err := m.writeRuntime("sessions/"+id+"/owner", []byte(strconv.FormatInt(ownerID, 10)), 0o600); err != nil {
		if !existed {
			_ = m.removeRuntimeAll("sessions/" + id)
		}
		return nil, fmt.Errorf("write session owner: %w", err)
	}

	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	if s := m.sessions[id]; s != nil {
		if !access.canUse(s) {
			return nil, ErrSessionForbidden
		}
		if s.isClosed() {
			return nil, errSessionClosed
		}
		return s, nil
	}
	if len(m.sessions) >= maxSessions {
		if !existed {
			_ = m.removeRuntimeAll("sessions/" + id)
		}
		return nil, fmt.Errorf("too many sessions (max %d); close unused sessions first", maxSessions)
	}
	if !access.Admin && m.countSessionsForUserLocked(access.UserID) >= maxSessionsPerUser {
		if !existed {
			_ = m.removeRuntimeAll("sessions/" + id)
		}
		return nil, fmt.Errorf("too many sessions for this user (max %d); close unused sessions first", maxSessionsPerUser)
	}
	s := newShellSession(id, ownerID, access.KeyID)
	m.sessions[id] = s
	return s, nil
}

// countSessionsForUserLocked counts live sessions for userID. The caller must
// hold sessMu.
func (m *Manager) countSessionsForUserLocked(userID int64) int {
	owned := 0
	for _, s := range m.sessions {
		if s.isClosed() {
			continue
		}
		if s.userID == userID {
			owned++
		}
	}
	return owned
}

// ExecSession runs a command inside a persistent shell. The shell keeps cd,
// exported variables and other state between calls that share a session id.
func (m *Manager) ExecSession(ctx context.Context, command, sessionID string, timeout time.Duration, access SessionAccess) (*ExecResult, error) {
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

	session, err := m.sessionState(sessionID, access)
	if err != nil {
		return nil, err
	}
	session.touch()
	// Cancel the wait as well as the running command when the session is
	// closed. This keeps CloseSession from waiting behind a request that is
	// still queued for a global execution slot.
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelToken := session.setCancel(cancel)
	defer session.clearCancel(cancelToken)

	if err := session.acquire(cmdCtx); err != nil {
		return nil, err
	}
	defer session.release()
	if session.isClosed() || !m.sessionCurrent(sessionID, session) {
		return nil, errSessionClosed
	}

	release, err := m.execSlot(cmdCtx)
	if err != nil {
		return nil, err
	}
	defer release()

	// Keep the lifecycle read lock through session setup and the FIFO write.
	// Reset takes the write lock before removing session directories; without
	// this, a reset could delete the files between the owner/script writes and
	// the shell launch, leaving an orphan shell or a half-created session.
	m.lifecycle.RLock()
	lifecycleLocked := true
	defer func() {
		if lifecycleLocked {
			m.lifecycle.RUnlock()
		}
	}()
	meta, err := m.Ensure(cmdCtx)
	if err == nil {
		m.beginActivity()
	}
	if err != nil {
		return nil, err
	}
	defer m.endActivity()
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}
	runtimeRoot, err := m.openRuntimeRoot()
	if err != nil {
		return nil, err
	}
	defer runtimeRoot.Close()
	// Serialize setup with CloseSession so a close cannot remove the session
	// directory between these writes and the shell launch.
	session.setupMu.Lock()
	setupLocked := true
	defer func() {
		if setupLocked {
			session.setupMu.Unlock()
		}
	}()
	if session.isClosed() || !m.sessionCurrent(sessionID, session) {
		return nil, errSessionClosed
	}

	if err := m.writeRuntime("sessions/"+sessionID+"/owner",
		[]byte(strconv.FormatInt(session.userID, 10)), 0o600); err != nil {
		return nil, fmt.Errorf("write session owner: %w", err)
	}
	if err := m.writeRuntime("sessions/"+sessionID+"/start.sh", []byte(sessionScript(sessionID, session.generation, m.runtimeExecDir())), 0o755); err != nil {
		return nil, fmt.Errorf("write session script: %w", err)
	}
	if err := m.ensureSessionShell(cmdCtx, meta.ContainerID, sessionID); err != nil {
		return nil, err
	}
	if session.isClosed() || !m.sessionCurrent(sessionID, session) {
		return nil, errSessionClosed
	}
	m.truncateSessionOutput(sessionID)

	outName := "sessions/" + sessionID + "/out"
	readOffset := int64(0)
	if st, err := m.statRuntime(outName); err == nil {
		readOffset = st.Size()
	}
	// Keep the output file open for the lifetime of this command. Polling with
	// a fresh open/close every 10 ms creates a large amount of syscall churn on
	// an otherwise idle session.
	var outFile *os.File
	if f, _, err := openRegularFile(runtimeRoot, outName, os.O_RDONLY); err == nil {
		if _, err := f.Seek(readOffset, io.SeekStart); err == nil {
			outFile = f
			defer f.Close()
		} else {
			_ = f.Close()
		}
	}
	readBuf := make([]byte, sessionReadWindow)
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	token, err := randomToken(8)
	if err != nil {
		return nil, err
	}
	begin := "__AT_BEGIN_" + token + "__"
	end := "__AT_END_" + token + "__:"
	statusName := ".status-" + token
	statusPath := m.runtimeExecDir() + "/sessions/" + sessionID + "/" + statusName
	outPath := m.runtimeExecDir() + "/sessions/" + sessionID + "/out"
	// Redirect the command group's stdin to /dev/null so it cannot consume the
	// FIFO markers or the next command. head caps output per command, so the
	// old shell-lifetime dd budget is no longer needed.
	payload := fmt.Sprintf(
		"printf '%s\\n'\nrm -f %s\n"+
			"{ {\n%s\n} 2>&1 </dev/null; printf '%%s' \"$?\" > %s; } | head -c %d >> %s\n"+
			"printf '%s%%s\\n' \"$(cat %s 2>/dev/null)\"\nrm -f %s\n",
		begin, shellQuote(statusPath), command, shellQuote(statusPath), maxSessionOutputBytes, shellQuote(outPath),
		end, shellQuote(statusPath), shellQuote(statusPath))
	if len(payload) > maxSessionCommandBytes {
		return nil, fmt.Errorf("wrapped command exceeds %d bytes", maxSessionCommandBytes)
	}

	start := time.Now()
	writeDeadline := time.Now().Add(10 * time.Second)
	if err := m.writeFIFO(cmdCtx, "sessions/"+sessionID+"/in", []byte(payload), writeDeadline); err != nil {
		m.killSession(context.Background(), sessionID, session.generation)
		return nil, fmt.Errorf("write session: %w", err)
	}
	m.lifecycle.RUnlock()
	lifecycleLocked = false
	session.setupMu.Unlock()
	setupLocked = false

	parser := &sessionOutputParser{begin: []byte(begin), end: []byte(end), max: maxSessionOutputBytes}
	deadline := time.Now().Add(timeout)
	lastGrowth := time.Now()
	lastAliveCheck := time.Now()
	sleep := 10 * time.Millisecond
	for {
		if cmdCtx.Err() != nil {
			if session.isClosed() || !m.sessionCurrent(sessionID, session) {
				return nil, errSessionClosed
			}
			m.killSession(context.Background(), sessionID, session.generation)
			return nil, cmdCtx.Err()
		}
		if session.isClosed() || !m.sessionCurrent(sessionID, session) {
			return nil, errSessionClosed
		}

		gotData := false
		for {
			if cmdCtx.Err() != nil || time.Now().After(deadline) {
				break
			}
			var (
				chunk   []byte
				readErr error
			)
			if outFile != nil {
				n, err := outFile.Read(readBuf)
				if n > 0 {
					chunk = readBuf[:n]
				}
				if err != nil && err != io.EOF {
					readErr = err
				}
			} else {
				var s string
				s, _, readErr = m.readWindowRuntimeRoot(runtimeRoot, outName, readOffset, sessionReadWindow)
				if s != "" {
					chunk = []byte(s)
				}
			}
			if readErr != nil || len(chunk) == 0 {
				break
			}
			gotData = true
			readOffset += int64(len(chunk))
			lastGrowth = time.Now()
			done, code, overflow := parser.feed(chunk)
			if !done && readOffset >= int64(maxSessionOutputBytes-64*1024) {
				// The shell's output pipe is capped at the same byte count. If
				// the end marker never arrived, the command produced more output
				// than can be retained; stop instead of waiting for the timeout.
				out, _ := m.limitSessionOutput(parser.outputString())
				m.killSession(context.Background(), sessionID, session.generation)
				return &ExecResult{
					ExitCode:   -1,
					Stdout:     out,
					Truncated:  true,
					DurationMS: time.Since(start).Milliseconds(),
				}, nil
			}
			if overflow {
				out, _ := m.limitSessionOutput(parser.outputString())
				m.killSession(context.Background(), sessionID, session.generation)
				return &ExecResult{
					ExitCode:   -1,
					Stdout:     out,
					Truncated:  true,
					DurationMS: time.Since(start).Milliseconds(),
				}, nil
			}
			if done {
				m.touch()
				out, limited := m.limitSessionOutput(parser.outputString())
				truncated := parser.truncated || limited || len(parser.output) >= maxSessionOutputBytes
				return &ExecResult{
					ExitCode:   code,
					Stdout:     out,
					Stderr:     "",
					Truncated:  truncated,
					DurationMS: time.Since(start).Milliseconds(),
				}, nil
			}
		}

		if time.Since(lastGrowth) >= sessionLivenessPeriod && time.Since(lastAliveCheck) >= sessionLivenessPeriod {
			lastAliveCheck = time.Now()
			if !m.sessionShellAlive(cmdCtx, meta.ContainerID, sessionID, session.generation) {
				m.killSession(context.Background(), sessionID, session.generation)
				return nil, errSessionShellGone
			}
		}

		if time.Now().After(deadline) {
			output, limited := m.limitSessionOutput(parser.outputString())
			m.killSession(context.Background(), sessionID, session.generation)
			return &ExecResult{
				ExitCode:   -1,
				Stdout:     output,
				Stderr:     "",
				TimedOut:   true,
				Truncated:  parser.truncated || limited,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		}

		if gotData {
			sleep = 10 * time.Millisecond
		} else {
			sleep *= 2
			if sleep > 250*time.Millisecond {
				sleep = 250 * time.Millisecond
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(sleep)
		select {
		case <-cmdCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}

}

func (m *Manager) limitSessionOutput(s string) (string, bool) {
	if m.cfg.OutputLimit > 0 && len(s) > m.cfg.OutputLimit {
		return truncateUTF8(s, m.cfg.OutputLimit), true
	}
	return s, false
}

func (m *Manager) sessionShellAlive(ctx context.Context, containerID, id, generation string) bool {
	b, err := m.readRuntimeLimit("sessions/"+id+"/shell.pid", 64)
	if err != nil {
		return false
	}
	pid, gotGeneration, err := parsePIDGeneration(string(b))
	if err != nil {
		return false
	}
	if generation != "" && gotGeneration != generation {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", fmt.Sprintf("kill -0 %d 2>/dev/null", pid)})
	return err == nil && code == 0
}

// sessionOutputParser incrementally extracts one command's output. It keeps a
// small marker tail across reads and caps retained output so a command cannot
// make the control process buffer an unbounded stream.
type sessionOutputParser struct {
	begin     []byte
	end       []byte
	seenBegin bool
	pending   []byte
	output    []byte
	max       int
	truncated bool
	overflow  bool
}

func (p *sessionOutputParser) feed(chunk []byte) (bool, int, bool) {
	if p.max <= 0 {
		p.max = maxSessionOutputBytes
	}
	data := make([]byte, 0, len(p.pending)+len(chunk))
	data = append(data, p.pending...)
	data = append(data, chunk...)
	p.pending = p.pending[:0]

	if !p.seenBegin {
		idx := bytes.Index(data, p.begin)
		if idx < 0 {
			keep := len(p.begin) - 1
			if keep < 0 {
				keep = 0
			}
			if len(data) > keep {
				data = data[len(data)-keep:]
			}
			p.pending = append(p.pending, data...)
			return false, 0, false
		}
		p.seenBegin = true
		data = data[idx+len(p.begin):]
		if len(data) > 0 && data[0] == '\n' {
			data = data[1:]
		}
	}

	idx := bytes.Index(data, p.end)
	if idx < 0 {
		keep := len(p.end) - 1
		if keep < 0 {
			keep = 0
		}
		if len(data) > keep {
			p.appendOutput(data[:len(data)-keep])
			data = data[len(data)-keep:]
		}
		p.pending = append(p.pending, data...)
		return false, 0, p.overflow
	}
	p.appendOutput(data[:idx])
	rest := data[idx+len(p.end):]
	nl := bytes.IndexByte(rest, '\n')
	if nl < 0 {
		// The exit code may arrive in a later read. Keep the marker and any
		// partial digits pending instead of reporting an incomplete code.
		p.pending = append(p.pending, data[idx:]...)
		return false, 0, p.overflow
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(rest[:nl])))
	if err != nil {
		code = -1
	}
	return true, code, p.overflow
}

func (p *sessionOutputParser) appendOutput(b []byte) {
	if p.overflow || len(b) == 0 {
		return
	}
	remain := p.max - len(p.output)
	if remain <= 0 {
		p.overflow = true
		p.truncated = true
		return
	}
	if len(b) > remain {
		p.output = append(p.output, b[:remain]...)
		p.overflow = true
		p.truncated = true
		return
	}
	p.output = append(p.output, b...)
}

func (p *sessionOutputParser) outputString() string {
	s := string(p.output)
	if p.truncated {
		s += "\n...[output truncated]..."
	}
	return s
}

func (m *Manager) ensureSessionShell(ctx context.Context, containerID, id string) error {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, code, err := m.execRaw(runCtx, containerID, []string{"sh", m.runtimeExecDir() + "/sessions/" + id + "/start.sh"})
	if err != nil {
		return fmt.Errorf("start session shell: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("start session shell failed (exit %d): %s", code, strings.TrimSpace(out))
	}
	return nil
}

func sessionScript(id, generation, runtimeDir string) string {
	return `#!/bin/sh
dir=` + shellQuote(runtimeDir+"/sessions/"+id) + `
gen='` + generation + `'
sid=` + shellQuote(id) + `
mkdir -p "$dir" || exit 1
[ -p "$dir/in" ] || mkfifo "$dir/in" || exit 1
pid_alive() {
  [ -f "$1" ] || return 1
  read p g < "$1" || return 1
  [ "$g" = "$gen" ] || return 1
  kill -0 "$p" 2>/dev/null || return 1
  cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || return 1
  case "$cmd" in
    *"sessions/$sid "*|*"sessions/$sid") return 0 ;;
  esac
  fd0=$(readlink /proc/"$p"/fd/0 2>/dev/null) || return 1
  case "$fd0" in
    *"sessions/$sid/in"*) return 0 ;;
  esac
  return 1
}
kill_stale() {
  [ -f "$1" ] || return 0
  read p _ < "$1" || return 0
  case "$p" in
    ''|*[!0-9]*) return 0 ;;
  esac
  kill -KILL -"$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null || true
}
start_keep() {
  if pid_alive "$dir/keep.pid"; then return 0; fi
  kill_stale "$dir/keep.pid"
  setsid sh -c 'exec 3>"$0/in"; while :; do sleep 3600; done' "$dir" >/dev/null 2>&1 &
  echo $! "$gen" > "$dir/keep.pid"
}
start_shell() {
  if pid_alive "$dir/shell.pid"; then return 0; fi
  kill_stale "$dir/shell.pid"
  : >> "$dir/out"
  setsid sh -c 'exec sh < "$0/in" 2>&1 | cat >> "$0/out"' "$dir" >/dev/null 2>&1 &
  echo $! "$gen" > "$dir/shell.pid"
}
start_keep
start_shell
`
}

func (m *Manager) writeFIFO(ctx context.Context, name string, data []byte, deadline time.Time) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := root.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
		if err == nil {
			written := 0
			for written < len(data) {
				n, werr := f.Write(data[written:])
				if n > 0 {
					written += n
				}
				if werr != nil {
					if errors.Is(werr, syscall.EAGAIN) || errors.Is(werr, syscall.EWOULDBLOCK) {
						if time.Now().After(deadline) {
							_ = f.Close()
							return errors.New("timeout writing session command")
						}
						if err := ctx.Err(); err != nil {
							_ = f.Close()
							return err
						}
						time.Sleep(10 * time.Millisecond)
						continue
					}
					_ = f.Close()
					return werr
				}
				if n == 0 {
					if time.Now().After(deadline) {
						_ = f.Close()
						return errors.New("timeout writing session command")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			return f.Close()
		}
		if !errors.Is(err, syscall.ENXIO) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("session shell is not ready")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (m *Manager) readWindowRuntimeRoot(root *os.Root, name string, start, max int64) (string, bool, error) {
	f, st, err := openRegularFile(root, name, os.O_RDONLY)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	if st.Size() <= start {
		return "", false, nil
	}
	truncated := false
	if max > 0 && st.Size()-start > max {
		truncated = true
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", truncated, err
	}
	data, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return string(data), truncated, err
	}
	return string(data), truncated, nil
}

func (m *Manager) statRuntime(name string) (os.FileInfo, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Lstat(name)
}

func (m *Manager) truncateSessionOutput(id string) {
	name := "sessions/" + id + "/out"
	st, err := m.statRuntime(name)
	if err != nil || st.Size() == 0 {
		return
	}
	root, err := m.openRuntimeRoot()
	if err != nil {
		return
	}
	defer root.Close()
	f, _, err := openRegularFile(root, name, os.O_WRONLY)
	if err != nil {
		return
	}
	_ = f.Truncate(0)
	_ = f.Close()
}

// sessionProcessAlive reports whether a persisted shell pid still belongs to
// this session and is alive. It prevents orphan cleanup after a restart from
// deleting a session that is still being used.
func (m *Manager) sessionProcessAlive(ctx context.Context, sessionID, generation string) bool {
	if generation == "" {
		return false
	}
	if !m.isLocal() && m.docker() == nil {
		return false
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" {
		return false
	}
	script := fmt.Sprintf(`dir=%s
gen=%s
self=$$
for f in "$dir/shell.pid" "$dir/keep.pid"; do
  [ -f "$f" ] || continue
  read p g < "$f" || continue
  [ "$g" = "$gen" ] || continue
  [ "$p" = "$self" ] && continue
  kill -0 "$p" 2>/dev/null || continue
  cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || continue
  case "$cmd" in
    *"sessions/%s "*|*"sessions/%s") exit 0 ;;
  esac
  fd0=$(readlink /proc/"$p"/fd/0 2>/dev/null) || continue
  case "$fd0" in
    *"sessions/%s/in"*) exit 0 ;;
  esac
done
exit 1`, shellQuote(m.runtimeExecDir()+"/sessions/"+sessionID), shellQuote(generation), sessionID, sessionID, sessionID)
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := m.execRaw(checkCtx, meta.ContainerID, []string{"sh", "-c", script})
	return err == nil && code == 0
}

// CleanupOrphanSessions removes session directories that are no longer
// registered in memory and have not changed for olderThan. The init lock
// prevents a concurrent sessionState from recreating a directory while it is
// being removed.
func (m *Manager) CleanupOrphanSessions(ctx context.Context, olderThan time.Duration) error {
	if olderThan <= 0 {
		return nil
	}
	if m.runtimeMode == "docker" && m.docker() == nil {
		// Without Docker we cannot verify whether a persisted shell is still
		// alive, so do not risk deleting an active session.
		return nil
	}
	m.sessInitMu.Lock()
	defer m.sessInitMu.Unlock()
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open("sessions")
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer dir.Close()
	cutoff := time.Now().Add(-olderThan)
	scanned := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(256)
		for _, e := range entries {
			scanned++
			if scanned > maxRuntimeScanEntries {
				return errors.New("session runtime contains too many entries")
			}
			if !sessionIDPattern.MatchString(e.Name()) {
				if info, ierr := e.Info(); ierr == nil && info.ModTime().Before(cutoff) {
					_ = removeAllContext(ctx, root, filepath.Join("sessions", e.Name()))
				}
				continue
			}
			if !e.IsDir() {
				continue
			}
			m.sessMu.Lock()
			_, live := m.sessions[e.Name()]
			m.sessMu.Unlock()
			if live {
				continue
			}
			info, ierr := e.Info()
			if ierr != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			generation := ""
			if b, err := m.readRuntimeLimit("sessions/"+e.Name()+"/shell.pid", 64); err == nil {
				if _, gen, err := parsePIDGeneration(string(b)); err == nil {
					generation = gen
				}
			}
			if m.sessionProcessAlive(ctx, e.Name(), generation) {
				continue
			}
			m.killSession(ctx, e.Name(), generation)
			if err := removeAllContext(ctx, root, filepath.Join("sessions", e.Name())); err != nil {
				return err
			}
			_ = m.store.DeleteSessionOwner(e.Name())
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// CloseSession terminates a persistent shell and removes its session files.
func (m *Manager) CloseSession(ctx context.Context, sessionID string, access SessionAccess) error {
	if !sessionIDPattern.MatchString(sessionID) {
		return errors.New("session_id must match [A-Za-z0-9_-]{1,64}")
	}
	session := m.getSession(sessionID)
	if session == nil {
		return m.closeOrphanSession(ctx, sessionID, access)
	}
	if !access.canUse(session) {
		return ErrSessionForbidden
	}
	// Signal cancellation first so a running or queued command returns
	// without waiting for the session to be removed.
	session.markClosed()
	if session.tryAcquire(5 * time.Second) {
		defer session.release()
	}
	session.setupMu.Lock()
	defer session.setupMu.Unlock()
	// Another close may have removed and replaced this session while we
	// waited. Never delete files that belong to a newer session.
	if !m.sessionCurrent(sessionID, session) {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	m.killSession(cleanupCtx, sessionID, session.generation)
	if err := m.removeRuntimeAll("sessions/" + sessionID); err != nil {
		return err
	}
	_ = m.store.DeleteSessionOwner(sessionID)
	m.sessMu.Lock()
	if m.sessions[sessionID] == session {
		delete(m.sessions, sessionID)
	}
	m.sessMu.Unlock()
	return nil
}

func (m *Manager) closeOrphanSession(ctx context.Context, sessionID string, access SessionAccess) error {
	m.sessMu.Lock()
	if s := m.sessions[sessionID]; s != nil {
		m.sessMu.Unlock()
		return m.CloseSession(ctx, sessionID, access)
	}
	m.sessMu.Unlock()

	// Block new session creation for this id until the orphan files are gone.
	m.sessInitMu.Lock()
	defer m.sessInitMu.Unlock()

	m.sessMu.Lock()
	if m.sessions == nil {
		m.sessions = make(map[string]*shellSession)
	}
	if s := m.sessions[sessionID]; s != nil {
		m.sessMu.Unlock()
		return m.CloseSession(ctx, sessionID, access)
	}
	m.sessMu.Unlock()

	owner, ownerErr := m.store.GetSessionOwner(sessionID)
	ownerKnown := ownerErr == nil
	if ownerErr != nil && !errors.Is(ownerErr, db.ErrNotFound) {
		return fmt.Errorf("read session owner: %w", ownerErr)
	}
	if !ownerKnown {
		if b, err := m.readRuntimeLimit("sessions/"+sessionID+"/owner", 64); err == nil {
			if parsed, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && parsed != 0 {
				owner = parsed
				ownerKnown = true
			}
		}
	}
	if ownerKnown && !access.Admin && owner != access.UserID {
		return ErrSessionForbidden
	}
	if !ownerKnown && m.sessionRuntimeExists(sessionID) && !access.Admin {
		return ErrSessionForbidden
	}
	// Publish a closed tombstone so a concurrent sessionState cannot create
	// the same id while its old files are being removed.
	tomb := newShellSession(sessionID, owner, access.KeyID)
	tomb.closed = true
	m.sessMu.Lock()
	m.sessions[sessionID] = tomb
	m.sessMu.Unlock()

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	generation := ""
	if b, err := m.readRuntimeLimit("sessions/"+sessionID+"/shell.pid", 64); err == nil {
		if _, gen, err := parsePIDGeneration(string(b)); err == nil {
			generation = gen
		}
	}
	m.killSession(cleanupCtx, sessionID, generation)
	err := m.removeRuntimeAll("sessions/" + sessionID)
	if err == nil {
		_ = m.store.DeleteSessionOwner(sessionID)
	}
	m.sessMu.Lock()
	if m.sessions[sessionID] == tomb {
		delete(m.sessions, sessionID)
	}
	m.sessMu.Unlock()
	return err
}

func (m *Manager) killSession(ctx context.Context, sessionID, generation string) {
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" || (!m.isLocal() && m.docker() == nil) {
		return
	}
	for _, name := range []string{"shell.pid", "keep.pid"} {
		b, err := m.readRuntime("sessions/" + sessionID + "/" + name)
		if err != nil {
			continue
		}
		pid, gen, err := parsePIDGeneration(string(b))
		if err != nil {
			continue
		}
		// Require the generation written by this session. A missing or empty
		// generation means the pid cannot be attributed safely, so leave the
		// pid file alone instead of risking a kill of an unrelated process.
		if generation == "" || gen != generation {
			continue
		}
		killCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		script := fmt.Sprintf(`p=%d
id=%s
kill -0 "$p" 2>/dev/null || exit 1
cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || exit 1
case "$cmd" in
  *"sessions/$id "*|*"sessions/$id") ;;
  *)
    fd0=$(readlink /proc/"$p"/fd/0 2>/dev/null) || exit 1
    case "$fd0" in
      *"sessions/$id/in"*) ;;
      *) exit 1 ;;
    esac
    ;;
esac
kill -KILL -"$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null || true`, pid, shellQuote(sessionID))
		_, _, _ = m.execRaw(killCtx, meta.ContainerID, []string{"sh", "-c", script})
		cancel()
		_ = m.removeRuntime("sessions/" + sessionID + "/" + name)
	}
}

func parsePIDGeneration(raw string) (int, string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 || len(fields) > 2 {
		return 0, "", errors.New("invalid pid")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return 0, "", errors.New("invalid pid")
	}
	if len(fields) == 2 {
		return pid, fields[1], nil
	}
	return pid, "", nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

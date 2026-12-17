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
	maxSessionCommandBytes  = 60 << 10
	maxSessions             = 128
	maxSessionsPerUser      = 32
	maxSessionOutputBytes   = 8 << 20
	sessionReadWindow       = 256 << 10
	sessionLivenessPeriod   = 5 * time.Second
	maxSessionCleanupProbes = 512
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

// removeSessionIfCurrent drops a failed close from the registry. Keeping a
// closed entry forever would make the id impossible to recreate and would let
// it consume the global session quota. A later CloseSession can still clean
// the runtime directory through closeOrphanSession.
func (m *Manager) removeSessionIfCurrent(id string, s *shellSession) {
	m.sessMu.Lock()
	if m.sessions[id] == s {
		delete(m.sessions, id)
	}
	m.sessMu.Unlock()
}

func (m *Manager) sessionRuntimeExists(id string) bool {
	st, err := m.statRuntime("sessions/" + id)
	if err != nil {
		return false
	}
	return st.IsDir() || st.Mode()&os.ModeSymlink != 0
}

func (m *Manager) sessionState(id string, access SessionAccess) (*shellSession, error) {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	releaseUser, err := m.beginUserOperation(access.UserID)
	if err != nil {
		return nil, err
	}
	defer releaseUser()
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
	ownerInserted := false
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
		ownerInserted = true
	}
	cleanupFailed := func() {
		if existed {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = m.removeRuntimeAllContext(cleanupCtx, "sessions/"+id)
		cleanupCancel()
		if ownerInserted {
			_ = m.store.DeleteSessionOwner(id)
		}
	}
	if !access.Admin && ownerID != access.UserID {
		return nil, ErrSessionForbidden
	}
	if err := m.writeRuntime("sessions/"+id+"/owner", []byte(strconv.FormatInt(ownerID, 10)), 0o600); err != nil {
		cleanupFailed()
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
		cleanupFailed()
		return nil, fmt.Errorf("too many sessions (max %d); close unused sessions first", maxSessions)
	}
	if !access.Admin && m.countSessionsForUserLocked(access.UserID) >= maxSessionsPerUser {
		cleanupFailed()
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
func (m *Manager) ExecSession(ctx context.Context, command, sessionID string, timeout time.Duration, access SessionAccess) (res *ExecResult, retErr error) {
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
	cmdCtx, cancel := m.operationContext(ctx)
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
	if err := m.ensureSessionShell(cmdCtx, meta.ContainerID, sessionID, session.generation); err != nil {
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
	defer func() {
		if outFile != nil {
			_ = outFile.Close()
		}
	}()
	if f, _, err := openRegularFileNoSymlinks(runtimeRoot, outName, os.O_RDONLY); err == nil {
		if _, err := f.Seek(readOffset, io.SeekStart); err == nil {
			outFile = f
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
	quotaArmed := false
	defer func() {
		if !quotaArmed {
			return
		}
		if lifecycleLocked {
			m.lifecycle.RUnlock()
			lifecycleLocked = false
		}
		m.invalidateWorkspaceUsage()
		m.invalidateSessionQuota()
		if err := m.enforceWorkspaceQuota(); err != nil && retErr == nil {
			res, retErr = nil, err
		}
		if err := m.enforceSessionStorageQuotaFor(context.Background(), sessionID); err != nil && retErr == nil {
			res, retErr = nil, err
		}
		if err := m.enforceJobsStorageQuota(); err != nil && retErr == nil {
			res, retErr = nil, err
		}
	}()
	quotaArmed = true
	writeDeadline := time.Now().Add(10 * time.Second)
	if err := m.writeFIFO(cmdCtx, "sessions/"+sessionID+"/in", []byte(payload), writeDeadline); err != nil {
		m.killSession(context.Background(), sessionID, session.generation)
		return nil, fmt.Errorf("write session: %w", err)
	}
	session.setupMu.Unlock()
	setupLocked = false

	parser := &sessionOutputParser{begin: []byte(begin), end: []byte(end), max: maxSessionOutputBytes}
	deadline := time.Now().Add(timeout)
	lastGrowth := time.Now()
	lastAliveCheck := time.Now()
	lastQuotaCheck := time.Now()
	sleep := 10 * time.Millisecond
	for {
		if time.Since(lastQuotaCheck) >= time.Second {
			lastQuotaCheck = time.Now()
			if qerr := m.enforceSessionStorageQuotaForLocked(cmdCtx, sessionID); qerr != nil && errors.Is(qerr, ErrQuotaExceeded) {
				m.killSession(context.Background(), sessionID, session.generation)
				_ = m.removeRuntimeAllContext(context.Background(), "sessions/"+sessionID)
				return nil, qerr
			}
		}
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
		if outFile != nil {
			// The sandbox can rename or replace out with a new inode. An open
			// descriptor would keep reading the old file forever, so compare
			// identities and reopen when the path points at a new file.
			if st, err := m.statRuntime(outName); err == nil {
				if fst, ferr := outFile.Stat(); ferr == nil && !os.SameFile(st, fst) {
					_ = outFile.Close()
					outFile = nil
					readOffset = 0
					if f, _, err := openRegularFileNoSymlinks(runtimeRoot, outName, os.O_RDONLY); err == nil {
						outFile = f
					}
				}
			}
			if outFile != nil {
				if st, err := outFile.Stat(); err == nil && st.Size() < readOffset {
					if _, err := outFile.Seek(0, io.SeekStart); err == nil {
						readOffset = 0
					}
				}
			}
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
				var nextStart int64
				s, _, nextStart, readErr = m.readWindowRuntimeRoot(runtimeRoot, outName, readOffset, sessionReadWindow)
				if s != "" {
					chunk = []byte(s)
				}
				// The shared tail of this loop advances readOffset by len(chunk).
				readOffset = nextStart - int64(len(chunk))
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
	// Verify the pid still belongs to this session. A bare kill -0 can match a
	// reused pid after the shell exited, which would keep a dead session alive.
	script := fmt.Sprintf(`p=%d
id=%s
kill -0 "$p" 2>/dev/null || exit 1
cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || cmd=""
case "$cmd" in
  *"sessions/$id "*|*"sessions/$id") exit 0 ;;
esac
fd0=$(readlink /proc/"$p"/fd/0 2>/dev/null) || fd0=""
case "$fd0" in
  *"sessions/$id/in"*) exit 0 ;;
esac
envs=$(tr '\000' '\n' < /proc/"$p"/environ 2>/dev/null) || envs=""
printf '%%s\n' "$envs" | grep -Fqx "AT_SESSION_ID=$id" && exit 0
exit 1`, pid, shellQuote(id))
	_, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", script})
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
	scratch   []byte
	output    []byte
	max       int
	truncated bool
	overflow  bool
}

func (p *sessionOutputParser) feed(chunk []byte) (bool, int, bool) {
	if p.max <= 0 {
		p.max = maxSessionOutputBytes
	}
	p.scratch = append(p.scratch[:0], p.pending...)
	p.scratch = append(p.scratch, chunk...)
	data := p.scratch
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

func (m *Manager) ensureSessionShell(ctx context.Context, containerID, id, generation string) error {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	script := sessionScript(id, generation, m.runtimeExecDir(), !m.isLocal())
	out, code, err := m.execRawWithCgroup(runCtx, containerID, []string{"sh", "-c", script}, "session-"+id, true)
	if err != nil {
		return fmt.Errorf("start session shell: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("start session shell failed (exit %d): %s", code, strings.TrimSpace(out))
	}
	return nil
}

func sessionScript(id, generation, runtimeDir string, requireHardening bool) string {
	require := "0"
	if requireHardening {
		require = "1"
	}
	return `#!/bin/sh
dir=` + shellQuote(runtimeDir+"/sessions/"+id) + `
gen='` + generation + `'
sid=` + shellQuote(id) + `
mkdir -p "$dir" || exit 1
for f in in out shell.pid keep.pid; do
  [ -L "$dir/$f" ] && exit 1
done
[ -p "$dir/in" ] || mkfifo "$dir/in" || exit 1
AT_SESSION_ID="$sid"
export AT_SESSION_ID
pid_matches() {
  p="$1"
  self=$$
  [ "$p" = "$self" ] && return 1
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
pid_alive() {
  [ -L "$1" ] && return 1
  [ -f "$1" ] || return 1
  read p g < "$1" || return 1
  [ "$g" = "$gen" ] || return 1
  pid_matches "$p"
}
kill_stale() {
  [ -L "$1" ] && return 0
  [ -f "$1" ] || return 0
  read p g < "$1" || return 0
  case "$p" in
    ''|*[!0-9]*) return 0 ;;
  esac
  [ "$p" -gt 1 ] || return 0
  # Generation changes on every control-process restart. Match the process
  # itself so an old shell from the previous process is replaced instead of
  # leaving two readers on the same FIFO.
  pid_matches "$p" || return 0
  kill -TERM -"$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null || true
  i=0
  while [ "$i" -lt 10 ]; do
    kill -0 "$p" 2>/dev/null || return 0
    i=$((i+1))
    sleep 0.05
  done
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
  [ -L "$dir/out" ] && exit 1
  : >> "$dir/out"
  if ! command -v python3 >/dev/null 2>&1; then
    echo 'python3 is required for sandbox sessions' >&2
    exit 1
  fi
  AT_SUPERVISOR_REQUIRE_HARDENING=` + require + ` setsid python3 -c ` + shellQuote(supervisorLoopScript) + ` ` + shellQuote("exec sh < "+shellQuote(runtimeDir+"/sessions/"+id+"/in")+" 2>&1 | cat >> "+shellQuote(runtimeDir+"/sessions/"+id+"/out")) + ` ` + shellQuote(runtimeDir+"/sessions/"+id) + ` >/dev/null 2>&1 &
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
		f, err := openBeneathNoSymlinks(root.Name(), name, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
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

// readWindowRuntimeRoot reads from start and returns the offset the caller
// should use next. If the sandbox user truncates the output file, the offset is
// reset to zero so new output is not hidden behind the old, larger position.
func (m *Manager) readWindowRuntimeRoot(root *os.Root, name string, start, max int64) (string, bool, int64, error) {
	f, st, err := openRegularFileNoSymlinks(root, name, os.O_RDONLY)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, start, nil
		}
		return "", false, start, err
	}
	defer f.Close()
	if st.Size() < start {
		start = 0
	}
	if st.Size() <= start {
		return "", false, start, nil
	}
	truncated := false
	if max > 0 && st.Size()-start > max {
		truncated = true
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", truncated, start, err
	}
	data, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return string(data), truncated, start + int64(len(data)), err
	}
	return string(data), truncated, start + int64(len(data)), nil
}

func (m *Manager) statRuntime(name string) (os.FileInfo, error) {
	// Polling calls this every few milliseconds; avoid the full runtime
	// directory health check on the hot path. Setup paths call
	// ensureRuntimeDirs explicitly and repair missing directories.
	root, err := os.OpenRoot(m.runtimeRootDir())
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
	f, _, err := openRegularFileNoSymlinks(root, name, os.O_WRONLY)
	if err != nil {
		return
	}
	_ = f.Truncate(0)
	_ = f.Close()
}

// sessionProcessAlive reports whether a persisted shell pid still belongs to
// this session and is alive. It prevents orphan cleanup after a restart from
// deleting a session that is still being used.
func (m *Manager) sessionProcessAlive(ctx context.Context, sessionID, generation string) (bool, error) {
	if !m.sessionHasPIDFiles(sessionID) {
		// The sandbox user can delete or replace the pid files. Fall back to a
		// process-table scan before declaring a persisted session dead.
		return m.sessionProcessScan(ctx, sessionID)
	}
	if !m.isLocal() && m.docker() == nil {
		return false, errors.New("docker is not available")
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil {
		return false, fmt.Errorf("read sandbox metadata: %w", err)
	}
	if meta.ContainerID == "" {
		return false, errors.New("sandbox container is not available")
	}
	script := fmt.Sprintf(`dir=%s
gen=%s
self=$$
mismatch=0
incomplete=0
for f in "$dir/shell.pid" "$dir/keep.pid"; do
  if [ -L "$f" ]; then incomplete=1; continue; fi
  if [ ! -f "$f" ]; then incomplete=1; continue; fi
  if ! read p g < "$f"; then incomplete=1; continue; fi
  case "$p" in ''|*[!0-9]*) incomplete=1; continue ;; esac
  [ "$p" -gt 1 ] || { incomplete=1; continue; }
  if [ -n "$gen" ] && [ "$g" != "$gen" ]; then mismatch=1; continue; fi
  [ "$p" = "$self" ] && continue
  kill -0 "$p" 2>/dev/null || continue
  cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || { incomplete=1; continue; }
  case "$cmd" in
    *"sessions/%s "*|*"sessions/%s") exit 0 ;;
  esac
  fd0=$(readlink /proc/"$p"/fd/0 2>/dev/null) || { incomplete=1; continue; }
  case "$fd0" in
    *"sessions/%s/in"*) exit 0 ;;
  esac
  envs=$(tr '\000' '\n' < /proc/"$p"/environ 2>/dev/null) || { incomplete=1; continue; }
  printf '%%s\n' "$envs" | grep -Fqx "AT_SESSION_ID=%s" && exit 0
done
[ "$mismatch" = 1 ] && exit 2
[ "$incomplete" = 1 ] && exit 2
exit 1`, shellQuote(m.runtimeExecDir()+"/sessions/"+sessionID), shellQuote(generation), sessionID, sessionID, sessionID, sessionID)
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := m.execRaw(checkCtx, meta.ContainerID, []string{"sh", "-c", script})
	if err != nil {
		return false, fmt.Errorf("probe session process: %w", err)
	}
	switch code {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		// A malformed or replaced pid file must not make cleanup skip the
		// session forever. Scan the process table instead.
		return m.sessionProcessScan(ctx, sessionID)
	}
}

func (m *Manager) sessionProcessScan(ctx context.Context, sessionID string) (bool, error) {
	if m.isLocal() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return len(scanLocalProcesses(func(pid int) bool { return localPIDMatchesSession(pid, sessionID) })) > 0, nil
	}
	if !m.isLocal() && m.docker() == nil {
		// Docker-mode cleanup refuses to run without a daemon, so there is no
		// live process that this process could safely observe.
		return false, nil
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil && !m.isLocal() {
		return false, fmt.Errorf("read sandbox metadata: %w", err)
	}
	containerID := ""
	if meta != nil {
		containerID = meta.ContainerID
	}
	script := fmt.Sprintf(`dir=%s
sid=%s
self=$$
for p in /proc/[0-9]*; do
  [ "${p##*/}" = "$self" ] && continue
  cmd=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null) || continue
  case "$cmd" in
    *"sessions/$sid "*|*"sessions/$sid") exit 0 ;;
  esac
  fd0=$(readlink "$p/fd/0" 2>/dev/null) || continue
  case "$fd0" in
    *"sessions/$sid/in"*) exit 0 ;;
  esac
  envs=$(tr '\000' '\n' < "$p/environ" 2>/dev/null) || continue
  printf '%%s\n' "$envs" | grep -Fqx "AT_SESSION_ID=$sid" && exit 0
done
exit 1`, shellQuote(m.runtimeExecDir()+"/sessions/"+sessionID), shellQuote(sessionID))
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", script})
	if err != nil {
		return false, fmt.Errorf("scan session processes: %w", err)
	}
	return code == 0, nil
}

func (m *Manager) killSessionProcesses(ctx context.Context, sessionID string) (bool, error) {
	if m.isLocal() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		cgroupOK := killLocalCgroup("session-" + sessionID)
		pids := scanLocalProcesses(func(pid int) bool { return localPIDMatchesSession(pid, sessionID) })
		return killLocalPIDs(pids) || !cgroupOK, nil
	}
	if !m.isLocal() && m.docker() == nil {
		return false, errors.New("docker is not available")
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil && !m.isLocal() {
		return false, fmt.Errorf("read sandbox metadata: %w", err)
	}
	containerID := ""
	if meta != nil {
		containerID = meta.ContainerID
	}
	script := fmt.Sprintf(`dir=%s
sid=%s
self=$$
pids=""
for p in /proc/[0-9]*; do
  [ "${p##*/}" = "$self" ] && continue
  match=0
  cmd=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null) || cmd=""
  case "$cmd" in
    *"sessions/$sid "*|*"sessions/$sid") match=1 ;;
  esac
  if [ "$match" = 0 ]; then
    fd0=$(readlink "$p/fd/0" 2>/dev/null) || fd0=""
    case "$fd0" in
      *"sessions/$sid/in"*) match=1 ;;
    esac
  fi
  if [ "$match" = 0 ]; then
    envs=$(tr '\000' '\n' < "$p/environ" 2>/dev/null) || envs=""
    printf '%%s\n' "$envs" | grep -Fqx "AT_SESSION_ID=$sid" && match=1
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
exit 0`, shellQuote(m.runtimeExecDir()+"/sessions/"+sessionID), shellQuote(sessionID))
	killCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, code, err := m.execRaw(killCtx, containerID, []string{"sh", "-c", script})
	if err != nil {
		return false, fmt.Errorf("kill session processes: %w", err)
	}
	return code != 0, nil
}

// CleanupOrphanSessions removes session directories that are no longer
// registered in memory and have not changed for olderThan. The init lock
// prevents a concurrent sessionState from recreating a directory while it is
// being removed.
func (m *Manager) CleanupOrphanSessions(ctx context.Context, olderThan time.Duration) error {
	if olderThan <= 0 {
		return nil
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	if m.runtimeMode == "docker" && m.docker() == nil {
		// Without Docker we cannot verify whether a persisted shell is still
		// alive, so do not risk deleting an active session.
		return nil
	}
	cutoff := time.Now().Add(-olderThan)
	m.cleanupStaleSessionOwners(ctx, cutoff)
	type candidate struct {
		name       string
		generation string
	}
	var (
		candidates []candidate
		junk       []string
	)
	// Collect candidates under the init lock, then release it while probing.
	// A malicious tree of old session directories must not block new session
	// creation for minutes of execRaw timeouts.
	m.sessInitMu.Lock()
	root, err := m.openRuntimeRoot()
	if err != nil {
		m.sessInitMu.Unlock()
		return err
	}
	dir, err := root.Open("sessions")
	if err != nil {
		root.Close()
		m.sessInitMu.Unlock()
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	scanned := 0
	truncated := false
	for {
		if err := ctx.Err(); err != nil {
			dir.Close()
			root.Close()
			m.sessInitMu.Unlock()
			return err
		}
		entries, readErr := dir.ReadDir(256)
		for _, e := range entries {
			scanned++
			if scanned > maxRuntimeScanEntries {
				// Process the entries found so far, then let the next run
				// continue from the reduced directory. Returning an error
				// here would let a junk-filled directory disable cleanup
				// permanently.
				truncated = true
				break
			}
			if !sessionIDPattern.MatchString(e.Name()) {
				if info, ierr := e.Info(); ierr == nil && info.ModTime().Before(cutoff) {
					junk = append(junk, e.Name())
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
			candidates = append(candidates, candidate{name: e.Name(), generation: generation})
		}
		if truncated {
			break
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			dir.Close()
			root.Close()
			m.sessInitMu.Unlock()
			return readErr
		}
	}
	dir.Close()
	root.Close()
	m.sessInitMu.Unlock()

	// Invalid entries cannot be claimed by sessionState, so delete them after
	// releasing the global init lock as well. Recursive deletion of a large
	// attacker-controlled tree must not block new session creation.
	if len(junk) > 0 {
		if junkRoot, err := m.openRuntimeRoot(); err == nil {
			mounts, mountErr := mountPointsChecked()
			for _, name := range junk {
				if mountErr == nil {
					_ = removeAllContextMounts(ctx, junkRoot, filepath.Join("sessions", name), mounts)
				} else {
					_ = removeAllContext(ctx, junkRoot, filepath.Join("sessions", name))
				}
			}
			junkRoot.Close()
		}
	}

	probes := 0
	for _, c := range candidates {
		if probes >= maxSessionCleanupProbes {
			return nil
		}
		probes++
		alive, probeErr := m.sessionProcessAlive(ctx, c.name, c.generation)
		if probeErr != nil || alive {
			continue
		}
		// Publish a closed tombstone under sessMu instead of holding the global
		// init lock while killing and recursively deleting. A concurrent
		// sessionState either observes the live session and is skipped above,
		// or observes this tombstone after its disk writes and refuses to start
		// a shell. The tombstone is removed on both success and failure.
		m.sessMu.Lock()
		if m.sessions == nil {
			m.sessions = make(map[string]*shellSession)
		}
		if _, live := m.sessions[c.name]; live {
			m.sessMu.Unlock()
			continue
		}
		tomb := newShellSession(c.name, 0, nil)
		tomb.closed = true
		m.sessions[c.name] = tomb
		m.sessMu.Unlock()

		root, err := m.openRuntimeRoot()
		if err == nil {
			if err := m.killSession(ctx, c.name, c.generation); err == nil {
				if err := removeAllContext(ctx, root, filepath.Join("sessions", c.name)); err == nil {
					_ = m.store.DeleteSessionOwner(c.name)
				}
			}
			root.Close()
		}
		m.sessMu.Lock()
		if m.sessions[c.name] == tomb {
			delete(m.sessions, c.name)
		}
		m.sessMu.Unlock()
	}
	return nil
}

// cleanupStaleSessionOwners deletes ownership rows whose runtime directory has
// disappeared and whose update timestamp is older than the cleanup cutoff.
func (m *Manager) cleanupStaleSessionOwners(ctx context.Context, cutoff time.Time) {
	ids, err := m.store.ListSessionOwnersBefore(cutoff.Unix(), 256)
	if err != nil {
		return
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return
		}
		m.sessMu.Lock()
		_, live := m.sessions[id]
		m.sessMu.Unlock()
		if live || m.sessionRuntimeExists(id) {
			continue
		}
		_ = m.store.DeleteSessionOwner(id)
	}
}

// CloseSession terminates a persistent shell and removes its session files.
func (m *Manager) CloseSession(ctx context.Context, sessionID string, access SessionAccess) error {
	if !sessionIDPattern.MatchString(sessionID) {
		return errors.New("session_id must match [A-Za-z0-9_-]{1,64}")
	}
	m.lifecycle.RLock()
	session := m.getSession(sessionID)
	if session == nil {
		m.lifecycle.RUnlock()
		return m.closeOrphanSession(ctx, sessionID, access)
	}
	defer m.lifecycle.RUnlock()
	return m.closeSessionLocked(ctx, sessionID, session, access)
}

// closeSessionLocked performs a close while the caller holds lifecycle.RLock.
func (m *Manager) closeSessionLocked(ctx context.Context, sessionID string, session *shellSession, access SessionAccess) error {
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
	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := m.killSession(cleanupCtx, sessionID, session.generation); err != nil {
		m.removeSessionIfCurrent(sessionID, session)
		return err
	}
	if err := m.removeRuntimeAllContext(cleanupCtx, "sessions/"+sessionID); err != nil {
		m.removeSessionIfCurrent(sessionID, session)
		return err
	}
	_ = m.store.DeleteSessionOwner(sessionID)
	m.removeSessionIfCurrent(sessionID, session)
	return nil
}

// CloseUserSessions terminates every runtime shell owned by a user. It is
// called after account deletion and credential rotation so deleted users do
// not keep interactive shells alive.
func (m *Manager) CloseUserSessions(ctx context.Context, userID int64) error {
	ids := make(map[string]struct{})
	m.sessMu.Lock()
	for id, s := range m.sessions {
		if s.userID == userID && !s.isClosed() {
			ids[id] = struct{}{}
		}
	}
	m.sessMu.Unlock()
	var errs []error
	if owners, err := m.store.ListSessionOwnersForUser(userID); err != nil {
		// Close the in-memory sessions we already found instead of aborting
		// the whole cleanup on a transient database error.
		errs = append(errs, fmt.Errorf("list session owners: %w", err))
	} else {
		for _, id := range owners {
			ids[id] = struct{}{}
		}
	}
	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	sem := make(chan struct{}, 4)
	for id := range ids {
		if err := ctx.Err(); err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
			break
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := m.CloseSession(ctx, id, SessionAccess{UserID: userID, Admin: true}); err != nil && !errors.Is(err, db.ErrNotFound) {
				mu.Lock()
				errs = append(errs, fmt.Errorf("close session %s: %w", id, err))
				mu.Unlock()
			}
		}(id)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// KillUserJobs terminates every background job owned by a user.
func (m *Manager) KillUserJobs(ctx context.Context, userID int64) error {
	running, err := m.store.ListRunningJobsForUser(userID)
	if err != nil {
		return err
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	sem := make(chan struct{}, 4)
	for _, job := range running {
		if err := ctx.Err(); err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
			break
		}
		wg.Add(1)
		go func(job *db.Job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			killCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := m.killJob(killCtx, job.ID, job); err != nil {
				// Keep the job status unchanged so a retry (for example after a
				// transient Docker outage) still attempts to terminate the
				// process instead of skipping the row.
				mu.Lock()
				errs = append(errs, fmt.Errorf("kill job %s: %w", job.ID, err))
				mu.Unlock()
			}
		}(job)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// DeleteUserJobs removes the job rows and runtime files owned by a deleted
// account. Callers should terminate processes first with KillUserJobs.
func (m *Manager) DeleteUserJobs(ctx context.Context, userID int64) error {
	ids, err := m.store.ListJobIDsForUser(userID)
	if err != nil {
		return err
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	root, err := m.openRuntimeRoot()
	if err != nil {
		return fmt.Errorf("open runtime root: %w", err)
	}
	defer root.Close()
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := removeJobFilesRoot(ctx, root, id); err != nil {
			errs = append(errs, fmt.Errorf("delete job %s files: %w", id, err))
			continue
		}
		if err := m.store.DeleteJob(id); err != nil {
			errs = append(errs, fmt.Errorf("delete job %s: %w", id, err))
			continue
		}
		m.releaseJobStorage(id)
	}
	remaining, lerr := m.store.ListJobIDsForUser(userID)
	if lerr != nil {
		errs = append(errs, fmt.Errorf("verify job cleanup: %w", lerr))
	} else if len(remaining) > 0 {
		errs = append(errs, fmt.Errorf("%d job record(s) remain for user", len(remaining)))
	}
	return errors.Join(errs...)
}

func (m *Manager) closeOrphanSession(ctx context.Context, sessionID string, access SessionAccess) error {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	m.sessMu.Lock()
	if s := m.sessions[sessionID]; s != nil {
		m.sessMu.Unlock()
		return m.closeSessionLocked(ctx, sessionID, s, access)
	}
	m.sessMu.Unlock()

	// Serialize the owner check and tombstone publication with sessionState.
	// Kill and recursive deletion happen after releasing this global lock so a
	// large attacker-controlled directory cannot block new sessions.
	m.sessInitMu.Lock()
	initLocked := true
	defer func() {
		if initLocked {
			m.sessInitMu.Unlock()
		}
	}()

	m.sessMu.Lock()
	if m.sessions == nil {
		m.sessions = make(map[string]*shellSession)
	}
	if s := m.sessions[sessionID]; s != nil {
		m.sessMu.Unlock()
		return m.closeSessionLocked(ctx, sessionID, s, access)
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
	if !ownerKnown && !m.sessionRuntimeExists(sessionID) {
		// Nothing to clean and no owner to protect. Avoid a full /proc scan
		// for arbitrary nonexistent session ids.
		return nil
	}
	if !ownerKnown && !access.Admin {
		return ErrSessionForbidden
	}
	// Publish a closed tombstone so a concurrent sessionState cannot create
	// the same id while its old files are being removed.
	tomb := newShellSession(sessionID, owner, access.KeyID)
	tomb.closed = true
	m.sessMu.Lock()
	m.sessions[sessionID] = tomb
	m.sessMu.Unlock()
	m.sessInitMu.Unlock()
	initLocked = false

	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	generation := ""
	if b, err := m.readRuntimeLimit("sessions/"+sessionID+"/shell.pid", 64); err == nil {
		if _, gen, err := parsePIDGeneration(string(b)); err == nil {
			generation = gen
		}
	}
	if err := m.killSession(cleanupCtx, sessionID, generation); err != nil {
		m.sessMu.Lock()
		if m.sessions[sessionID] == tomb {
			delete(m.sessions, sessionID)
		}
		m.sessMu.Unlock()
		return err
	}
	err := m.removeRuntimeAllContext(cleanupCtx, "sessions/"+sessionID)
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

func (m *Manager) sessionHasPIDFiles(sessionID string) bool {
	for _, name := range []string{"shell.pid", "keep.pid"} {
		if _, err := m.readRuntimeLimit("sessions/"+sessionID+"/"+name, 64); err == nil {
			return true
		}
	}
	return false
}

func (m *Manager) killSession(ctx context.Context, sessionID, generation string) error {
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			if m.isLocal() {
				alive, scanErr := m.killSessionProcesses(ctx, sessionID)
				if scanErr != nil {
					return scanErr
				}
				if alive {
					return errors.New("session processes are still running")
				}
				return nil
			}
			if !m.sessionHasPIDFiles(sessionID) {
				return nil
			}
		}
		// Keep this distinct from db.ErrNotFound: CloseUserSessions ignores
		// ErrNotFound to tolerate an already-deleted session, and a missing
		// sandbox must surface as a cleanup failure.
		return fmt.Errorf("read sandbox metadata: %v", err)
	}
	if meta.ContainerID == "" {
		return errors.New("sandbox container is not available")
	}
	if !m.isLocal() && m.docker() == nil {
		return errors.New("docker is not available")
	}
	var firstErr error
	for _, name := range []string{"shell.pid", "keep.pid"} {
		b, err := m.readRuntimeLimit("sessions/"+sessionID+"/"+name, 64)
		if err != nil {
			// Missing, symlinked, FIFO or oversized pid files must not make
			// close silently skip a live shell. The process-table scan below
			// performs the ownership check.
			continue
		}
		pid, gen, err := parsePIDGeneration(string(b))
		if err != nil {
			continue
		}
		// When the generation is present it must match. Legacy pid files
		// without one still have to be attributable through cmdline or fd0;
		// the kill script verifies both before signaling.
		if generation != "" && gen != "" && gen != generation {
			// A replaced pid file must not hide a live shell from the
			// process-table scan below.
			continue
		}
		killCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		script := fmt.Sprintf(`p=%d
id=%s
kill -0 "$p" 2>/dev/null || exit 0
cmd=$(tr '\000' ' ' < /proc/"$p"/cmdline 2>/dev/null) || exit 1
case "$cmd" in
  *"sessions/$id "*|*"sessions/$id") ;;
  *)
    fd0=$(readlink /proc/"$p"/fd/0 2>/dev/null) || exit 1
    case "$fd0" in
      *"sessions/$id/in"*) ;;
      *) exit 2 ;;
    esac
    ;;
esac
kill -TERM -"$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null || true
i=0
while [ "$i" -lt 20 ]; do
  kill -0 "$p" 2>/dev/null || exit 0
  i=$((i+1))
  sleep 0.05
done
kill -KILL -"$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null || true
exit 0`, pid, shellQuote(sessionID))
		_, code, execErr := m.execRaw(killCtx, meta.ContainerID, []string{"sh", "-c", script})
		cancel()
		if execErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("kill session %s %s: %w", sessionID, name, execErr)
			}
			continue
		}
		if code == 1 {
			if firstErr == nil {
				firstErr = fmt.Errorf("kill session %s %s: cannot verify process", sessionID, name)
			}
			continue
		}
		if code == 2 {
			// The pid file no longer points at this session. Fall back to the
			// scan instead of deleting the only record of a live process.
			continue
		}
		_ = m.removeRuntime("sessions/" + sessionID + "/" + name)
	}
	// Always scan for descendants carrying AT_SESSION_ID / session path
	// markers. A command can start a new session with setsid and escape the
	// pid-file process groups even when shell.pid and keep.pid were valid.
	alive, scanErr := m.killSessionProcesses(ctx, sessionID)
	if scanErr != nil {
		if firstErr == nil {
			firstErr = scanErr
		}
	} else if alive && firstErr == nil {
		firstErr = fmt.Errorf("kill session %s: processes remain after scan", sessionID)
	}
	return firstErr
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

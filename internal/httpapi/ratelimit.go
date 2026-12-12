package httpapi

import (
	"sync"
	"time"
)

type loginEntry struct {
	failures     int
	inflight     int
	firstFailure time.Time
	blockedUntil time.Time
}

// loginLimiter tracks failed login attempts per key (IP + username).
type loginLimiter struct {
	mu         sync.Mutex
	entries    map[string]*loginEntry
	max        int
	maxEntries int
	window     time.Duration
	block      time.Duration
	now        func() time.Time
}

func newLoginLimiter(max int, window, block time.Duration) *loginLimiter {
	if max <= 0 {
		max = 5
	}
	if window <= 0 {
		window = 15 * time.Minute
	}
	if block <= 0 {
		block = 15 * time.Minute
	}
	return &loginLimiter{
		entries:    make(map[string]*loginEntry),
		max:        max,
		maxEntries: 10000,
		window:     window,
		block:      block,
		now:        time.Now,
	}
}

// allow reports whether a login attempt may proceed and, if blocked, how long
// the caller should wait before retrying.
func (l *loginLimiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		return true, 0
	}
	now := l.now()
	if e.blockedUntil.After(now) {
		return false, e.blockedUntil.Sub(now)
	}
	return true, 0
}

// begin reserves one in-flight attempt. The check and the reservation happen
// under the same lock, so concurrent requests cannot all pass the limit and
// then spend bcrypt CPU in parallel. Call finish exactly once with the result.
func (l *loginLimiter) begin(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= l.maxEntries {
			l.evictOldestLocked(now)
		}
		e = &loginEntry{firstFailure: now}
		l.entries[key] = e
	}
	if !e.blockedUntil.IsZero() && !e.blockedUntil.After(now) {
		// The cooldown has expired. Start a fresh window instead of keeping
		// the previous failure count, which would otherwise re-block the user
		// for another full block period.
		e.failures = 0
		e.firstFailure = now
		e.blockedUntil = time.Time{}
	}
	if e.blockedUntil.After(now) {
		return false, e.blockedUntil.Sub(now)
	}
	if now.Sub(e.firstFailure) > l.window {
		e.failures = 0
		e.firstFailure = now
	}
	if e.failures+e.inflight >= l.max {
		return false, l.block
	}
	e.inflight++
	return true, 0
}

// finish releases an in-flight attempt. Failures count toward the window;
// successful logins do not.
func (l *loginLimiter) finish(key string, success bool) {
	l.finishAttempt(key, success, false)
}

// finishCounted releases an in-flight attempt and counts it whether it
// succeeded or failed. Registration uses this so successful account creation
// also consumes the per-window budget.
func (l *loginLimiter) finishCounted(key string, success bool) {
	l.finishAttempt(key, success, true)
}

func (l *loginLimiter) finishAttempt(key string, success, count bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		return
	}
	if e.inflight > 0 {
		e.inflight--
	}
	if success && !count {
		return
	}
	now := l.now()
	if !e.blockedUntil.IsZero() && !e.blockedUntil.After(now) {
		e.failures = 0
		e.firstFailure = now
		e.blockedUntil = time.Time{}
	}
	if now.Sub(e.firstFailure) > l.window {
		e.failures = 0
		e.firstFailure = now
		e.blockedUntil = time.Time{}
	}
	e.failures++
	if e.failures >= l.max {
		e.blockedUntil = now.Add(l.block)
	}
}

func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= l.maxEntries {
			l.evictOldestLocked(now)
		}
		e = &loginEntry{firstFailure: now}
		l.entries[key] = e
	}
	if now.Sub(e.firstFailure) > l.window {
		e.failures = 0
		e.firstFailure = now
		e.blockedUntil = time.Time{}
	}
	e.failures++
	if e.failures >= l.max {
		e.blockedUntil = now.Add(l.block)
	}
}

func (l *loginLimiter) evictOldestLocked(now time.Time) {
	const sampleSize = 64
	var candidate string
	var candidateBlocked bool
	var candidateTime time.Time
	sampled := 0
	for k, e := range l.entries {
		blocked := e.blockedUntil.After(now)
		better := candidate == ""
		if !better && candidateBlocked && !blocked {
			better = true
		}
		if (blocked == candidateBlocked) && e.firstFailure.Before(candidateTime) {
			better = true
		}
		if better {
			candidate, candidateBlocked, candidateTime = k, blocked, e.firstFailure
		}
		sampled++
		if sampled >= sampleSize {
			break
		}
	}
	if candidate != "" {
		delete(l.entries, candidate)
	}
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}

// cleanup drops stale entries to bound memory usage.
func (l *loginLimiter) cleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for k, e := range l.entries {
		if e.blockedUntil.After(now) {
			continue
		}
		if now.Sub(e.firstFailure) > l.window {
			delete(l.entries, k)
		}
	}
}

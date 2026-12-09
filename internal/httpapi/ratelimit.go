package httpapi

import (
	"sync"
	"time"
)

type loginEntry struct {
	failures     int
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

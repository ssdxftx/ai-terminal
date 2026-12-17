package sandbox

import (
	"context"
	"sync"
)

// lifecycleLock is a context-aware reader/writer lock. Writers are preferred
// over new readers so a pending Reset cannot starve, while waiters can be
// canceled by an operation or HTTP context deadline.
type lifecycleLock struct {
	mu             sync.Mutex
	readers        int
	writer         bool
	waitingWriters int
	wake           chan struct{}
}

func (l *lifecycleLock) signalLocked() {
	if l.wake != nil {
		close(l.wake)
		l.wake = nil
	}
}

func (l *lifecycleLock) waitLocked() <-chan struct{} {
	if l.wake == nil {
		l.wake = make(chan struct{})
	}
	return l.wake
}

func (l *lifecycleLock) RLock() {
	_ = l.RLockContext(context.Background())
}

func (l *lifecycleLock) RLockContext(ctx context.Context) error {
	for {
		l.mu.Lock()
		if !l.writer && l.waitingWriters == 0 {
			l.readers++
			l.mu.Unlock()
			return nil
		}
		ch := l.waitLocked()
		l.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (l *lifecycleLock) RUnlock() {
	l.mu.Lock()
	if l.readers > 0 {
		l.readers--
	}
	l.signalLocked()
	l.mu.Unlock()
}

func (l *lifecycleLock) Lock() {
	_ = l.LockContext(context.Background())
}

func (l *lifecycleLock) LockContext(ctx context.Context) error {
	l.mu.Lock()
	l.waitingWriters++
	for {
		if !l.writer && l.readers == 0 {
			l.waitingWriters--
			l.writer = true
			l.mu.Unlock()
			return nil
		}
		ch := l.waitLocked()
		l.mu.Unlock()
		select {
		case <-ch:
			l.mu.Lock()
		case <-ctx.Done():
			l.mu.Lock()
			l.waitingWriters--
			l.signalLocked()
			l.mu.Unlock()
			return ctx.Err()
		}
	}
}

func (l *lifecycleLock) Unlock() {
	l.mu.Lock()
	l.writer = false
	l.signalLocked()
	l.mu.Unlock()
}

func (m *Manager) registerLifecycleCancel(cancel context.CancelFunc) func() {
	m.activeOpsMu.Lock()
	if m.activeOps == nil {
		m.activeOps = make(map[uint64]context.CancelFunc)
	}
	m.nextOpID++
	id := m.nextOpID
	m.activeOps[id] = cancel
	m.activeOpsMu.Unlock()
	return func() {
		m.activeOpsMu.Lock()
		delete(m.activeOps, id)
		m.activeOpsMu.Unlock()
	}
}

// cancelLifecycleOperations cancels long-running readers (execs, sessions,
// uploads) so a Reset or network change can take the exclusive lock promptly.
func (m *Manager) cancelLifecycleOperations() {
	m.activeOpsMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.activeOps))
	for _, cancel := range m.activeOps {
		cancels = append(cancels, cancel)
	}
	m.activeOpsMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// operationContext returns a child context registered for Reset cancellation.
func (m *Manager) operationContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	release := m.registerLifecycleCancel(cancel)
	return ctx, func() {
		cancel()
		release()
	}
}

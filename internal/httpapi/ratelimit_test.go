package httpapi

import (
	"testing"
	"time"
)

func TestLoginLimiterBoundsEntries(t *testing.T) {
	l := newLoginLimiter(5, time.Minute, time.Minute)
	l.maxEntries = 2
	l.fail("a")
	l.fail("b")
	l.fail("c")
	if len(l.entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(l.entries))
	}
}

func TestLoginLimiterReservesConcurrentAttempts(t *testing.T) {
	l := newLoginLimiter(5, time.Minute, time.Minute)
	for i := 0; i < 5; i++ {
		if ok, _ := l.begin("ip|127.0.0.1"); !ok {
			t.Fatalf("attempt %d should be reserved", i)
		}
	}
	if ok, _ := l.begin("ip|127.0.0.1"); ok {
		t.Fatal("concurrent attempts exceeded the limit")
	}
	for i := 0; i < 5; i++ {
		l.finish("ip|127.0.0.1", false)
	}
	if ok, _ := l.allow("ip|127.0.0.1"); ok {
		t.Fatal("IP should be blocked after failures")
	}
}

func TestSuccessfulLoginDoesNotResetIPFailures(t *testing.T) {
	l := newLoginLimiter(5, time.Minute, time.Minute)
	for i := 0; i < 4; i++ {
		l.fail("ip|127.0.0.1")
	}
	l.reset("127.0.0.1|alice")
	l.fail("ip|127.0.0.1")
	if ok, _ := l.allow("ip|127.0.0.1"); ok {
		t.Fatal("IP limit should remain after a successful user login")
	}
}

func TestLoginLimiterBlockExpiresOnBoundary(t *testing.T) {
	l := newLoginLimiter(2, 10*time.Minute, time.Minute)
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	l.begin("key")
	l.finish("key", false)
	l.begin("key")
	l.finish("key", false)
	if ok, _ := l.begin("key"); ok {
		t.Fatal("expected block")
	}
	now = now.Add(61 * time.Second)
	if ok, _ := l.begin("key"); !ok {
		t.Fatal("block should expire even while the failure window is still open")
	}
	l.finish("key", true)
}

func TestLoginLimiterCountsSuccessfulRegistration(t *testing.T) {
	l := newLoginLimiter(2, time.Minute, time.Minute)
	l.begin("register")
	l.finishCounted("register", true)
	l.begin("register")
	l.finishCounted("register", true)
	if ok, _ := l.begin("register"); ok {
		t.Fatal("successful registrations should consume the window budget")
	}
}

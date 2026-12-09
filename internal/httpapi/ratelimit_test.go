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

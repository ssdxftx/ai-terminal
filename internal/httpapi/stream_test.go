package httpapi

import "testing"

func TestMCPStreamLimits(t *testing.T) {
	s := &Server{}
	for i := 0; i < maxMCPStreamsPerKey; i++ {
		if !s.acquireStream(1) {
			t.Fatalf("acquire %d failed", i)
		}
	}
	if s.acquireStream(1) {
		t.Fatal("per-key limit was not enforced")
	}
	acquired := maxMCPStreamsPerKey
	for keyID := int64(100); s.acquireStream(keyID); keyID++ {
		acquired++
		if acquired > maxMCPStreams {
			t.Fatal("global limit was not enforced")
		}
	}
	if acquired != maxMCPStreams {
		t.Fatalf("acquired = %d, want %d", acquired, maxMCPStreams)
	}
	s.releaseStream(1)
	if !s.acquireStream(1) {
		t.Fatal("released slot was not reusable")
	}
}

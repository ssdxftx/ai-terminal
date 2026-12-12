package httpapi

import "testing"

func TestMCPStreamLimits(t *testing.T) {
	s := &Server{}
	for i := 0; i < maxMCPStreamsPerKey; i++ {
		if !s.acquireStream(1, 1) {
			t.Fatalf("acquire %d failed", i)
		}
	}
	if s.acquireStream(1, 1) {
		t.Fatal("per-key limit was not enforced")
	}
	if s.acquireStream(2, 1) {
		t.Fatal("per-user limit was not enforced")
	}
	acquired := maxMCPStreamsPerUser
	for keyID := int64(100); acquired < maxMCPStreams; keyID++ {
		userID := keyID
		if !s.acquireStream(keyID, userID) {
			t.Fatalf("acquire key %d failed at %d streams", keyID, acquired)
		}
		acquired++
	}
	if acquired != maxMCPStreams {
		t.Fatalf("acquired = %d, want %d", acquired, maxMCPStreams)
	}
	s.releaseStream(1, 1)
	if !s.acquireStream(1, 1) {
		t.Fatal("released slot was not reusable")
	}
}

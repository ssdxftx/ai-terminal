package mcp

import "testing"

func TestCancelSessionCallsRejectsLateRegistration(t *testing.T) {
	s := New(nil, nil, "", nil)
	const sessionID = "closed-legacy-session"
	canceled := false
	s.CancelSessionCalls(sessionID)
	token, ok, closed := s.beginToolCallSessionState(1, 2, sessionID, func() { canceled = true })
	if ok || !closed || token != 0 {
		t.Fatalf("begin after cancel = token=%d ok=%v closed=%v", token, ok, closed)
	}
	if canceled {
		t.Fatal("rejected late registration should not invoke cancel")
	}
}

func TestCancelSessionCallsCancelsActiveRegistration(t *testing.T) {
	s := New(nil, nil, "", nil)
	const sessionID = "active-legacy-session"
	canceled := false
	token, ok := s.beginToolCallSession(1, 2, sessionID, func() { canceled = true })
	if !ok || token == 0 {
		t.Fatalf("begin active call = token=%d ok=%v", token, ok)
	}
	s.CancelSessionCalls(sessionID)
	if !canceled {
		t.Fatal("active session call was not canceled")
	}
	s.endToolCallSession(1, 2, sessionID, token, func() {})
	if _, lateOK, lateClosed := s.beginToolCallSessionState(1, 2, sessionID, func() {}); lateOK || !lateClosed {
		t.Fatal("session should remain closed after cancellation")
	}
}

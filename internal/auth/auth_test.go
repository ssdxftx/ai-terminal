package auth

import "testing"

func TestPasswordHash(t *testing.T) {
	hash, err := HashPassword("secret-pass")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if !CheckPassword(hash, "secret-pass") {
		t.Fatal("expected password to match")
	}
	if CheckPassword(hash, "wrong") {
		t.Fatal("expected wrong password to fail")
	}
}

func TestValidateUsername(t *testing.T) {
	valid := []string{"admin", "user.name", "a-b_c", "abc123"}
	for _, name := range valid {
		if err := ValidateUsername(name); err != nil {
			t.Errorf("%q should be valid: %v", name, err)
		}
	}
	invalid := []string{"ab", "", "has space", "bad/slash", "emoji🙂"}
	for _, name := range invalid {
		if err := ValidateUsername(name); err == nil {
			t.Errorf("%q should be invalid", name)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	if err := ValidatePassword("short"); err == nil {
		t.Fatal("short password should fail")
	}
	if err := ValidatePassword("longenough"); err != nil {
		t.Fatalf("valid password rejected: %v", err)
	}
}

func TestAPIKey(t *testing.T) {
	plain, prefix, hash, err := NewAPIKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	if len(plain) < 20 || plain[:4] != "atm_" {
		t.Fatalf("unexpected key format: %q", plain)
	}
	if prefix != plain[:12] {
		t.Fatalf("prefix mismatch: %q vs %q", prefix, plain[:12])
	}
	if HashToken(plain) != hash {
		t.Fatal("hash mismatch")
	}
}

func TestBearerToken(t *testing.T) {
	if tok, ok := BearerToken("Bearer abc"); !ok || tok != "abc" {
		t.Fatalf("unexpected: %q %v", tok, ok)
	}
	if tok, ok := BearerToken("bearer xyz"); !ok || tok != "xyz" {
		t.Fatalf("case-insensitive bearer failed: %q %v", tok, ok)
	}
	for _, h := range []string{"", "Basic abc", "Bearer ", "Token abc"} {
		if _, ok := BearerToken(h); ok {
			t.Fatalf("%q should not be a bearer token", h)
		}
	}
}

func TestSessionToken(t *testing.T) {
	plain, hash, err := NewSessionToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	if len(plain) != 64 {
		t.Fatalf("expected 64 hex chars, got %d", len(plain))
	}
	if HashToken(plain) != hash {
		t.Fatal("session hash mismatch")
	}
}

func TestRandomIDRejectsNegativeSize(t *testing.T) {
	if _, err := RandomID(-1); err == nil {
		t.Fatal("negative size should fail")
	}
}

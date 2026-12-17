package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const (
	MinUsernameLen = 3
	MaxUsernameLen = 32
	MinPasswordLen = 8
	MaxPasswordLen = 72
)

var (
	ErrUsernameInvalid = errors.New("username must be 3-32 characters, letters, digits, dot, dash or underscore")
	ErrPasswordWeak    = errors.New("password must be at least 8 characters")
	ErrPasswordTooLong = errors.New("password must not exceed 72 bytes")
)

// ValidateUsername checks username format.
func ValidateUsername(name string) error {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) < MinUsernameLen || utf8.RuneCountInString(name) > MaxUsernameLen {
		return ErrUsernameInvalid
	}
	// Restrict usernames to ASCII so visually confusable Unicode names cannot
	// impersonate an administrator.
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '-' || r == '_':
		default:
			return ErrUsernameInvalid
		}
	}
	return nil
}

// ValidatePassword checks password strength.
func ValidatePassword(pw string) error {
	if utf8.RuneCountInString(pw) < MinPasswordLen {
		return ErrPasswordWeak
	}
	// bcrypt truncates at 72 bytes, so this bound stays byte-based.
	if len(pw) > MaxPasswordLen {
		return ErrPasswordTooLong
	}
	return nil
}

// HashPassword returns a bcrypt hash.
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// DummyPasswordHash is a valid bcrypt hash used to equalize login timing when
// the username does not exist. It does not correspond to any real account.
const DummyPasswordHash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"

// CheckPassword verifies a password against a bcrypt hash in constant time.
func CheckPassword(hash, pw string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw))
	return err == nil
}

func randomBytes(n int) ([]byte, error) {
	if n < 0 {
		return nil, errors.New("random byte count must be non-negative")
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// NewSessionToken returns a random token and its SHA-256 hash for storage.
func NewSessionToken() (plain, hash string, err error) {
	b, err := randomBytes(32)
	if err != nil {
		return "", "", err
	}
	plain = hex.EncodeToString(b)
	return plain, HashToken(plain), nil
}

// HashToken hashes an arbitrary token with SHA-256.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewAPIKey returns a new MCP key, its display prefix and its stored hash.
func NewAPIKey() (plain, prefix, hash string, err error) {
	b, err := randomBytes(24)
	if err != nil {
		return "", "", "", err
	}
	plain = "atm_" + hex.EncodeToString(b)
	prefix = plain[:12]
	return plain, prefix, HashToken(plain), nil
}

// ConstantTimeEqual compares two strings without leaking length or timing.
func ConstantTimeEqual(a, b string) bool {
	ah := sha256.Sum256([]byte(a))
	bh := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ah[:], bh[:]) == 1
}

// BearerToken extracts a bearer token from an Authorization header.
func BearerToken(header string) (string, bool) {
	const p = "Bearer "
	if len(header) <= len(p) || !strings.EqualFold(header[:len(p)], p) {
		return "", false
	}
	t := strings.TrimSpace(header[len(p):])
	if t == "" {
		return "", false
	}
	return t, true
}

// RandomID returns a hex id of n bytes, useful for job ids.
func RandomID(n int) (string, error) {
	b, err := randomBytes(n)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

package sandbox

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
)

const signingSecretKey = "signing.secret"

var (
	ErrSignatureInvalid = errors.New("invalid or expired signature")
)

func (m *Manager) signingSecret() (string, error) {
	m.secretMu.Lock()
	defer m.secretMu.Unlock()
	if m.secretValid && time.Since(m.secretAt) < 5*time.Minute {
		return m.secretValue, nil
	}
	secret, err := m.store.GetSetting(signingSecretKey, "")
	if err != nil {
		return "", err
	}
	if secret == "" {
		candidate, err := auth.RandomID(32)
		if err != nil {
			return "", err
		}
		secret, err = m.store.GetOrCreateSetting(signingSecretKey, candidate)
		if err != nil {
			return "", err
		}
	}
	m.secretValue = secret
	m.secretAt = time.Now()
	m.secretValid = true
	return secret, nil
}

// InvalidateAccessCache drops cached access-policy and signing settings after
// an administrator changes them.
func (m *Manager) InvalidateAccessCache() {
	m.accessMu.Lock()
	m.accessGen++
	m.accessValid = false
	m.accessMu.Unlock()
	m.secretMu.Lock()
	m.secretValid = false
	m.secretMu.Unlock()
}

// RotateSigningSecret replaces the HMAC key used for signed transfer and site
// links so links issued under the previous access policy can never validate
// again, even if temporary access is disabled and later re-enabled.
func (m *Manager) RotateSigningSecret() error {
	candidate, err := auth.RandomID(32)
	if err != nil {
		return err
	}
	if err := m.store.SetSetting(signingSecretKey, candidate); err != nil {
		return err
	}
	m.secretMu.Lock()
	m.secretValue = candidate
	m.secretAt = time.Now()
	m.secretValid = true
	m.secretMu.Unlock()
	m.accessMu.Lock()
	m.accessGen++
	m.accessValid = false
	m.accessMu.Unlock()
	return nil
}

func (m *Manager) sign(action, rel string, exp int64) (string, error) {
	secret, err := m.signingSecret()
	if err != nil {
		return "", err
	}
	payload := action + ":" + rel + ":" + strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// SignTransfer returns an expiry and signature for a path.
func (m *Manager) SignTransfer(action, rel string, ttl time.Duration) (int64, string, error) {
	if action != "up" && action != "upnew" && action != "down" && action != "view" && action != "site" && action != "archive" {
		return 0, "", fmt.Errorf("invalid transfer action %q", action)
	}
	exp := time.Now().Add(ttl).Unix()
	sig, err := m.sign(action, rel, exp)
	if err != nil {
		return 0, "", err
	}
	return exp, sig, nil
}

type siteToken struct {
	Path string `json:"p"`
	Exp  int64  `json:"e"`
	Sig  string `json:"s"`
}

// SignSite returns a signed token that serves a directory as a static site.
func (m *Manager) SignSite(rel string, ttl time.Duration) (string, int64, error) {
	exp := time.Now().Add(ttl).Unix()
	sig, err := m.sign("site", rel, exp)
	if err != nil {
		return "", 0, err
	}
	b, err := json.Marshal(siteToken{Path: rel, Exp: exp, Sig: sig})
	if err != nil {
		return "", 0, err
	}
	return base64.RawURLEncoding.EncodeToString(b), exp, nil
}

// VerifySite validates a static site token and returns its directory.
func (m *Manager) VerifySite(token string) (string, int64, error) {
	if len(token) > 8192 {
		return "", 0, ErrSignatureInvalid
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", 0, ErrSignatureInvalid
	}
	var t siteToken
	if err := json.Unmarshal(b, &t); err != nil {
		return "", 0, ErrSignatureInvalid
	}
	if t.Path == "" || time.Now().Unix() > t.Exp {
		return "", 0, ErrSignatureInvalid
	}
	enabled, _, err := m.AccessPolicy()
	if err != nil {
		return "", 0, err
	}
	if !enabled {
		return "", 0, ErrAccessDisabled
	}
	want, err := m.sign("site", t.Path, t.Exp)
	if err != nil {
		return "", 0, err
	}
	if !auth.ConstantTimeEqual(want, t.Sig) {
		return "", 0, ErrSignatureInvalid
	}
	return t.Path, t.Exp, nil
}

// VerifyTransfer validates a signature produced by SignTransfer.
func (m *Manager) VerifyTransfer(action, rel string, exp int64, sig string) error {
	// Reject expired links before touching the database or HMAC cache.
	if time.Now().Unix() > exp {
		return ErrSignatureInvalid
	}
	enabled, _, err := m.AccessPolicy()
	if err != nil {
		return err
	}
	if !enabled {
		return ErrAccessDisabled
	}
	want, err := m.sign(action, rel, exp)
	if err != nil {
		return err
	}
	if !auth.ConstantTimeEqual(want, sig) {
		return ErrSignatureInvalid
	}
	return nil
}

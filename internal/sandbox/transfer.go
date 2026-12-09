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
	secret, err := m.store.GetSetting(signingSecretKey, "")
	if err != nil {
		return "", err
	}
	if secret != "" {
		return secret, nil
	}
	candidate, err := auth.RandomID(32)
	if err != nil {
		return "", err
	}
	return m.store.GetOrCreateSetting(signingSecretKey, candidate)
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
	if action != "up" && action != "down" && action != "view" && action != "site" && action != "archive" {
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
	if enabled, _, err := m.AccessPolicy(); err != nil {
		return "", 0, err
	} else if !enabled {
		return "", 0, ErrAccessDisabled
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
	enabled, _, err := m.AccessPolicy()
	if err != nil {
		return err
	}
	if !enabled {
		return ErrAccessDisabled
	}
	if time.Now().Unix() > exp {
		return ErrSignatureInvalid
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

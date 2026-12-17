package sandbox

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	accessEnabledKey    = "access.enabled"
	accessMaxTTLKey     = "access.max_ttl"
	defaultAccessMaxTTL = 15 * time.Minute
	minAccessTTL        = time.Minute
	maxAccessTTL        = 24 * time.Hour
)

// ErrAccessDisabled is returned when the administrator has turned off
// temporary signed links.
var ErrAccessDisabled = errors.New("temporary access is disabled by the administrator")

// AccessPolicy returns whether signed links are enabled and the maximum TTL.
func (m *Manager) AccessPolicy() (bool, time.Duration, error) {
	for {
		m.accessMu.Lock()
		if m.accessValid && time.Since(m.accessAt) < 5*time.Second {
			enabled, maxTTL := m.accessEnabled, m.accessMaxTTL
			m.accessMu.Unlock()
			return enabled, maxTTL, nil
		}
		gen := m.accessGen
		m.accessMu.Unlock()
		enabled := true
		if v, err := m.store.GetSetting(accessEnabledKey, ""); err != nil {
			return false, 0, err
		} else if strings.TrimSpace(v) != "" {
			enabled = strings.EqualFold(strings.TrimSpace(v), "true")
		}
		maxTTL := defaultAccessMaxTTL
		if v, err := m.store.GetSetting(accessMaxTTLKey, ""); err != nil {
			return false, 0, err
		} else if strings.TrimSpace(v) != "" {
			if d, perr := time.ParseDuration(strings.TrimSpace(v)); perr == nil {
				maxTTL = d
			}
		}
		if maxTTL < minAccessTTL {
			maxTTL = minAccessTTL
		}
		if maxTTL > maxAccessTTL {
			maxTTL = maxAccessTTL
		}
		m.accessMu.Lock()
		if m.accessGen != gen {
			m.accessMu.Unlock()
			continue
		}
		m.accessEnabled = enabled
		m.accessMaxTTL = maxTTL
		m.accessAt = time.Now()
		m.accessValid = true
		m.accessMu.Unlock()
		return enabled, maxTTL, nil
	}
}

// ValidateAccessPolicy checks an access policy without persisting it.
func (m *Manager) ValidateAccessPolicy(maxTTL time.Duration) error {
	if maxTTL < minAccessTTL || maxTTL > maxAccessTTL {
		return fmt.Errorf("max_ttl must be between %s and %s", minAccessTTL, maxAccessTTL)
	}
	return nil
}

// AccessPolicyValues returns the settings map for an access policy.
func AccessPolicyValues(enabled bool, maxTTL time.Duration) map[string]string {
	v := "false"
	if enabled {
		v = "true"
	}
	return map[string]string{
		accessEnabledKey: v,
		accessMaxTTLKey:  maxTTL.String(),
	}
}

// SetAccessPolicy persists the administrator's temporary-access policy.
func (m *Manager) SetAccessPolicy(enabled bool, maxTTL time.Duration) error {
	if err := m.ValidateAccessPolicy(maxTTL); err != nil {
		return err
	}
	if err := m.store.SetSettings(AccessPolicyValues(enabled, maxTTL)); err != nil {
		return err
	}
	return m.RotateSigningSecret()
}

// ClampAccessTTL applies the administrator policy to a requested link TTL.
func (m *Manager) ClampAccessTTL(requested time.Duration) (time.Duration, error) {
	enabled, maxTTL, err := m.AccessPolicy()
	if err != nil {
		return 0, err
	}
	if !enabled {
		return 0, ErrAccessDisabled
	}
	if requested <= 0 || requested > maxTTL {
		return maxTTL, nil
	}
	if requested < minAccessTTL {
		return minAccessTTL, nil
	}
	return requested, nil
}

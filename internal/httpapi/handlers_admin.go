package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	out := make([]userView, 0, len(users))
	for _, u := range users {
		out = append(out, toUserView(u))
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	actor := userFrom(r)
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var body struct {
		Role            *string `json:"role"`
		Password        *string `json:"password"`
		CurrentPassword string  `json:"current_password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Role == nil && body.Password == nil {
		writeErr(w, http.StatusBadRequest, "nothing to update")
		return
	}
	target, err := s.store.GetUserByID(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}

	var passwordHash *string
	var finishPassword func(bool)
	if body.Password != nil {
		if target.ID == actor.ID {
			// Match /api/me/password and rate-limit attempts to guess the
			// administrator's current password through this endpoint too.
			userKey := "pwa|" + strconv.FormatInt(actor.ID, 10)
			ipKey := "pwip|" + s.clientIP(r)
			okUser, waitUser := s.passwordLimiter.begin(userKey)
			if !okUser {
				secs := int(waitUser.Seconds()) + 1
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				writeErr(w, http.StatusTooManyRequests, "too many attempts")
				return
			}
			okIP, waitIP := s.passwordLimiter.begin(ipKey)
			if !okIP {
				s.passwordLimiter.finish(userKey, true)
				secs := int(waitIP.Seconds()) + 1
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				writeErr(w, http.StatusTooManyRequests, "too many attempts")
				return
			}
			finishPassword = func(success bool) {
				s.passwordLimiter.finish(userKey, success)
				s.passwordLimiter.finish(ipKey, success)
			}
			if !s.acquireBcrypt(r.Context()) {
				finishPassword(true)
				return
			}
			valid := auth.CheckPassword(target.PasswordHash, body.CurrentPassword)
			s.releaseBcrypt()
			if !valid {
				finishPassword(false)
				writeErr(w, http.StatusBadRequest, "current password is incorrect")
				return
			}
		}
		if err := auth.ValidatePassword(*body.Password); err != nil {
			if finishPassword != nil {
				finishPassword(true)
			}
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if !s.acquireBcrypt(r.Context()) {
			if finishPassword != nil {
				finishPassword(true)
			}
			return
		}
		hash, err := auth.HashPassword(*body.Password)
		s.releaseBcrypt()
		if err != nil {
			if finishPassword != nil {
				finishPassword(true)
			}
			writeErr(w, http.StatusInternalServerError, "hash failed")
			return
		}
		passwordHash = &hash
	}
	if body.Role != nil && *body.Role != "admin" && *body.Role != "user" {
		if finishPassword != nil {
			finishPassword(true)
		}
		writeErr(w, http.StatusBadRequest, "role must be admin or user")
		return
	}

	s.adminMu.Lock()
	ok, err := s.store.UpdateUserAtomic(id, body.Role, passwordHash, passwordHash != nil)
	s.adminMu.Unlock()
	if finishPassword != nil {
		finishPassword(true)
	}
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "user not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if !ok {
		writeErr(w, http.StatusBadRequest, "cannot demote the last administrator")
		return
	}
	if body.Role != nil {
		_ = s.store.AddAudit(&actor.ID, nil, "user_role", target.Username+"->"+*body.Role, s.clientIP(r))
	}
	if body.Password != nil {
		_ = s.store.AddAudit(&actor.ID, nil, "user_password_reset", target.Username, s.clientIP(r))
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

const maxAuditOffset = 100000

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit := 100
	offset := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			offset = n
		}
	}
	if offset < 0 {
		offset = 0
	}
	if offset > maxAuditOffset {
		offset = maxAuditOffset
	}
	var logs []*db.AuditLog
	var err error
	if before, perr := strconv.ParseInt(r.URL.Query().Get("before_id"), 10, 64); perr == nil && before > 0 {
		logs, err = s.store.ListAuditBefore(before, limit)
	} else {
		logs, err = s.store.ListAudit(limit, offset)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	accessEnabled, accessMaxTTL, err := s.mgr.AccessPolicy()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	allowRegister, err := s.allowRegister()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"allow_register": allowRegister,
		"network":        s.mgr.Network(),
		"access": map[string]any{
			"enabled": accessEnabled,
			"max_ttl": accessMaxTTL.String(),
		},
		"limits": map[string]any{
			"image":        s.cfg.SandboxImage,
			"memory":       s.cfg.SandboxMemory,
			"cpus":         s.cfg.SandboxCPUs,
			"pids":         s.cfg.SandboxPidsLimit,
			"exec_timeout": s.cfg.ExecTimeout.String(),
			"output_limit": s.cfg.OutputLimit,
			"idle_timeout": s.cfg.SandboxIdleTimeout.String(),
			"workspace":    s.cfg.SandboxWorkspace,
		},
	})
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	actor := userFrom(r)
	var body struct {
		AllowRegister *bool   `json:"allow_register"`
		Network       *string `json:"network"`
		AccessEnabled *bool   `json:"access_enabled"`
		AccessMaxTTL  *string `json:"access_max_ttl"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}

	networkMode := ""
	if body.Network != nil {
		networkMode = strings.TrimSpace(*body.Network)
		if networkMode != "bridge" && networkMode != "none" {
			writeErr(w, http.StatusBadRequest, "network must be bridge or none")
			return
		}
	}

	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()

	oldEnabled, oldMaxTTL, err := s.mgr.AccessPolicy()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	accessEnabled := oldEnabled
	accessMaxTTL := oldMaxTTL
	updateAccess := body.AccessEnabled != nil || body.AccessMaxTTL != nil
	if updateAccess {
		if body.AccessEnabled != nil {
			accessEnabled = *body.AccessEnabled
		}
		if body.AccessMaxTTL != nil {
			parsed, err := time.ParseDuration(strings.TrimSpace(*body.AccessMaxTTL))
			if err != nil {
				writeErr(w, http.StatusBadRequest, "invalid access_max_ttl")
				return
			}
			accessMaxTTL = parsed
		}
		if err := s.mgr.ValidateAccessPolicy(accessMaxTTL); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	// Persist settings that do not recreate the container first. A network
	// failure must not roll back or prevent unrelated settings changes.
	values := make(map[string]string)
	if updateAccess {
		for k, v := range sandbox.AccessPolicyValues(accessEnabled, accessMaxTTL) {
			values[k] = v
		}
	}
	if body.AllowRegister != nil {
		v := "false"
		if *body.AllowRegister {
			v = "true"
		}
		values["allow_register"] = v
	}
	if len(values) > 0 {
		if err := s.store.SetSettings(values); err != nil {
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
	}
	if updateAccess {
		s.mgr.InvalidateAccessCache()
		_ = s.store.AddAudit(&actor.ID, nil, "settings",
			"access.enabled="+strconv.FormatBool(accessEnabled)+" access.max_ttl="+accessMaxTTL.String(), s.clientIP(r))
	}
	if body.AllowRegister != nil {
		_ = s.store.AddAudit(&actor.ID, nil, "settings", "allow_register="+strconv.FormatBool(*body.AllowRegister), s.clientIP(r))
	}

	if body.Network != nil {
		previousNetwork := s.mgr.Network()
		changed := previousNetwork != networkMode
		if changed {
			opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 9*time.Minute)
			unlock := s.mgr.LockAdminOps()
			err := s.mgr.ApplyNetwork(opCtx, networkMode)
			unlock()
			cancel()
			if err != nil {
				slog.Warn("network change failed; other settings were saved", "err", err, "network", networkMode)
				writeErr(w, http.StatusBadGateway, "network change failed; other settings were saved")
				return
			}
		}
		// Persist even when the in-memory mode already matches; the database
		// may still hold an older value after a failed previous write.
		if err := s.store.SetSetting(sandbox.NetworkSettingKey, networkMode); err != nil {
			if changed {
				rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), 2*time.Minute)
				unlock := s.mgr.LockAdminOps()
				if rollbackErr := s.mgr.ApplyNetwork(rollbackCtx, previousNetwork); rollbackErr != nil {
					slog.Error("network rollback failed after settings database error", "err", rollbackErr)
				}
				unlock()
				rollbackCancel()
			}
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
		if changed {
			_ = s.store.AddAudit(&actor.ID, nil, "settings", "network="+networkMode, s.clientIP(r))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

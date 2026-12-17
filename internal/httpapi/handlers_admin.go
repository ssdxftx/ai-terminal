package httpapi

import (
	"context"
	"errors"
	"fmt"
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
	limit := 1000
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	var beforeID int64
	if v := r.URL.Query().Get("before_id"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			beforeID = n
		}
	}
	if limit <= 0 {
		limit = 1000
	}
	if limit > 1000 {
		limit = 1000
	}
	users, err := s.store.ListUsersPage(limit+1, beforeID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	hasMore := len(users) > limit
	if hasMore {
		// ListUsersPage returns ascending ids; the extra row is the oldest.
		users = users[len(users)-limit:]
	}
	out := make([]userView, 0, len(users))
	for _, u := range users {
		out = append(out, toUserView(u))
	}
	resp := map[string]any{"users": out, "has_more": hasMore}
	if hasMore && len(users) > 0 {
		resp["next_before_id"] = users[0].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	actor := userFrom(r)
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var body struct {
		Role     *string `json:"role"`
		Password *string `json:"password"`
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
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "user not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if body.Password != nil && target.ID == actor.ID {
		// This endpoint revokes all sessions but cannot rotate the caller's
		// cookie, which would leave the administrator immediately signed out.
		writeErr(w, http.StatusBadRequest, "use /api/me/password to change your own password")
		return
	}

	var passwordHash *string
	if body.Password != nil {
		if err := auth.ValidatePassword(*body.Password); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if !s.acquireBcrypt(r.Context()) {
			writeErr(w, http.StatusServiceUnavailable, "server busy; retry shortly")
			return
		}
		hash, err := auth.HashPassword(*body.Password)
		s.releaseBcrypt()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "hash failed")
			return
		}
		passwordHash = &hash
	}
	if body.Role != nil && *body.Role != "admin" && *body.Role != "user" {
		writeErr(w, http.StatusBadRequest, "role must be admin or user")
		return
	}

	var expectedHash *string
	if passwordHash != nil {
		expectedHash = &target.PasswordHash
	}
	releaseLifecycle := func() {}
	if passwordHash != nil && s.mgr != nil {
		releaseLifecycle = s.mgr.BeginUserLifecycle(id)
	}
	defer releaseLifecycle()
	s.adminMu.Lock()
	ok, err := s.store.UpdateUserAtomic(id, body.Role, passwordHash, expectedHash, passwordHash != nil)
	s.adminMu.Unlock()
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "user not found")
			return
		}
		if errors.Is(err, db.ErrCredentialChanged) {
			writeErr(w, http.StatusConflict, "user credentials changed; retry with fresh data")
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
		// Role changes must cancel active MCP calls so role checks run again
		// with the new privileges.
		s.closeUserStreams(id)
		s.addAudit(&actor.ID, nil, "user_role", target.Username+"->"+*body.Role, s.clientIP(r))
	}
	if body.Password != nil {
		// Cancel by user first so a transient key-list error or a key created
		// concurrently cannot leave an old stream running.
		s.closeUserStreams(id)
		if latest, err := s.store.ListKeysByUser(id); err != nil {
			slog.Warn("list user keys after password reset failed", "err", err, "user_id", id)
		} else {
			for _, key := range latest {
				s.closeKeyStreams(key.ID)
			}
		}
		sessionsClosed := true
		if s.mgr != nil {
			cleanupCtx, cancel := context.WithTimeout(s.operationContext(), 20*time.Second)
			if err := s.mgr.CloseUserSessions(cleanupCtx, id); err != nil {
				sessionsClosed = false
				slog.Warn("close user sessions after password reset failed", "err", err, "user_id", id)
			}
			cancel()
		}
		s.addAudit(&actor.ID, nil, "user_password_reset", target.Username, s.clientIP(r))
		if !sessionsClosed {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error":           "password reset but runtime shell cleanup is incomplete",
				"updated":         true,
				"sessions_closed": false,
			})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	actor := userFrom(r)
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	if id == actor.ID {
		writeErr(w, http.StatusBadRequest, "cannot delete your own account")
		return
	}
	releaseLifecycle := func() {}
	if s.mgr != nil {
		releaseLifecycle = s.mgr.BeginUserLifecycle(id)
	}
	defer releaseLifecycle()

	s.adminMu.Lock()
	target, err := s.store.GetUserByID(id)
	retryCleanup := false
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			residual, rerr := s.store.HasUserRuntimeResiduals(id)
			if rerr != nil {
				s.adminMu.Unlock()
				writeErr(w, http.StatusInternalServerError, "database error")
				return
			}
			if !residual {
				s.adminMu.Unlock()
				writeErr(w, http.StatusNotFound, "user not found")
				return
			}
			retryCleanup = true
		} else {
			s.adminMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
	}
	if !retryCleanup {
		ok, derr := s.store.DeleteUserAtomic(id)
		if derr != nil {
			s.adminMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
		if !ok {
			s.adminMu.Unlock()
			writeErr(w, http.StatusBadRequest, "cannot delete the last administrator")
			return
		}
	}
	s.adminMu.Unlock()

	// Credentials and the account row are removed atomically above. Cancel any
	// active streams before the slow runtime cleanup so old calls stop
	// immediately.
	s.closeUserStreams(id)

	var cleanupErrs []error
	if s.mgr != nil {
		killCtx, killCancel := context.WithTimeout(s.operationContext(), 30*time.Second)
		if err := s.mgr.KillUserJobs(killCtx, id); err != nil {
			cleanupErrs = append(cleanupErrs, err)
			slog.Warn("kill user jobs after account deletion failed", "err", err, "user_id", id)
		}
		killCancel()
		closeCtx, closeCancel := context.WithTimeout(s.operationContext(), 30*time.Second)
		if err := s.mgr.CloseUserSessions(closeCtx, id); err != nil {
			cleanupErrs = append(cleanupErrs, err)
			slog.Warn("close user sessions after account deletion failed", "err", err, "user_id", id)
		}
		closeCancel()
		deleteCtx, deleteCancel := context.WithTimeout(s.operationContext(), 60*time.Second)
		if err := s.mgr.DeleteUserJobs(deleteCtx, id); err != nil {
			cleanupErrs = append(cleanupErrs, err)
			slog.Warn("delete user jobs after account deletion failed", "err", err, "user_id", id)
		}
		deleteCancel()
	}
	if retryCleanup {
		if len(cleanupErrs) == 0 {
			s.addAudit(&actor.ID, nil, "user_delete_cleanup", "user id "+strconv.FormatInt(id, 10), s.clientIP(r))
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "retried_cleanup": true})
			return
		}
	} else {
		if len(cleanupErrs) == 0 {
			if residual, rerr := s.store.HasUserRuntimeResiduals(id); rerr != nil {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("verify runtime cleanup: %w", rerr))
			} else if residual {
				cleanupErrs = append(cleanupErrs, errors.New("runtime residuals remain after cleanup"))
			}
		}
		s.addAudit(&actor.ID, nil, "user_delete", target.Username, s.clientIP(r))
	}
	if len(cleanupErrs) > 0 {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":   "account was deleted but runtime cleanup is incomplete",
			"deleted": true,
		})
		return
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
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	fetchLimit := limit + 1
	var logs []*db.AuditLog
	var err error
	if before, perr := strconv.ParseInt(r.URL.Query().Get("before_id"), 10, 64); perr == nil && before > 0 {
		logs, err = s.store.ListAuditBefore(before, fetchLimit)
	} else {
		logs, err = s.store.ListAudit(fetchLimit, offset)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	hasMore := len(logs) > limit
	if hasMore {
		logs = logs[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs, "has_more": hasMore})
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
		"runtime":        s.mgr.Runtime(),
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
	oldEnabled, oldMaxTTL, err := s.mgr.AccessPolicy()
	if err != nil {
		s.settingsMu.Unlock()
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
				s.settingsMu.Unlock()
				writeErr(w, http.StatusBadRequest, "invalid access_max_ttl")
				return
			}
			accessMaxTTL = parsed
		}
		if err := s.mgr.ValidateAccessPolicy(accessMaxTTL); err != nil {
			s.settingsMu.Unlock()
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
			s.settingsMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
	}
	if updateAccess {
		if err := s.mgr.RotateSigningSecret(); err != nil {
			s.settingsMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
		s.addAudit(&actor.ID, nil, "settings",
			"access.enabled="+strconv.FormatBool(accessEnabled)+" access.max_ttl="+accessMaxTTL.String(), s.clientIP(r))
	}
	if body.AllowRegister != nil {
		s.addAudit(&actor.ID, nil, "settings", "allow_register="+strconv.FormatBool(*body.AllowRegister), s.clientIP(r))
	}
	s.settingsMu.Unlock()

	if body.Network != nil {
		unlock := s.mgr.LockAdminOps()
		previousNetwork := s.mgr.Network()
		changed := previousNetwork != networkMode
		if !changed {
			// The frontend submits the network field with every settings
			// save. Do not invoke ApplyNetwork when the mode is unchanged; a
			// Docker outage must not turn an unrelated setting save into 502.
			if err := s.store.SetSetting(sandbox.NetworkSettingKey, networkMode); err != nil {
				unlock()
				writeErr(w, http.StatusInternalServerError, "database error")
				return
			}
			unlock()
		} else {
			opCtx, cancel := context.WithTimeout(s.operationContext(), 9*time.Minute)
			err := s.mgr.ApplyNetwork(opCtx, networkMode)
			cancel()
			if err != nil {
				unlock()
				slog.Warn("network change failed; other settings were saved", "err", err, "network", networkMode)
				writeJSON(w, http.StatusBadGateway, map[string]any{
					"error": "network change failed; other settings were saved",
					"saved": true,
				})
				return
			}
			if err := s.store.SetSetting(sandbox.NetworkSettingKey, networkMode); err != nil {
				rollbackCtx, rollbackCancel := context.WithTimeout(s.operationContext(), 2*time.Minute)
				if rollbackErr := s.mgr.ApplyNetwork(rollbackCtx, previousNetwork); rollbackErr != nil {
					slog.Error("network rollback failed after settings database error", "err", rollbackErr)
				}
				rollbackCancel()
				unlock()
				writeErr(w, http.StatusInternalServerError, "database error")
				return
			}
			s.addAudit(&actor.ID, nil, "settings", "network="+networkMode, s.clientIP(r))
			unlock()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

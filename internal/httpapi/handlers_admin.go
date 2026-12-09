package httpapi

import (
	"context"
	"errors"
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
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}

	var passwordHash *string
	if body.Password != nil {
		if err := auth.ValidatePassword(*body.Password); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		hash, err := auth.HashPassword(*body.Password)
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

	s.adminMu.Lock()
	ok, err := s.store.UpdateUserAtomic(id, body.Role, passwordHash, passwordHash != nil)
	s.adminMu.Unlock()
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
	accessEnabled, accessMaxTTL, _ := s.mgr.AccessPolicy()
	writeJSON(w, http.StatusOK, map[string]any{
		"allow_register": s.allowRegister(),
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

	var networkMode string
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

	oldNetwork := s.mgr.Network()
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
	if body.Network != nil {
		values[sandbox.NetworkSettingKey] = networkMode
	}
	// Persist every database-backed setting in one transaction so a partial
	// failure cannot leave allow_register and the access policy inconsistent.
	if len(values) > 0 {
		if err := s.store.SetSettings(values); err != nil {
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
	}
	if body.Network != nil {
		opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 9*time.Minute)
		defer cancel()
		if err := s.mgr.ApplyNetwork(opCtx, networkMode); err != nil {
			// Settings were committed; only the container operation failed.
			// Revert the network setting and live mode, leaving the rest intact.
			_ = s.store.SetSetting(sandbox.NetworkSettingKey, oldNetwork)
			rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			_ = s.mgr.ApplyNetwork(rollbackCtx, oldNetwork)
			rollbackCancel()
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if updateAccess {
		_ = s.store.AddAudit(&actor.ID, nil, "settings",
			"access.enabled="+strconv.FormatBool(accessEnabled)+" access.max_ttl="+accessMaxTTL.String(), s.clientIP(r))
	}
	if body.AllowRegister != nil {
		_ = s.store.AddAudit(&actor.ID, nil, "settings", "allow_register="+strconv.FormatBool(*body.AllowRegister), s.clientIP(r))
	}
	if body.Network != nil {
		_ = s.store.AddAudit(&actor.ID, nil, "settings", "network="+networkMode, s.clientIP(r))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

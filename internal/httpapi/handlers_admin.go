package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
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
		_ = s.store.AddAudit(&actor.ID, nil, "user_role", target.Username+"->"+*body.Role, clientIP(r))
	}
	if body.Password != nil {
		_ = s.store.AddAudit(&actor.ID, nil, "user_password_reset", target.Username, clientIP(r))
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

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
	logs, err := s.store.ListAudit(limit, offset)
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

	var accessEnabled bool
	var accessMaxTTL time.Duration
	updateAccess := body.AccessEnabled != nil || body.AccessMaxTTL != nil
	if updateAccess {
		enabled, maxTTL, err := s.mgr.AccessPolicy()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
		if body.AccessEnabled != nil {
			enabled = *body.AccessEnabled
		}
		if body.AccessMaxTTL != nil {
			parsed, err := time.ParseDuration(strings.TrimSpace(*body.AccessMaxTTL))
			if err != nil {
				writeErr(w, http.StatusBadRequest, "invalid access_max_ttl")
				return
			}
			maxTTL = parsed
		}
		if err := s.mgr.ValidateAccessPolicy(maxTTL); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		accessEnabled, accessMaxTTL = enabled, maxTTL
	}

	if updateAccess {
		if err := s.mgr.SetAccessPolicy(accessEnabled, accessMaxTTL); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = s.store.AddAudit(&actor.ID, nil, "settings",
			"access.enabled="+strconv.FormatBool(accessEnabled)+" access.max_ttl="+accessMaxTTL.String(), clientIP(r))
	}
	if body.AllowRegister != nil {
		v := "false"
		if *body.AllowRegister {
			v = "true"
		}
		if err := s.store.SetSetting("allow_register", v); err != nil {
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
		_ = s.store.AddAudit(&actor.ID, nil, "settings", "allow_register="+v, clientIP(r))
	}
	if body.Network != nil {
		if err := s.mgr.SetNetwork(r.Context(), networkMode); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = s.store.AddAudit(&actor.ID, nil, "settings", "network="+networkMode, clientIP(r))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

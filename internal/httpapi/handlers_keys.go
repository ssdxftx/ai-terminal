package httpapi

import (
	"errors"
	"net/http"
	"strings"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/perm"
)

const (
	maxKeysPerUser = 20
	maxKeyNameLen  = 64
)

type keyView struct {
	ID             int64    `json:"id"`
	UserID         int64    `json:"user_id"`
	Name           string   `json:"name"`
	KeyPrefix      string   `json:"key_prefix"`
	Permissions    int64    `json:"permissions"`
	PermissionKeys []string `json:"permission_keys"`
	Enabled        bool     `json:"enabled"`
	LastUsedAt     *int64   `json:"last_used_at"`
	CreatedAt      int64    `json:"created_at"`
}

func toKeyView(k *db.MCPKey) keyView {
	return keyView{
		ID: k.ID, UserID: k.UserID, Name: k.Name, KeyPrefix: k.KeyPrefix,
		Permissions: k.Permissions, PermissionKeys: perm.KeysFromMask(k.Permissions),
		Enabled: k.Enabled, LastUsedAt: k.LastUsedAt, CreatedAt: k.CreatedAt,
	}
}

func (s *Server) canManageKey(user *db.User, k *db.MCPKey) bool {
	return user.Role == "admin" || k.UserID == user.ID
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var keys []*db.MCPKey
	var err error
	if user.Role == "admin" && r.URL.Query().Get("all") == "1" {
		keys, err = s.store.ListAllKeys()
	} else {
		keys, err = s.store.ListKeysByUser(user.ID)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	out := make([]keyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, toKeyView(k))
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var body struct {
		Name        string   `json:"name"`
		Permissions []string `json:"permissions"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "default"
	}
	if len(name) > maxKeyNameLen {
		writeErr(w, http.StatusBadRequest, "key name is too long")
		return
	}
	releaseUser := func() {}
	if s.mgr != nil {
		var err error
		releaseUser, err = s.mgr.BeginUserOperation(user.ID)
		if err != nil {
			writeErr(w, http.StatusConflict, "account is being modified; retry")
			return
		}
	}
	defer releaseUser()
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if n, err := s.store.CountKeysByUser(user.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	} else if n >= maxKeysPerUser {
		writeErr(w, http.StatusTooManyRequests, "too many API keys")
		return
	}
	mask := perm.MaskFromKeys(body.Permissions)
	if user.Role != "admin" && perm.Has(mask, perm.ContainerReset) {
		writeErr(w, http.StatusForbidden, "container_reset is restricted to administrators")
		return
	}
	plain, prefix, hash, err := auth.NewAPIKey()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "key generation failed")
		return
	}
	key, created, err := s.store.CreateKeyLimited(user.ID, name, prefix, hash, mask, maxKeysPerUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if !created {
		writeErr(w, http.StatusTooManyRequests, "too many API keys")
		return
	}
	s.addAudit(&user.ID, &key.ID, "key_create", name, s.clientIP(r))
	writeJSON(w, http.StatusCreated, map[string]any{"key": toKeyView(key), "secret": plain})
}

func (s *Server) handleUpdateKey(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	key, err := s.store.GetKeyByID(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "key not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if !s.canManageKey(user, key) {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	var body struct {
		Name        *string   `json:"name"`
		Permissions *[]string `json:"permissions"`
		Enabled     *bool     `json:"enabled"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Name == nil && body.Permissions == nil && body.Enabled == nil {
		writeErr(w, http.StatusBadRequest, "nothing to update")
		return
	}
	var name *string
	if body.Name != nil {
		v := strings.TrimSpace(*body.Name)
		if v == "" {
			v = "default"
		}
		if len(v) > maxKeyNameLen {
			writeErr(w, http.StatusBadRequest, "key name is too long")
			return
		}
		name = &v
	}
	var mask *int64
	if body.Permissions != nil {
		v := perm.MaskFromKeys(*body.Permissions)
		if user.Role != "admin" && perm.Has(v, perm.ContainerReset) {
			writeErr(w, http.StatusForbidden, "container_reset is restricted to administrators")
			return
		}
		mask = &v
	}
	if err := s.store.UpdateKeyAtomic(id, name, mask, body.Enabled); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "key not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if name != nil {
		key.Name = *name
	}
	if mask != nil {
		key.Permissions = *mask
		// Concurrent PATCH requests can race with the old snapshot. Always
		// cancel active streams after a permissions update; clients can
		// reconnect with the current permissions.
		s.closeKeyStreams(id)
	}
	if body.Enabled != nil {
		key.Enabled = *body.Enabled
		if !key.Enabled {
			s.closeKeyStreams(id)
		}
	}
	s.addAudit(&user.ID, &key.ID, "key_update", key.Name, s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"key": toKeyView(key)})
}

func (s *Server) handleRotateKey(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	key, err := s.store.GetKeyByID(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "key not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if !s.canManageKey(user, key) {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	plain, prefix, hash, err := auth.NewAPIKey()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "key generation failed")
		return
	}
	if err := s.store.UpdateKeySecret(id, prefix, hash); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "key not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	key.KeyPrefix = prefix
	key.KeyHash = hash
	s.closeKeyStreams(id)
	s.addAudit(&user.ID, &key.ID, "key_rotate", key.Name, s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"key": toKeyView(key), "secret": plain})
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	key, err := s.store.GetKeyByID(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "key not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if !s.canManageKey(user, key) {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	if err := s.store.DeleteKey(id); err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	s.closeKeyStreams(id)
	s.addAudit(&user.ID, &id, "key_delete", key.Name, s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

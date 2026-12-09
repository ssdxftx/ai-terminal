package httpapi

import (
	"net/http"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
)

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !auth.CheckPassword(user.PasswordHash, body.CurrentPassword) {
		writeErr(w, http.StatusBadRequest, "current password is incorrect")
		return
	}
	if err := auth.ValidatePassword(body.NewPassword); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hash, err := auth.HashPassword(body.NewPassword)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "hash failed")
		return
	}
	token, tokenHash, err := auth.NewSessionToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "session failed")
		return
	}
	// Replace the password and rotate sessions in one transaction so a failed
	// step cannot leave the old sessions usable.
	if err := s.store.ChangePasswordAtomic(user.ID, hash, tokenHash, time.Now().Add(s.cfg.SessionTTL).Unix()); err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	s.setSessionCookie(w, token)
	_ = s.store.AddAudit(&user.ID, nil, "password_change", "", s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if err := s.store.DeleteUserSessions(user.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	s.clearSessionCookie(w)
	_ = s.store.AddAudit(&user.ID, nil, "logout_all", "", s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

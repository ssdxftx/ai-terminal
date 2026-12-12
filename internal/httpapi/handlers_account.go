package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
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
	userKey := fmt.Sprintf("pw|%d", user.ID)
	ipKey := "pwip|" + s.clientIP(r)
	okUser, waitUser := s.passwordLimiter.begin(userKey)
	if !okUser {
		secs := int(waitUser.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many attempts, retry in %d seconds", secs))
		return
	}
	okIP, waitIP := s.passwordLimiter.begin(ipKey)
	if !okIP {
		s.passwordLimiter.finish(userKey, true)
		secs := int(waitIP.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many attempts, retry in %d seconds", secs))
		return
	}
	fail := func() {
		s.passwordLimiter.finish(userKey, false)
		s.passwordLimiter.finish(ipKey, false)
	}
	if !s.acquireBcrypt(r.Context()) {
		s.passwordLimiter.finish(userKey, true)
		s.passwordLimiter.finish(ipKey, true)
		return
	}
	defer s.releaseBcrypt()
	if !auth.CheckPassword(user.PasswordHash, body.CurrentPassword) {
		fail()
		writeErr(w, http.StatusBadRequest, "current password is incorrect")
		return
	}
	if err := auth.ValidatePassword(body.NewPassword); err != nil {
		s.passwordLimiter.finish(userKey, true)
		s.passwordLimiter.finish(ipKey, true)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hash, err := auth.HashPassword(body.NewPassword)
	if err != nil {
		s.passwordLimiter.finish(userKey, true)
		s.passwordLimiter.finish(ipKey, true)
		writeErr(w, http.StatusInternalServerError, "hash failed")
		return
	}
	token, tokenHash, err := auth.NewSessionToken()
	if err != nil {
		s.passwordLimiter.finish(userKey, true)
		s.passwordLimiter.finish(ipKey, true)
		writeErr(w, http.StatusInternalServerError, "session failed")
		return
	}
	// Replace the password and rotate sessions in one transaction so a failed
	// step cannot leave the old sessions usable.
	if err := s.store.ChangePasswordAtomic(user.ID, hash, tokenHash, time.Now().Add(s.cfg.SessionTTL).Unix()); err != nil {
		s.passwordLimiter.finish(userKey, true)
		s.passwordLimiter.finish(ipKey, true)
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	s.passwordLimiter.finish(userKey, true)
	s.passwordLimiter.finish(ipKey, true)
	s.passwordLimiter.reset(userKey)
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

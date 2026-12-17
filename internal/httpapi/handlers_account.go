package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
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
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !decodeJSON(w, r, &body) {
		fail()
		return
	}
	if !s.acquireBcrypt(r.Context()) {
		s.passwordLimiter.finish(userKey, true)
		s.passwordLimiter.finish(ipKey, true)
		writeErr(w, http.StatusServiceUnavailable, "server busy; retry shortly")
		return
	}
	bcryptHeld := true
	releaseBcrypt := func() {
		if bcryptHeld {
			s.releaseBcrypt()
			bcryptHeld = false
		}
	}
	defer releaseBcrypt()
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
	// Release the global bcrypt slot before database work and runtime cleanup;
	// otherwise four concurrent password changes can stall all logins.
	releaseBcrypt()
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
	releaseLifecycle := func() {}
	if s.mgr != nil {
		releaseLifecycle = s.mgr.BeginUserLifecycle(user.ID)
	}
	defer releaseLifecycle()
	// Replace the password and rotate sessions in one transaction so a failed
	// step cannot leave the old sessions usable.
	if err := s.store.ChangePasswordAtomic(user.ID, user.PasswordHash, hash, tokenHash, time.Now().Add(s.cfg.SessionTTL).Unix()); err != nil {
		s.passwordLimiter.finish(userKey, true)
		s.passwordLimiter.finish(ipKey, true)
		if errors.Is(err, db.ErrCredentialChanged) {
			writeErr(w, http.StatusUnauthorized, "password changed concurrently; sign in again")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	s.passwordLimiter.finish(userKey, true)
	s.passwordLimiter.finish(ipKey, true)
	s.passwordLimiter.reset(userKey)
	s.closeUserStreams(user.ID)
	s.setSessionCookie(w, token)
	sessionsClosed := true
	if s.mgr != nil {
		cleanupCtx, cancel := context.WithTimeout(s.operationContext(), 10*time.Second)
		if err := s.mgr.CloseUserSessions(cleanupCtx, user.ID); err != nil {
			sessionsClosed = false
			slog.Warn("close sessions after password change failed", "err", err, "user_id", user.ID)
		}
		cancel()
	}
	s.addAudit(&user.ID, nil, "password_change", "", s.clientIP(r))
	if !sessionsClosed {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":           "password changed but runtime shell cleanup is incomplete",
			"changed":         true,
			"sessions_closed": false,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sessions_closed": true})
}

func (s *Server) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	releaseLifecycle := func() {}
	if s.mgr != nil {
		releaseLifecycle = s.mgr.BeginUserLifecycle(user.ID)
	}
	defer releaseLifecycle()
	if err := s.store.DeleteUserSessions(user.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	s.clearSessionCookie(w)
	sessionsClosed := true
	if s.mgr != nil {
		cleanupCtx, cancel := context.WithTimeout(s.operationContext(), 10*time.Second)
		if err := s.mgr.CloseUserSessions(cleanupCtx, user.ID); err != nil {
			sessionsClosed = false
			slog.Warn("close sessions after logout-all failed", "err", err, "user_id", user.ID)
		}
		cancel()
	}
	s.addAudit(&user.ID, nil, "logout_all", "", s.clientIP(r))
	if !sessionsClosed {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":           "signed out but runtime shell cleanup is incomplete",
			"logged_out":      true,
			"sessions_closed": false,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sessions_closed": true})
}

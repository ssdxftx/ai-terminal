package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/perm"
)

type userView struct {
	ID          int64  `json:"id"`
	Username    string `json:"username"`
	Role        string `json:"role"`
	CreatedAt   int64  `json:"created_at"`
	LastLoginAt *int64 `json:"last_login_at"`
}

func toUserView(u *db.User) userView {
	return userView{ID: u.ID, Username: u.Username, Role: u.Role, CreatedAt: u.CreatedAt, LastLoginAt: u.LastLoginAt}
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if err := auth.ValidateUsername(body.Username); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := auth.ValidatePassword(body.Password); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	limiterKey := "register|" + clientIP(r)
	if ok, wait := s.registerLimiter.allow(limiterKey); !ok {
		secs := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many registrations, retry in %d seconds", secs))
		return
	}
	s.registerLimiter.fail(limiterKey)

	s.registerMu.Lock()
	defer s.registerMu.Unlock()

	count, err := s.store.CountUsers()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	role := "user"
	if count == 0 {
		role = "admin"
	} else if !s.allowRegister() {
		writeErr(w, http.StatusForbidden, "registration is disabled")
		return
	}

	if _, err := s.store.GetUserByUsername(body.Username); err == nil {
		writeErr(w, http.StatusConflict, "username already exists")
		return
	} else if !errors.Is(err, db.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}

	hash, err := auth.HashPassword(body.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "hash failed")
		return
	}
	user, err := s.store.CreateUser(body.Username, hash, role)
	if err != nil {
		if db.IsUniqueViolation(err) {
			writeErr(w, http.StatusConflict, "username already exists")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if err := s.issueSession(w, user.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "session failed")
		return
	}
	_ = s.store.AddAudit(&user.ID, nil, "register", "role="+role, clientIP(r))
	writeJSON(w, http.StatusCreated, map[string]any{"user": toUserView(user)})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	ip := clientIP(r)
	ipKey := "ip|" + ip
	userKey := ip + "|" + strings.ToLower(body.Username)
	for _, key := range []string{ipKey, userKey} {
		if ok, wait := s.loginLimiter.allow(key); !ok {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			_ = s.store.AddAudit(nil, nil, "login_blocked", "username="+body.Username, ip)
			writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed attempts, retry in %d seconds", secs))
			return
		}
	}

	user, err := s.store.GetUserByUsername(body.Username)
	if err != nil || !auth.CheckPassword(user.PasswordHash, body.Password) {
		s.loginLimiter.fail(ipKey)
		s.loginLimiter.fail(userKey)
		_ = s.store.AddAudit(nil, nil, "login_failed", "username="+body.Username, ip)
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	s.loginLimiter.reset(userKey)
	s.loginLimiter.reset(ipKey)
	if err := s.issueSession(w, user.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "session failed")
		return
	}
	_ = s.store.TouchLastLogin(user.ID)
	_ = s.store.AddAudit(&user.ID, nil, "login", "", clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"user": toUserView(user)})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		_ = s.store.DeleteSession(auth.HashToken(c.Value))
	}
	s.clearSessionCookie(w)
	if user != nil {
		_ = s.store.AddAudit(&user.ID, nil, "logout", "", clientIP(r))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":     toUserView(user),
		"is_admin": user.Role == "admin",
	})
}

func (s *Server) handlePermissions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"permissions": perm.Definitions})
}

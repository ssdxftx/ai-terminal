package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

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
	limiterKey := "register|" + s.clientIP(r)
	if ok, wait := s.registerLimiter.allow(limiterKey); !ok {
		secs := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many registrations, retry in %d seconds", secs))
		return
	}
	fail := func() { s.registerLimiter.fail(limiterKey) }

	var body struct {
		Username       string `json:"username"`
		Password       string `json:"password"`
		BootstrapToken string `json:"bootstrap_token"`
	}
	if !decodeJSON(w, r, &body) {
		fail()
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if err := auth.ValidateUsername(body.Username); err != nil {
		fail()
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := auth.ValidatePassword(body.Password); err != nil {
		fail()
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	s.registerMu.Lock()
	defer s.registerMu.Unlock()

	count, err := s.store.CountUsers()
	if err != nil {
		fail()
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	role := "user"
	if count == 0 {
		// The first account becomes administrator. When a bootstrap token is
		// configured, require it so a fresh public deployment cannot be claimed
		// by the first remote visitor.
		token := strings.TrimSpace(r.Header.Get("X-Bootstrap-Token"))
		if token == "" {
			token = strings.TrimSpace(body.BootstrapToken)
		}
		if s.cfg.BootstrapToken != "" && !auth.ConstantTimeEqual(token, s.cfg.BootstrapToken) {
			fail()
			writeErr(w, http.StatusForbidden, "bootstrap token required")
			return
		}
		role = "admin"
	} else if !s.allowRegister() {
		fail()
		writeErr(w, http.StatusForbidden, "registration is disabled")
		return
	}

	if _, err := s.store.GetUserByUsername(body.Username); err == nil {
		fail()
		writeErr(w, http.StatusConflict, "username already exists")
		return
	} else if !errors.Is(err, db.ErrNotFound) {
		fail()
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}

	hash, err := auth.HashPassword(body.Password)
	if err != nil {
		fail()
		writeErr(w, http.StatusInternalServerError, "hash failed")
		return
	}
	user, err := s.store.CreateUser(body.Username, hash, role)
	if err != nil {
		fail()
		if db.IsUniqueViolation(err) {
			writeErr(w, http.StatusConflict, "username already exists")
			return
		}
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if err := s.issueSession(w, user.ID); err != nil {
		fail()
		writeErr(w, http.StatusInternalServerError, "session failed")
		return
	}
	s.registerLimiter.reset(limiterKey)
	_ = s.store.AddAudit(&user.ID, nil, "register", "role="+role, s.clientIP(r))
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
	if len(body.Username) > auth.MaxUsernameLen {
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	ip := s.clientIP(r)
	ipKey := "ip|" + ip
	userKey := ip + "|" + auth.HashToken(strings.ToLower(body.Username))
	for _, key := range []string{ipKey, userKey} {
		if ok, wait := s.loginLimiter.allow(key); !ok {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			_ = s.store.AddAudit(nil, nil, "login_blocked", "username="+auditValue(body.Username), ip)
			writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed attempts, retry in %d seconds", secs))
			return
		}
	}

	user, err := s.store.GetUserByUsername(body.Username)
	hash := auth.DummyPasswordHash
	if err == nil && user != nil {
		hash = user.PasswordHash
	}
	// Always run a bcrypt comparison, including for unknown users, so login
	// timing does not reveal whether a username exists.
	valid := auth.CheckPassword(hash, body.Password)
	if err != nil || !valid {
		s.loginLimiter.fail(ipKey)
		s.loginLimiter.fail(userKey)
		_ = s.store.AddAudit(nil, nil, "login_failed", "username="+auditValue(body.Username), ip)
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	s.loginLimiter.reset(userKey)
	if err := s.issueSession(w, user.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "session failed")
		return
	}
	_ = s.store.TouchLastLogin(user.ID)
	_ = s.store.AddAudit(&user.ID, nil, "login", "", s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"user": toUserView(user)})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		_ = s.store.DeleteSession(auth.HashToken(c.Value))
	}
	s.clearSessionCookie(w)
	if user != nil {
		_ = s.store.AddAudit(&user.ID, nil, "logout", "", s.clientIP(r))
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

func auditValue(s string) string {
	return truncateUTF8(s, 128)
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

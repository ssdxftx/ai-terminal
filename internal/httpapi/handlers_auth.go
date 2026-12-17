package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net"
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

// acquireBcrypt bounds all password hashing and verification across login,
// registration and password changes. bcrypt is CPU-expensive, so per-IP or
// per-user limits alone cannot protect a small control container.
func (s *Server) acquireBcrypt(ctx context.Context) bool {
	select {
	case s.bcryptSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) releaseBcrypt() {
	<-s.bcryptSem
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	limiterKey := "register|" + s.clientIP(r)
	if ok, wait := s.registerLimiter.begin(limiterKey); !ok {
		secs := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many registrations, retry in %d seconds", secs))
		return
	}
	fail := func() { s.registerLimiter.finishCounted(limiterKey, false) }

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

	count, err := s.store.CountUsers()
	if err != nil {
		fail()
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	// Check the registration policy before running bcrypt. A disabled
	// registration endpoint must not burn CPU for arbitrary requests.
	allowRegister, err := s.allowRegister()
	if err != nil {
		fail()
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if count > 0 && !allowRegister {
		fail()
		writeErr(w, http.StatusForbidden, "registration is disabled")
		return
	}
	first := count == 0
	if first {
		token := strings.TrimSpace(r.Header.Get("X-Bootstrap-Token"))
		if token == "" {
			token = strings.TrimSpace(body.BootstrapToken)
		}
		if s.cfg.BootstrapToken != "" {
			if !auth.ConstantTimeEqual(token, s.cfg.BootstrapToken) {
				fail()
				writeErr(w, http.StatusForbidden, "bootstrap token required")
				return
			}
		} else if !s.cfg.AllowInsecureBootstrap || !s.loopbackSetupAllowed(r) {
			// An empty token is only accepted when the operator explicitly
			// opted into direct loopback-only initialization. This avoids a
			// reverse proxy or Docker port-forward turning a public request
			// into the first administrator.
			fail()
			writeErr(w, http.StatusForbidden, "bootstrap token required")
			return
		}
	}
	// Bound concurrent bcrypt work before any expensive hashing. The
	// registration quota is already reserved, so a burst cannot bypass it.
	if !s.acquireBcrypt(r.Context()) {
		fail()
		writeErr(w, http.StatusServiceUnavailable, "server busy; retry shortly")
		return
	}
	hash, err := auth.HashPassword(body.Password)
	s.releaseBcrypt()
	if err != nil {
		fail()
		writeErr(w, http.StatusInternalServerError, "hash failed")
		return
	}

	s.registerMu.Lock()
	defer s.registerMu.Unlock()

	role := "user"
	if first {
		// The first account becomes administrator. The insert is atomic in
		// SQLite, so concurrent instances cannot both create a first admin.
		user, created, err := s.store.CreateFirstUser(body.Username, hash)
		if err != nil {
			fail()
			if db.IsUniqueViolation(err) {
				writeErr(w, http.StatusConflict, "username already exists")
				return
			}
			writeErr(w, http.StatusInternalServerError, "database error")
			return
		}
		if created {
			if err := s.issueSession(w, user.ID); err != nil {
				fail()
				writeSessionFailure(w, err)
				return
			}
			s.registerLimiter.finishCounted(limiterKey, true)
			s.addAudit(&user.ID, nil, "register", "role=admin", s.clientIP(r))
			writeJSON(w, http.StatusCreated, map[string]any{"user": toUserView(user)})
			return
		}
		// Another instance won the first-admin race. Fall through as a normal
		// registration, subject to the normal policy.
	}
	allowRegister, err = s.allowRegister()
	if err != nil {
		fail()
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	if !allowRegister {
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
		writeSessionFailure(w, err)
		return
	}
	// Successful registrations must consume budget too. Otherwise an attacker
	// can create accounts indefinitely by resetting the limiter after every
	// success. The per-window cap applies to both failures and successes.
	s.registerLimiter.finishCounted(limiterKey, true)
	s.addAudit(&user.ID, nil, "register", "role="+role, s.clientIP(r))
	writeJSON(w, http.StatusCreated, map[string]any{"user": toUserView(user)})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	ipKey := "ip|" + ip
	okIP, waitIP := s.loginLimiter.begin(ipKey)
	if !okIP {
		secs := int(waitIP.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed attempts, retry in %d seconds", secs))
		return
	}
	ipDone := false
	finishIP := func(success bool) {
		if !ipDone {
			s.loginLimiter.finish(ipKey, success)
			ipDone = true
		}
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &body) {
		finishIP(false)
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if len(body.Username) > auth.MaxUsernameLen {
		// Reject oversized usernames before lowercasing/hashing them, but
		// still charge the IP failure budget.
		finishIP(false)
		s.addAudit(nil, nil, "login_failed", "username="+auditValue(body.Username), ip)
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	userKey := ip + "|" + auth.HashToken(strings.ToLower(body.Username))
	okUser, waitUser := s.loginLimiter.begin(userKey)
	if !okUser {
		finishIP(true)
		secs := int(waitUser.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed attempts, retry in %d seconds", secs))
		return
	}
	userDone := false
	finish := func(ipSuccess, userSuccess bool) {
		finishIP(ipSuccess)
		if !userDone {
			s.loginLimiter.finish(userKey, userSuccess)
			userDone = true
		}
	}

	user, err := s.store.GetUserByUsername(body.Username)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		finish(true, true)
		writeErr(w, http.StatusInternalServerError, "database error")
		return
	}
	hash := auth.DummyPasswordHash
	if err == nil && user != nil {
		hash = user.PasswordHash
	}
	// Always run a bcrypt comparison, including for unknown users, so login
	// timing does not reveal whether a username exists.
	if !s.acquireBcrypt(r.Context()) {
		finish(true, true)
		writeErr(w, http.StatusServiceUnavailable, "server busy; retry shortly")
		return
	}
	valid := auth.CheckPassword(hash, body.Password)
	s.releaseBcrypt()
	if err != nil || !valid {
		finish(false, false)
		s.addAudit(nil, nil, "login_failed", "username="+auditValue(body.Username), ip)
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	finish(true, true)
	s.loginLimiter.reset(userKey)
	if err := s.issueSessionWithPassword(w, user.ID, user.PasswordHash); err != nil {
		writeSessionFailure(w, err)
		return
	}
	_ = s.store.TouchLastLogin(user.ID)
	s.addAudit(&user.ID, nil, "login", "", s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"user": toUserView(user)})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		_ = s.store.DeleteSession(auth.HashToken(c.Value))
	}
	s.clearSessionCookie(w)
	if user != nil {
		s.addAudit(&user.ID, nil, "logout", "", s.clientIP(r))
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
	defs := perm.Definitions
	if user := userFrom(r); user == nil || user.Role != "admin" {
		filtered := make([]perm.Definition, 0, len(defs))
		for _, def := range defs {
			if def.Bit != perm.ContainerReset {
				filtered = append(filtered, def)
			}
		}
		defs = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"permissions": defs})
}

// loopbackSetupAllowed permits the first administrator to be created without
// a configured bootstrap token only when both the direct peer and the resolved
// client address are loopback. A reverse proxy forwarding a public client sets
// X-Forwarded-For, so the resolved address is not loopback.
func (s *Server) loopbackSetupAllowed(r *http.Request) bool {
	// Forwarding headers mean a proxy is in front of us. Even when the proxy
	// connects from loopback, the request may have originated anywhere.
	for _, header := range []string{
		"Forwarded", "X-Forwarded-For", "X-Forwarded-Host",
		"X-Forwarded-Proto", "X-Real-IP",
	} {
		if strings.TrimSpace(r.Header.Get(header)) != "" {
			return false
		}
	}
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	peerIP := net.ParseIP(strings.Trim(peer, "[]"))
	if peerIP == nil || !peerIP.IsLoopback() {
		return false
	}
	clientIP := net.ParseIP(strings.Trim(s.clientIP(r), "[]"))
	return clientIP != nil && clientIP.IsLoopback()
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

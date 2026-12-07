package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/mcp"
	"github.com/ssdxftx/ai-terminal/internal/sandbox"
	"github.com/ssdxftx/ai-terminal/web"
)

const (
	sessionCookie = "at_session"
	userCtxKey    = "at_user"
)

// Server wires the HTTP routes for the panel, transfer endpoints and MCP.
type Server struct {
	cfg          *config.Config
	store        *db.Store
	mgr          *sandbox.Manager
	mcp          *mcp.Server
	mux          *http.ServeMux
	loginLimiter *loginLimiter

	registerMu      sync.Mutex
	adminMu         sync.Mutex
	registerLimiter *loginLimiter
	uploadSem       chan struct{}
}

// New builds the HTTP server.
func New(cfg *config.Config, store *db.Store, mgr *sandbox.Manager, mcpSrv *mcp.Server) *Server {
	s := &Server{
		cfg:             cfg,
		store:           store,
		mgr:             mgr,
		mcp:             mcpSrv,
		mux:             http.NewServeMux(),
		loginLimiter:    newLoginLimiter(cfg.LoginMaxAttempts, cfg.LoginWindow, cfg.LoginBlock),
		registerLimiter: newLoginLimiter(30, cfg.LoginWindow, cfg.LoginBlock),
		uploadSem:       make(chan struct{}, 4),
	}
	s.routes()
	return s
}

// Handler returns the root handler.
func (s *Server) Handler() http.Handler {
	return s.securityHeaders(s.logRequests(s.csrf(s.mux)))
}

// RunMaintenance periodically purges stale login-limiter entries.
func (s *Server) RunMaintenance(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.loginLimiter.cleanup()
			}
		}
	}()
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)

	// Panel API.
	s.mux.HandleFunc("POST /api/register", s.handleRegister)
	s.mux.HandleFunc("POST /api/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/logout", s.withAuth(s.handleLogout))
	s.mux.HandleFunc("GET /api/me", s.withAuth(s.handleMe))
	s.mux.HandleFunc("POST /api/me/password", s.withAuth(s.handleChangePassword))
	s.mux.HandleFunc("POST /api/logout-all", s.withAuth(s.handleLogoutAll))
	s.mux.HandleFunc("GET /api/permissions", s.handlePermissions)
	s.mux.HandleFunc("GET /api/keys", s.withAuth(s.handleListKeys))
	s.mux.HandleFunc("POST /api/keys", s.withAuth(s.handleCreateKey))
	s.mux.HandleFunc("PATCH /api/keys/{id}", s.withAuth(s.handleUpdateKey))
	s.mux.HandleFunc("POST /api/keys/{id}/rotate", s.withAuth(s.handleRotateKey))
	s.mux.HandleFunc("DELETE /api/keys/{id}", s.withAuth(s.handleDeleteKey))
	s.mux.HandleFunc("GET /api/dashboard", s.withAuth(s.handleDashboard))
	s.mux.HandleFunc("POST /api/sandbox/reset", s.withAdmin(s.handleReset))
	s.mux.HandleFunc("POST /api/sandbox/network", s.withAdmin(s.handleNetwork))
	s.mux.HandleFunc("GET /api/jobs", s.withAuth(s.handleJobs))
	s.mux.HandleFunc("POST /api/jobs/cleanup", s.withAdmin(s.handleJobsCleanup))
	s.mux.HandleFunc("GET /api/settings", s.withAdmin(s.handleGetSettings))
	s.mux.HandleFunc("PATCH /api/settings", s.withAdmin(s.handleUpdateSettings))
	s.mux.HandleFunc("GET /api/users", s.withAdmin(s.handleListUsers))
	s.mux.HandleFunc("PATCH /api/users/{id}", s.withAdmin(s.handleUpdateUser))
	s.mux.HandleFunc("GET /api/audit", s.withAdmin(s.handleAudit))

	// Signed transfer endpoints (no session; HMAC verified).
	s.mux.HandleFunc("GET /transfer/download", s.handleTransferDownload)
	s.mux.HandleFunc("GET /transfer/preview", s.handleTransferPreview)
	s.mux.HandleFunc("GET /preview-site/{token}", s.handlePreviewSiteRedirect)
	s.mux.HandleFunc("GET /preview-site/{token}/{rest...}", s.handlePreviewSite)
	s.mux.HandleFunc("PUT /transfer/upload", s.handleTransferUpload)

	// MCP endpoints.
	// Streamable HTTP (2025-03-26+) with a stateless fallback for clients
	// that skip the initialize/session handshake.
	s.mux.Handle("POST /mcp", s.mcpAuth(s.mcp.Handler()))
	s.mux.Handle("GET /mcp", s.mcpAuth(s.mcp.Handler()))
	s.mux.Handle("DELETE /mcp", s.mcpAuth(s.mcp.Handler()))
	s.mux.Handle("POST /mcp/rpc", s.mcpAuth(s.mcp.StatelessHandler()))

	// Legacy HTTP+SSE transport (2024-11-05). Older clients open /sse and
	// post messages to /message; some use /messages and session_id.
	s.mux.Handle("GET /sse", s.mcpAuth(s.mcp.SSEHandler()))
	s.mux.Handle("GET /sse/", s.mcpAuth(s.mcp.SSEHandler()))
	for _, path := range []string{"/message", "/message/", "/messages", "/messages/"} {
		s.mux.Handle("POST "+path, s.mcpAuth(s.mcp.MessageHandler()))
	}

	for _, path := range []string{"/mcp", "/mcp/rpc", "/sse", "/sse/", "/message", "/message/", "/messages", "/messages/"} {
		s.mux.HandleFunc("OPTIONS "+path, s.handleMCPOptions)
	}

	// Static panel.
	s.mux.Handle("GET /", http.HandlerFunc(s.serveStatic))
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if s.cfg.SecureCookies {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		if needsDeadline(r.URL.Path) {
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
			_ = rc.SetWriteDeadline(time.Now().Add(60 * time.Second))
		}
		next.ServeHTTP(w, r)
	})
}

func needsDeadline(path string) bool {
	switch {
	case strings.HasPrefix(path, "/sse"), strings.HasPrefix(path, "/mcp"),
		strings.HasPrefix(path, "/transfer/"), strings.HasPrefix(path, "/preview-site/"):
		return false
	}
	return true
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if strings.Contains(path, "..") {
		http.NotFound(w, r)
		return
	}
	if path == "api" || strings.HasPrefix(path, "api/") || path == "transfer" || strings.HasPrefix(path, "transfer/") ||
		strings.HasPrefix(path, "mcp") || path == "sse" || strings.HasPrefix(path, "sse/") ||
		strings.HasPrefix(path, "message") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(web.FS, path)
	if err != nil {
		// Unknown path: serve the SPA shell for client-side routing.
		data, err = fs.ReadFile(web.FS, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
		return
	}
	switch {
	case strings.HasSuffix(path, ".js"):
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case strings.HasSuffix(path, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(path, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	sum := fnv.New64a()
	_, _ = sum.Write(data)
	etag := `"` + strconv.FormatUint(sum.Sum64(), 16) + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".css") {
		w.Header().Set("Cache-Control", "public, max-age=300")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	_, _ = w.Write(data)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "docker": s.mgr.Available()})
}

// ---- middleware ----

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := s.currentUser(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "not authenticated")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, user)))
	}
}

func (s *Server) withAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.withAuth(func(w http.ResponseWriter, r *http.Request) {
		user := userFrom(r)
		if user == nil || user.Role != "admin" {
			writeErr(w, http.StatusForbidden, "admin required")
			return
		}
		next(w, r)
	})
}

func (s *Server) currentUser(r *http.Request) (*db.User, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, false
	}
	sess, err := s.store.GetSession(auth.HashToken(c.Value))
	if err != nil {
		return nil, false
	}
	user, err := s.store.GetUserByID(sess.UserID)
	if err != nil {
		return nil, false
	}
	return user, true
}

func userFrom(r *http.Request) *db.User {
	u, _ := r.Context().Value(userCtxKey).(*db.User)
	return u
}

func (s *Server) mcpAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		token, ok := auth.BearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeErr(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		key, err := s.store.GetKeyByHash(auth.HashToken(token))
		if err != nil || !key.Enabled {
			writeErr(w, http.StatusUnauthorized, "invalid api key")
			return
		}
		r = r.WithContext(mcp.WithKey(r.Context(), key))
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleMCPOptions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
	w.Header().Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// Only trust forwarding headers when the immediate peer is a local proxy.
	// This prevents clients from spoofing their IP when exposed directly.
	peer := net.ParseIP(host)
	if peer != nil && (peer.IsLoopback() || peer.IsPrivate()) {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			first := strings.TrimSpace(strings.Split(fwd, ",")[0])
			if net.ParseIP(first) != nil {
				return first
			}
		}
		if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" && net.ParseIP(real) != nil {
			return real
		}
	}
	return host
}

func parseID(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(s.cfg.SessionTTL),
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}

func (s *Server) issueSession(w http.ResponseWriter, userID int64) error {
	token, hash, err := auth.NewSessionToken()
	if err != nil {
		return err
	}
	if err := s.store.CreateSession(hash, userID, s.cfg.SessionTTL); err != nil {
		return err
	}
	s.setSessionCookie(w, token)
	return nil
}

func (s *Server) allowRegister() bool {
	v, err := s.store.GetSetting("allow_register", "")
	if err != nil || v == "" {
		return s.cfg.AllowRegister
	}
	return v == "true"
}

var errBadRequest = errors.New("bad request")

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/iputil"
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
	cfg             *config.Config
	store           *db.Store
	mgr             *sandbox.Manager
	mcp             *mcp.Server
	mux             *http.ServeMux
	loginLimiter    *loginLimiter
	passwordLimiter *loginLimiter
	mcpAuthLimiter  *loginLimiter
	transferLimiter *loginLimiter

	registerMu      sync.Mutex
	bcryptSem       chan struct{}
	adminMu         sync.Mutex
	settingsMu      sync.Mutex
	keyMu           sync.Mutex
	registerLimiter *loginLimiter
	uploadSem       chan struct{}
	uploadMu        sync.Mutex
	uploadPerIP     map[string]int

	streamMu      sync.Mutex
	streamTotal   int
	streamPerKey  map[int64]int
	streamPerUser map[int64]int

	mcpBodyMu      sync.Mutex
	mcpBodyActive  int
	mcpBodyPerKey  map[int64]int
	messageLimiter *loginLimiter

	downloadSem   chan struct{}
	downloadMu    sync.Mutex
	downloadPerIP map[string]int

	sessionMu    sync.Mutex
	sessionOwner map[string]mcpSessionOwner
}

const (
	maxMCPStreams           = 64
	maxMCPStreamsPerKey     = 8
	maxMCPStreamsPerUser    = 8
	maxMCPBoundSessions     = 8192
	maxMCPBoundSessionsKey  = 128
	maxMCPBoundSessionsUser = 256
	mcpSessionIdleTTL       = 24 * time.Hour
	maxMCPBodyConcurrent    = 16
	maxMCPBodyPerKey        = 4
	maxMCPMessagesPerMinute = 240
	maxTransferStreams      = 24
	maxTransferPerIP        = 8
	sseWriteIdleTimeout     = 90 * time.Second
)

// New builds the HTTP server.
func New(cfg *config.Config, store *db.Store, mgr *sandbox.Manager, mcpSrv *mcp.Server) *Server {
	s := &Server{
		cfg:             cfg,
		store:           store,
		mgr:             mgr,
		mcp:             mcpSrv,
		mux:             http.NewServeMux(),
		loginLimiter:    newLoginLimiter(cfg.LoginMaxAttempts, cfg.LoginWindow, cfg.LoginBlock),
		passwordLimiter: newLoginLimiter(cfg.LoginMaxAttempts, cfg.LoginWindow, cfg.LoginBlock),
		registerLimiter: newLoginLimiter(30, cfg.LoginWindow, cfg.LoginBlock),
		mcpAuthLimiter:  newLoginLimiter(30, time.Minute, 5*time.Minute),
		transferLimiter: newLoginLimiter(600, time.Minute, time.Minute),
		bcryptSem:       make(chan struct{}, 4),
		uploadSem:       make(chan struct{}, 4),
		uploadPerIP:     make(map[string]int),
		messageLimiter:  newLoginLimiter(maxMCPMessagesPerMinute, time.Minute, time.Minute),
		downloadSem:     make(chan struct{}, maxTransferStreams),
		downloadPerIP:   make(map[string]int),
	}
	s.routes()
	return s
}

// Handler returns the root handler.
func (s *Server) Handler() http.Handler {
	return s.securityHeaders(s.logRequests(s.csrf(s.mux)))
}

// streamGuard bounds concurrent MCP streaming connections globally and per
// key. When idleTimeout is positive, each write extends a short write deadline
// so a client that stops reading cannot pin the handler forever.
func (s *Server) streamGuard(next http.Handler, idleTimeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := mcp.KeyFromContext(r.Context())
		if key == nil {
			writeErr(w, http.StatusUnauthorized, "missing api key")
			return
		}
		if !s.acquireStream(key.ID, key.UserID) {
			writeErr(w, http.StatusTooManyRequests, "too many concurrent MCP streams")
			return
		}
		defer s.releaseStream(key.ID, key.UserID)
		if idleTimeout > 0 {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(idleTimeout))
			w = &idleResponseWriter{
				ResponseWriter: w,
				rc:             rc,
				timeout:        idleTimeout,
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) acquireStream(keyID, userID int64) bool {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.streamPerKey == nil {
		s.streamPerKey = make(map[int64]int)
	}
	if s.streamPerUser == nil {
		s.streamPerUser = make(map[int64]int)
	}
	if s.streamTotal >= maxMCPStreams ||
		s.streamPerKey[keyID] >= maxMCPStreamsPerKey ||
		s.streamPerUser[userID] >= maxMCPStreamsPerUser {
		return false
	}
	s.streamTotal++
	s.streamPerKey[keyID]++
	s.streamPerUser[userID]++
	return true
}

func (s *Server) releaseStream(keyID, userID int64) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.streamPerKey[keyID] > 0 {
		s.streamPerKey[keyID]--
		if s.streamPerKey[keyID] == 0 {
			delete(s.streamPerKey, keyID)
		}
	}
	if s.streamPerUser[userID] > 0 {
		s.streamPerUser[userID]--
		if s.streamPerUser[userID] == 0 {
			delete(s.streamPerUser, userID)
		}
	}
	if s.streamTotal > 0 {
		s.streamTotal--
	}
}

// mcpBodyGuard bounds concurrent MCP request bodies. mcp-go reads the whole
// body before processing, so a stream count alone would still allow many
// 16 MiB buffers at once.
func (s *Server) mcpBodyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := mcp.KeyFromContext(r.Context())
		if key == nil {
			writeErr(w, http.StatusUnauthorized, "missing api key")
			return
		}
		if !s.acquireMCPBody(key.ID) {
			writeErr(w, http.StatusTooManyRequests, "too many concurrent MCP requests")
			return
		}
		defer s.releaseMCPBody(key.ID)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) acquireMCPBody(keyID int64) bool {
	s.mcpBodyMu.Lock()
	defer s.mcpBodyMu.Unlock()
	if s.mcpBodyPerKey == nil {
		s.mcpBodyPerKey = make(map[int64]int)
	}
	if s.mcpBodyActive >= maxMCPBodyConcurrent || s.mcpBodyPerKey[keyID] >= maxMCPBodyPerKey {
		return false
	}
	s.mcpBodyActive++
	s.mcpBodyPerKey[keyID]++
	return true
}

func (s *Server) releaseMCPBody(keyID int64) {
	s.mcpBodyMu.Lock()
	if s.mcpBodyActive > 0 {
		s.mcpBodyActive--
	}
	if s.mcpBodyPerKey[keyID] > 0 {
		s.mcpBodyPerKey[keyID]--
		if s.mcpBodyPerKey[keyID] == 0 {
			delete(s.mcpBodyPerKey, keyID)
		}
	}
	s.mcpBodyMu.Unlock()
}

// messageGuard rate-limits every legacy SSE message request. mcp-go returns
// 202 before running the request in a new goroutine, so this is the only point
// where the control process can bound the number of spawned handlers.
func (s *Server) messageGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := mcp.KeyFromContext(r.Context())
		if key == nil {
			writeErr(w, http.StatusUnauthorized, "missing api key")
			return
		}
		limiterKey := "mcpmessage|" + strconv.FormatInt(key.ID, 10)
		if ok, wait := s.messageLimiter.begin(limiterKey); !ok {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many MCP messages; retry shortly")
			return
		}
		defer s.messageLimiter.finishCounted(limiterKey, true)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) downloadGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := s.clientIP(r)
		if !s.acquireDownload(ip) {
			writeErr(w, http.StatusTooManyRequests, "too many concurrent downloads")
			return
		}
		defer s.releaseDownload(ip)
		next(w, r)
	}
}

func (s *Server) acquireDownload(ip string) bool {
	s.downloadMu.Lock()
	defer s.downloadMu.Unlock()
	if s.downloadPerIP == nil {
		s.downloadPerIP = make(map[string]int)
	}
	if len(s.downloadPerIP) > 10000 {
		for key, n := range s.downloadPerIP {
			if n == 0 {
				delete(s.downloadPerIP, key)
			}
		}
		if len(s.downloadPerIP) > 10000 {
			return false
		}
	}
	if s.downloadPerIP[ip] >= maxTransferPerIP {
		return false
	}
	select {
	case s.downloadSem <- struct{}{}:
		s.downloadPerIP[ip]++
		return true
	default:
		return false
	}
}

func (s *Server) releaseDownload(ip string) {
	<-s.downloadSem
	s.downloadMu.Lock()
	if s.downloadPerIP[ip] > 1 {
		s.downloadPerIP[ip]--
	} else {
		delete(s.downloadPerIP, ip)
	}
	s.downloadMu.Unlock()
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
				s.passwordLimiter.cleanup()
				s.registerLimiter.cleanup()
				s.mcpAuthLimiter.cleanup()
				s.transferLimiter.cleanup()
				s.messageLimiter.cleanup()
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
	s.mux.HandleFunc("GET /api/permissions", s.withAuth(s.handlePermissions))
	s.mux.HandleFunc("GET /api/keys", s.withAuth(s.handleListKeys))
	s.mux.HandleFunc("POST /api/keys", s.withAuth(s.handleCreateKey))
	s.mux.HandleFunc("PATCH /api/keys/{id}", s.withAuth(s.handleUpdateKey))
	s.mux.HandleFunc("POST /api/keys/{id}/rotate", s.withAuth(s.handleRotateKey))
	s.mux.HandleFunc("DELETE /api/keys/{id}", s.withAuth(s.handleDeleteKey))
	s.mux.HandleFunc("GET /api/dashboard", s.withAuth(s.handleDashboard))
	s.mux.HandleFunc("POST /api/sandbox/reset", s.withAdmin(s.handleReset))
	s.mux.HandleFunc("POST /api/sandbox/network", s.withAdmin(s.handleNetwork))
	s.mux.HandleFunc("GET /api/jobs", s.withAuth(s.handleJobs))
	s.mux.HandleFunc("POST /api/jobs/cleanup", s.withAuth(s.handleJobsCleanup))
	s.mux.HandleFunc("GET /api/settings", s.withAdmin(s.handleGetSettings))
	s.mux.HandleFunc("PATCH /api/settings", s.withAdmin(s.handleUpdateSettings))
	s.mux.HandleFunc("GET /api/users", s.withAdmin(s.handleListUsers))
	s.mux.HandleFunc("PATCH /api/users/{id}", s.withAdmin(s.handleUpdateUser))
	s.mux.HandleFunc("GET /api/audit", s.withAdmin(s.handleAudit))

	// Signed transfer endpoints (no session; HMAC verified).
	s.mux.HandleFunc("GET /transfer/download", s.downloadGuard(s.transferGuard(s.handleTransferDownload)))
	s.mux.HandleFunc("GET /transfer/archive", s.downloadGuard(s.transferGuard(s.handleTransferArchive)))
	s.mux.HandleFunc("GET /transfer/preview", s.downloadGuard(s.transferGuard(s.handleTransferPreview)))
	s.mux.HandleFunc("GET /preview-site/{token}", s.downloadGuard(s.transferGuard(s.handlePreviewSiteRedirect)))
	s.mux.HandleFunc("GET /preview-site/{token}/{rest...}", s.downloadGuard(s.transferGuard(s.handlePreviewSite)))
	s.mux.HandleFunc("PUT /transfer/upload", s.transferGuard(s.handleTransferUpload))

	// MCP endpoints.
	// Streamable HTTP (2025-03-26+) with a stateless fallback for clients
	// that skip the initialize/session handshake.
	s.mux.Handle("POST /mcp", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcpBodyGuard(s.mcp.Handler()), 0))))
	s.mux.Handle("GET /mcp", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcp.Handler(), sseWriteIdleTimeout))))
	s.mux.Handle("DELETE /mcp", s.mcpAuth(s.mcpSessionGuard(s.mcp.Handler())))
	s.mux.Handle("POST /mcp/rpc", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcpBodyGuard(s.mcp.StatelessHandler()), 0))))

	// Legacy HTTP+SSE transport (2024-11-05). Older clients open /sse and
	// post messages to /message; some use /messages and session_id.
	s.mux.Handle("GET /sse", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcp.SSEHandler(), sseWriteIdleTimeout))))
	s.mux.Handle("GET /sse/", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcp.SSEHandler(), sseWriteIdleTimeout))))
	for _, path := range []string{"/message", "/message/", "/messages", "/messages/"} {
		s.mux.Handle("POST "+path, s.mcpAuth(s.mcpSessionGuard(s.mcpBodyGuard(s.messageGuard(s.mcp.MessageHandler())))))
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
		setResponseDeadlines(w, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

func setResponseDeadlines(w http.ResponseWriter, path string) {
	rc := http.NewResponseController(w)
	switch {
	case strings.HasPrefix(path, "/sse"):
		// SSE is a long-lived stream and keeps its unbounded write deadline.
		return
	case strings.HasPrefix(path, "/mcp"):
		// MCP tool calls may run up to the maximum exec timeout. Keep a finite
		// write deadline so a client that stops reading cannot pin a goroutine
		// forever.
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		_ = rc.SetWriteDeadline(time.Now().Add(70 * time.Minute))
	case path == "/api/sandbox/reset", path == "/api/sandbox/network":
		// Container recreation can exceed the ordinary API deadline.
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Minute))
	case path == "/api/settings":
		// Settings may apply a network change and then roll it back.
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		_ = rc.SetWriteDeadline(time.Now().Add(12 * time.Minute))
	case path == "/api/jobs/cleanup":
		// Cleanup processes many bounded batches and can legitimately exceed
		// the ordinary 60-second API deadline.
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Minute))
	case strings.HasPrefix(path, "/transfer/"), strings.HasPrefix(path, "/preview-site/"):
		// Large transfers get a generous but finite deadline so a slow client
		// cannot hold a goroutine and file descriptor forever.
		_ = rc.SetReadDeadline(time.Now().Add(10 * time.Minute))
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Minute))
	default:
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		_ = rc.SetWriteDeadline(time.Now().Add(60 * time.Second))
	}
}

type staticAsset struct {
	data  []byte
	ctype string
	etag  string
}

var staticAssets sync.Map

func loadStatic(path string) (staticAsset, bool) {
	if v, ok := staticAssets.Load(path); ok {
		return v.(staticAsset), true
	}
	data, err := fs.ReadFile(web.FS, path)
	if err != nil {
		return staticAsset{}, false
	}
	ctype := mime.TypeByExtension(filepath.Ext(path))
	if ctype == "" {
		ctype = http.DetectContentType(data)
	}
	sum := fnv.New64a()
	_, _ = sum.Write(data)
	asset := staticAsset{data: data, ctype: ctype, etag: `"` + strconv.FormatUint(sum.Sum64(), 16) + `"`}
	staticAssets.Store(path, asset)
	return asset, true
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if hasDotDot(path) {
		http.NotFound(w, r)
		return
	}
	if path == "api" || strings.HasPrefix(path, "api/") || path == "transfer" || strings.HasPrefix(path, "transfer/") ||
		strings.HasPrefix(path, "mcp") || path == "sse" || strings.HasPrefix(path, "sse/") ||
		strings.HasPrefix(path, "message") {
		http.NotFound(w, r)
		return
	}
	asset, ok := loadStatic(path)
	if !ok {
		// The panel has no path-based client routing. Serving index.html for
		// arbitrary paths hides broken links and creates misleading deep links.
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", asset.ctype)
	w.Header().Set("ETag", asset.etag)
	if strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".css") {
		w.Header().Set("Cache-Control", "public, max-age=300")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if r.Header.Get("If-None-Match") == asset.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(asset.data)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.DB().PingContext(ctx); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
		tokenHash := auth.HashToken(token)
		prefix := tokenHash
		if len(prefix) > 16 {
			prefix = prefix[:16]
		}
		// Count failures per client and token, not per IP alone. A NAT or
		// shared proxy must not let one bad token lock out every valid key.
		limiterKey := "mcpauth|" + s.clientIP(r) + "|" + prefix
		if ok, wait := s.mcpAuthLimiter.begin(limiterKey); !ok {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many invalid api key attempts")
			return
		}
		key, err := s.store.GetKeyByHash(tokenHash)
		if err != nil || !key.Enabled {
			s.mcpAuthLimiter.finish(limiterKey, false)
			writeErr(w, http.StatusUnauthorized, "invalid api key")
			return
		}
		s.mcpAuthLimiter.reset(limiterKey)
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

type mcpSessionOwner struct {
	keyID  int64
	userID int64
	at     time.Time
}

// mcpSessionGuard binds MCP transport sessions to the key that created them.
// mcp-go looks up sessions by id alone, so without this a second key could
// post messages into, or delete, someone else's stream.
func (s *Server) mcpSessionGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := mcp.KeyFromContext(r.Context())
		if key == nil {
			writeErr(w, http.StatusUnauthorized, "missing api key")
			return
		}
		sessionID := mcpSessionID(r)
		if sessionID != "" && !s.sessionOwnedBy(sessionID, key.ID) {
			writeErr(w, http.StatusNotFound, "session not found")
			return
		}
		bw := &mcpSessionWriter{ResponseWriter: w, srv: s, keyID: key.ID, userID: key.UserID}
		next.ServeHTTP(bw, r)
	})
}

func mcpSessionID(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("Mcp-Session-Id")); v != "" {
		return v
	}
	q := r.URL.Query()
	for _, name := range []string{"sessionId", "session_id", "session", "sid"} {
		if v := strings.TrimSpace(q.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) sessionOwnedBy(sessionID string, keyID int64) bool {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	owner, ok := s.sessionOwner[sessionID]
	if !ok {
		return false
	}
	if time.Since(owner.at) > mcpSessionIdleTTL {
		delete(s.sessionOwner, sessionID)
		return false
	}
	if owner.keyID != keyID {
		return false
	}
	owner.at = time.Now()
	s.sessionOwner[sessionID] = owner
	return true
}

func (s *Server) bindMCPSession(sessionID string, keyID, userID int64) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || len(sessionID) > 128 {
		return
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if s.sessionOwner == nil {
		s.sessionOwner = make(map[string]mcpSessionOwner)
	}
	if owner, ok := s.sessionOwner[sessionID]; ok {
		// Never let a response from another request steal an existing id.
		if owner.keyID != keyID {
			return
		}
		s.sessionOwner[sessionID] = mcpSessionOwner{keyID: keyID, userID: userID, at: time.Now()}
		return
	}
	now := time.Now()
	for id, owner := range s.sessionOwner {
		if now.Sub(owner.at) > mcpSessionIdleTTL {
			delete(s.sessionOwner, id)
		}
	}
	if len(s.sessionOwner) >= maxMCPBoundSessions {
		// Refuse new bindings instead of evicting a live session. Eviction
		// would turn a table-filling attack into random 404s for other clients.
		return
	}
	keyCount, userCount := 0, 0
	for _, owner := range s.sessionOwner {
		if owner.keyID == keyID {
			keyCount++
		}
		if owner.userID == userID {
			userCount++
		}
	}
	if keyCount >= maxMCPBoundSessionsKey || userCount >= maxMCPBoundSessionsUser {
		return
	}
	s.sessionOwner[sessionID] = mcpSessionOwner{keyID: keyID, userID: userID, at: time.Now()}
}

type mcpSessionWriter struct {
	http.ResponseWriter
	srv     *Server
	keyID   int64
	userID  int64
	scanBuf []byte
	bound   bool
}

func (w *mcpSessionWriter) WriteHeader(code int) {
	w.captureHeader()
	w.ResponseWriter.WriteHeader(code)
}

func (w *mcpSessionWriter) Write(p []byte) (int, error) {
	w.captureHeader()
	if !w.bound && len(p) > 0 {
		// Keep a small tail across writes so a session id split between
		// chunks is still found, while fixed memory bounds a long stream.
		w.scanBuf = append(w.scanBuf, p...)
		w.captureSessionFromBytes()
		const keep = 4096
		if !w.bound && len(w.scanBuf) > keep {
			w.scanBuf = append(w.scanBuf[:0], w.scanBuf[len(w.scanBuf)-keep:]...)
		}
	}
	return w.ResponseWriter.Write(p)
}

func (w *mcpSessionWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *mcpSessionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mcpSessionWriter) captureHeader() {
	if id := w.ResponseWriter.Header().Get("Mcp-Session-Id"); id != "" {
		w.srv.bindMCPSession(id, w.keyID, w.userID)
		w.bound = true
		w.scanBuf = nil
	}
}

func (w *mcpSessionWriter) captureSessionFromBytes() {
	// SSE transport advertises its session in the endpoint event:
	// data: /message?sessionId=...
	for _, key := range [][]byte{[]byte("sessionId="), []byte("session_id=")} {
		if idx := bytes.Index(w.scanBuf, key); idx >= 0 {
			rest := w.scanBuf[idx+len(key):]
			end := bytes.IndexAny(rest, "& \r\n\t\"'")
			if end < 0 {
				end = len(rest)
			}
			if end > 0 {
				w.srv.bindMCPSession(string(rest[:end]), w.keyID, w.userID)
				w.bound = true
				w.scanBuf = nil
			}
			return
		}
	}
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
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeErr(w, http.StatusBadRequest, "invalid request body")
		}
		return false
	}
	return true
}

func hasDotDot(path string) bool {
	for _, segment := range strings.Split(path, "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) transferGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := "transfer|" + s.clientIP(r)
		ok, wait := s.transferLimiter.begin(key)
		if !ok {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many signed transfer requests")
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		panicked := true
		defer func() {
			success := !panicked && (sw.status == 0 || sw.status < http.StatusBadRequest)
			s.transferLimiter.finish(key, success)
		}()
		next(sw, r)
		panicked = false
	}
}

func (s *Server) clientIP(r *http.Request) string {
	trusted := s.cfg.TrustedProxies
	if trusted == nil {
		trusted = iputil.LoopbackTrustedProxies()
	}
	return trusted.ClientIP(r)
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
	return s.issueSessionWithPassword(w, userID, "")
}

func (s *Server) issueSessionWithPassword(w http.ResponseWriter, userID int64, expectedHash string) error {
	token, hash, err := auth.NewSessionToken()
	if err != nil {
		return err
	}
	if expectedHash != "" {
		err = s.store.CreateSessionForPassword(hash, userID, expectedHash, s.cfg.SessionTTL)
	} else {
		err = s.store.CreateSession(hash, userID, s.cfg.SessionTTL)
	}
	if err != nil {
		return err
	}
	s.setSessionCookie(w, token)
	return nil
}

func writeSessionFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrSessionLimit):
		writeErr(w, http.StatusTooManyRequests, "too many active sessions; log out on another device")
	case errors.Is(err, db.ErrCredentialChanged):
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
	default:
		writeErr(w, http.StatusInternalServerError, "session failed")
	}
}

func (s *Server) allowRegister() (bool, error) {
	v, err := s.store.GetSetting("allow_register", "")
	if err != nil {
		return false, err
	}
	if v == "" {
		return s.cfg.AllowRegister, nil
	}
	return v == "true", nil
}

var errBadRequest = errors.New("bad request")

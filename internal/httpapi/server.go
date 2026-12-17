package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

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
	cfg               *config.Config
	store             *db.Store
	mgr               *sandbox.Manager
	mcp               *mcp.Server
	mux               *http.ServeMux
	loginLimiter      *loginLimiter
	passwordLimiter   *loginLimiter
	mcpAuthLimiter    *loginLimiter
	mcpAuthIPLimiter  *loginLimiter
	transferLimiter   *loginLimiter
	previewLimiter    *loginLimiter
	panelLimiter      *loginLimiter
	panelIPLimiter    *loginLimiter
	mcpRequestLimiter *loginLimiter

	registerMu      sync.Mutex
	bcryptSem       chan struct{}
	adminMu         sync.Mutex
	settingsMu      sync.Mutex
	keyMu           sync.Mutex
	registerLimiter *loginLimiter
	uploadSem       chan struct{}
	uploadMu        sync.Mutex
	uploadPerIP     map[string]int

	streamMu          sync.Mutex
	streamTotal       int
	streamPerKey      map[int64]int
	streamPerUser     map[int64]int
	streamSeq         uint64
	streamCancels     map[int64]map[uint64]context.CancelFunc
	streamUserCancels map[int64]map[uint64]context.CancelFunc

	mcpBodyMu      sync.Mutex
	mcpBodyActive  int
	mcpBodyPerKey  map[int64]int
	messageLimiter *loginLimiter

	downloadSem   chan struct{}
	downloadMu    sync.Mutex
	downloadPerIP map[string]int

	previewSem   chan struct{}
	previewMu    sync.Mutex
	previewPerIP map[string]int

	sessionMu        sync.Mutex
	sessionOwner     map[string]mcpSessionOwner
	sessionKeyCount  map[int64]int
	sessionUserCount map[int64]int
	sessionSweepAt   time.Time

	healthMu      sync.Mutex
	healthAt      time.Time
	healthOK      bool
	healthPinging bool
	healthDone    chan struct{}
	publicBase    *url.URL

	opCtx    context.Context
	opCancel context.CancelFunc
}

type clientIPCtxKey struct{}

const (
	maxMCPStreams            = 64
	maxMCPStreamsPerKey      = 8
	maxMCPStreamsPerUser     = 8
	maxMCPBoundSessions      = 8192
	maxMCPBoundSessionsKey   = 128
	maxMCPBoundSessionsUser  = 256
	mcpSessionIdleTTL        = 24 * time.Hour
	maxMCPBodyConcurrent     = 8
	maxMCPBodyPerKey         = 2
	maxMCPMessagesPerMinute  = 240
	maxMCPRequestsPerMinute  = 600
	maxPanelIPRequestsPerMin = 1200
	maxTransferStreams       = 24
	maxTransferPerIP         = 8
	maxPreviewStreams        = 64
	maxPreviewPerIP          = 16
	previewRequestsPerMin    = 6000
	sseWriteIdleTimeout      = 90 * time.Second
	maxMCPInitializeProbe    = 64 << 10
)

// New builds the HTTP server.
func New(cfg *config.Config, store *db.Store, mgr *sandbox.Manager, mcpSrv *mcp.Server) *Server {
	opCtx, opCancel := context.WithCancel(context.Background())
	s := &Server{
		opCtx:             opCtx,
		opCancel:          opCancel,
		cfg:               cfg,
		store:             store,
		mgr:               mgr,
		mcp:               mcpSrv,
		mux:               http.NewServeMux(),
		loginLimiter:      newLoginLimiter(cfg.LoginMaxAttempts, cfg.LoginWindow, cfg.LoginBlock),
		passwordLimiter:   newLoginLimiter(cfg.LoginMaxAttempts, cfg.LoginWindow, cfg.LoginBlock),
		registerLimiter:   newLoginLimiter(30, cfg.LoginWindow, cfg.LoginBlock),
		mcpAuthLimiter:    newLoginLimiter(30, time.Minute, 5*time.Minute),
		mcpAuthIPLimiter:  newLoginLimiter(90, time.Minute, 5*time.Minute),
		transferLimiter:   newLoginLimiter(600, time.Minute, time.Minute),
		previewLimiter:    newLoginLimiter(previewRequestsPerMin, time.Minute, time.Minute),
		panelLimiter:      newLoginLimiter(300, time.Minute, 30*time.Second),
		panelIPLimiter:    newLoginLimiter(maxPanelIPRequestsPerMin, time.Minute, 30*time.Second),
		mcpRequestLimiter: newLoginLimiter(maxMCPRequestsPerMinute, time.Minute, time.Minute),
		bcryptSem:         make(chan struct{}, 4),
		uploadSem:         make(chan struct{}, 4),
		uploadPerIP:       make(map[string]int),
		messageLimiter:    newLoginLimiter(maxMCPMessagesPerMinute, time.Minute, time.Minute),
		downloadSem:       make(chan struct{}, maxTransferStreams),
		downloadPerIP:     make(map[string]int),
		previewSem:        make(chan struct{}, maxPreviewStreams),
		previewPerIP:      make(map[string]int),
	}
	if cfg.PublicBaseURL != "" {
		if parsed, err := url.Parse(cfg.PublicBaseURL); err == nil {
			s.publicBase = parsed
		}
	}
	s.routes()
	return s
}

// Handler returns the root handler.
func (s *Server) Handler() http.Handler {
	return s.securityHeaders(s.logRequests(s.csrf(s.withClientIP(s.mux))))
}

// Shutdown cancels long-running administrative operations so HTTP shutdown can
// wait for their handlers to return before the database is closed.
func (s *Server) Shutdown() {
	if s != nil && s.opCancel != nil {
		s.opCancel()
	}
}

func (s *Server) operationContext() context.Context {
	if s != nil && s.opCtx != nil {
		return s.opCtx
	}
	return context.Background()
}

func (s *Server) withClientIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := s.computeClientIP(r)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientIPCtxKey{}, ip)))
	})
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
		ctx, cancel := context.WithCancel(r.Context())
		token := s.registerStreamCancel(key.ID, key.UserID, cancel)
		defer s.unregisterStreamCancel(key.ID, key.UserID, token)
		defer cancel()
		r = r.WithContext(ctx)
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

func (s *Server) registerStreamCancel(keyID, userID int64, cancel context.CancelFunc) uint64 {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.streamCancels == nil {
		s.streamCancels = make(map[int64]map[uint64]context.CancelFunc)
	}
	if s.streamUserCancels == nil {
		s.streamUserCancels = make(map[int64]map[uint64]context.CancelFunc)
	}
	s.streamSeq++
	token := s.streamSeq
	if s.streamCancels[keyID] == nil {
		s.streamCancels[keyID] = make(map[uint64]context.CancelFunc)
	}
	s.streamCancels[keyID][token] = cancel
	if userID != 0 {
		if s.streamUserCancels[userID] == nil {
			s.streamUserCancels[userID] = make(map[uint64]context.CancelFunc)
		}
		s.streamUserCancels[userID][token] = cancel
	}
	return token
}

func (s *Server) unregisterStreamCancel(keyID, userID int64, token uint64) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if m := s.streamCancels[keyID]; m != nil {
		delete(m, token)
		if len(m) == 0 {
			delete(s.streamCancels, keyID)
		}
	}
	if userID != 0 {
		if m := s.streamUserCancels[userID]; m != nil {
			delete(m, token)
			if len(m) == 0 {
				delete(s.streamUserCancels, userID)
			}
		}
	}
}

// closeKeyStreams cancels active MCP streams and tool calls for a key after it
// is rotated, disabled or deleted.
func (s *Server) closeKeyStreams(keyID int64) {
	s.streamMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.streamCancels[keyID]))
	for _, cancel := range s.streamCancels[keyID] {
		cancels = append(cancels, cancel)
	}
	s.streamMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if s.mcp != nil {
		s.mcp.CancelKeyCalls(keyID)
	}
	s.unbindSessions(func(owner mcpSessionOwner) bool { return owner.keyID == keyID })
}

// closeUserStreams cancels every active MCP stream and tool call owned by a
// user. It does not depend on a key snapshot, so concurrent key creation or a
// transient database error cannot leave old credentials running.
func (s *Server) closeUserStreams(userID int64) {
	s.streamMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.streamUserCancels[userID]))
	for _, cancel := range s.streamUserCancels[userID] {
		cancels = append(cancels, cancel)
	}
	s.streamMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if s.mcp != nil {
		s.mcp.CancelUserCalls(userID)
	}
	s.unbindSessions(func(owner mcpSessionOwner) bool { return owner.userID == userID })
}

func (s *Server) unbindSessions(match func(mcpSessionOwner) bool) {
	s.sessionMu.Lock()
	s.ensureSessionCountsLocked()
	var dropped []string
	for id, owner := range s.sessionOwner {
		if match(owner) {
			s.untrackSessionOwnerLocked(id)
			dropped = append(dropped, id)
		}
	}
	s.sessionMu.Unlock()
	if s.mcp != nil {
		for _, id := range dropped {
			s.mcp.DropStreamableSession(id)
		}
	}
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

func (s *Server) previewGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := s.clientIP(r)
		key := "preview|" + ip
		ok, wait := s.previewLimiter.begin(key)
		if !ok {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many preview requests")
			return
		}
		if !s.acquirePreview(ip) {
			s.previewLimiter.finish(key, true)
			writeErr(w, http.StatusTooManyRequests, "too many concurrent preview requests")
			return
		}
		defer s.releasePreview(ip)
		sw := &statusWriter{ResponseWriter: w}
		panicked := true
		defer func() {
			success := !panicked && (sw.status == 0 || sw.status < http.StatusBadRequest)
			// Preview traffic is metered whether it succeeds or fails: a valid
			// signed URL must not bypass the request budget.
			s.previewLimiter.finishCounted(key, success)
		}()
		next(sw, r)
		panicked = false
	}
}

func (s *Server) acquirePreview(ip string) bool {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	if s.previewPerIP == nil {
		s.previewPerIP = make(map[string]int)
	}
	if len(s.previewPerIP) >= 10000 {
		for key, n := range s.previewPerIP {
			if n <= 0 {
				delete(s.previewPerIP, key)
			}
		}
		if len(s.previewPerIP) >= 10000 {
			return false
		}
	}
	if s.previewPerIP[ip] >= maxPreviewPerIP {
		return false
	}
	select {
	case s.previewSem <- struct{}{}:
		s.previewPerIP[ip]++
		return true
	default:
		return false
	}
}

func (s *Server) releasePreview(ip string) {
	select {
	case <-s.previewSem:
	default:
		return
	}
	s.previewMu.Lock()
	if s.previewPerIP[ip] > 1 {
		s.previewPerIP[ip]--
	} else {
		delete(s.previewPerIP, ip)
	}
	s.previewMu.Unlock()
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

// RunMaintenance periodically purges stale login-limiter entries. The caller
// adds the goroutine to its shutdown wait group before returning.
func (s *Server) RunMaintenance(ctx context.Context, wg *sync.WaitGroup) {
	ticker := time.NewTicker(10 * time.Minute)
	wg.Add(1)
	go func() {
		defer wg.Done()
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
				s.mcpAuthIPLimiter.cleanup()
				s.transferLimiter.cleanup()
				s.previewLimiter.cleanup()
				s.panelLimiter.cleanup()
				s.panelIPLimiter.cleanup()
				s.mcpRequestLimiter.cleanup()
				s.messageLimiter.cleanup()
			}
		}
	}()
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)

	// Panel API.
	s.mux.HandleFunc("GET /api/csrf", s.handleCSRF)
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
	s.mux.HandleFunc("GET /api/jobs/{id}", s.withAuth(s.handleJob))
	s.mux.HandleFunc("POST /api/jobs/cleanup", s.withAuth(s.handleJobsCleanup))
	s.mux.HandleFunc("GET /api/settings", s.withAdmin(s.handleGetSettings))
	s.mux.HandleFunc("PATCH /api/settings", s.withAdmin(s.handleUpdateSettings))
	s.mux.HandleFunc("GET /api/users", s.withAdmin(s.handleListUsers))
	s.mux.HandleFunc("PATCH /api/users/{id}", s.withAdmin(s.handleUpdateUser))
	s.mux.HandleFunc("DELETE /api/users/{id}", s.withAdmin(s.handleDeleteUser))
	s.mux.HandleFunc("GET /api/audit", s.withAdmin(s.handleAudit))

	// Signed transfer endpoints (no session; HMAC verified).
	s.mux.HandleFunc("GET /transfer/download", s.downloadGuard(s.transferGuard(s.handleTransferDownload)))
	s.mux.HandleFunc("GET /transfer/archive", s.downloadGuard(s.transferGuard(s.handleTransferArchive)))
	s.mux.HandleFunc("GET /transfer/preview", s.downloadGuard(s.transferGuard(s.handleTransferPreview)))
	s.mux.HandleFunc("GET /preview-site/{token}", s.previewGuard(s.handlePreviewSiteRedirect))
	s.mux.HandleFunc("GET /preview-site/{token}/{rest...}", s.previewGuard(s.handlePreviewSite))
	s.mux.HandleFunc("PUT /transfer/upload", s.transferGuard(s.handleTransferUpload))

	// MCP endpoints.
	// Streamable HTTP (2025-03-26+) with a stateless fallback for clients
	// that skip the initialize/session handshake.
	s.mux.Handle("POST /mcp", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcpBodyGuard(s.mcpInitializeGuard(s.mcp.Handler())), 0))))
	s.mux.Handle("GET /mcp", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcp.Handler(), sseWriteIdleTimeout))))
	s.mux.Handle("DELETE /mcp", s.mcpAuth(s.mcpSessionGuard(s.mcp.Handler())))
	s.mux.Handle("POST /mcp/rpc", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcpBodyGuard(s.mcp.StatelessHandler()), 0))))

	// Legacy HTTP+SSE transport (2024-11-05). Older clients open /sse and
	// post messages to /message; some use /messages and session_id.
	s.mux.Handle("GET /sse", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcp.SSEHandler(), sseWriteIdleTimeout))))
	s.mux.Handle("GET /sse/", s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcp.SSEHandler(), sseWriteIdleTimeout))))
	for _, path := range []string{"/message", "/message/", "/messages", "/messages/"} {
		s.mux.Handle("POST "+path, s.mcpAuth(s.mcpSessionGuard(s.streamGuard(s.mcpBodyGuard(s.messageGuard(s.mcp.MessageHandler())), 0))))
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
		setResponseDeadlines(w, r)
		next.ServeHTTP(w, r)
	})
}

func requestHasBody(r *http.Request) bool {
	return r.ContentLength > 0 || len(r.TransferEncoding) > 0
}

func setResponseDeadlines(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	rc := http.NewResponseController(w)
	switch {
	case r.Method == http.MethodGet && isLegacySSEPath(path):
		// SSE is a long-lived stream and keeps its unbounded write deadline.
		// Only a request that declares a body gets a bounded read deadline;
		// normal streaming GETs have no request body to drain.
		if requestHasBody(r) {
			_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		}
		return
	case path == "/mcp" || path == "/mcp/" || path == "/mcp/rpc" || path == "/mcp/rpc/":
		// POST/DELETE requests have a body and need a bounded read deadline.
		// GET /mcp is a server-to-client listening stream: a read deadline
		// would cancel the request context while the client is idle, even
		// though the connection is healthy. Streamable HTTP heartbeats keep
		// the write deadline fresh. A GET that carries a body is still bounded.
		if r.Method != http.MethodGet || requestHasBody(r) {
			_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		}
		_ = rc.SetWriteDeadline(time.Now().Add(70 * time.Minute))
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/api/users/"):
		// Account deletion can perform several bounded cleanup phases.
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		_ = rc.SetWriteDeadline(time.Now().Add(4 * time.Minute))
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
		// The CSRF middleware may attach Set-Cookie to the same response.
		// Keep static assets out of shared caches.
		w.Header().Set("Cache-Control", "private, max-age=300")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	if r.Header.Get("If-None-Match") == asset.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(asset.data)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	for {
		s.healthMu.Lock()
		if time.Since(s.healthAt) < 5*time.Second {
			ok := s.healthOK
			s.healthMu.Unlock()
			if !ok {
				writeErr(w, http.StatusServiceUnavailable, "database unavailable")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		if s.healthPinging {
			done := s.healthDone
			s.healthMu.Unlock()
			<-done
			continue
		}
		s.healthPinging = true
		done := make(chan struct{})
		s.healthDone = done
		s.healthMu.Unlock()
		// Do not inherit the client request context: a canceled health probe
		// must not poison the cached status for every other caller.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := s.store.DB().PingContext(ctx)
		cancel()
		s.healthMu.Lock()
		s.healthAt = time.Now()
		s.healthOK = err == nil
		s.healthPinging = false
		close(done)
		s.healthMu.Unlock()
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
}

func (s *Server) handleCSRF(w http.ResponseWriter, r *http.Request) {
	token, err := auth.RandomID(16)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "random generation failed")
		return
	}
	s.setCSRFCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]any{"csrf_token": token})
}

func (s *Server) csrfCookieMaxAge() int {
	if s != nil && s.cfg != nil && s.cfg.SessionTTL > 0 {
		if secs := int(s.cfg.SessionTTL.Seconds()); secs > 0 {
			return secs
		}
	}
	return 7 * 24 * 60 * 60
}

func (s *Server) setCSRFCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookie, Value: token, Path: "/", MaxAge: s.csrfCookieMaxAge(),
		SameSite: http.SameSiteLaxMode, Secure: s.cfg.SecureCookies,
	})
}

// ---- middleware ----

var errUnauthenticated = errors.New("not authenticated")

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ipKey := "panelip|" + s.clientIP(r)
		ipAllowed, ipWait := s.panelIPLimiter.begin(ipKey)
		if !ipAllowed {
			secs := int(ipWait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many requests; retry shortly")
			return
		}
		defer s.panelIPLimiter.finishCounted(ipKey, true)
		user, err := s.currentUser(r)
		if err != nil {
			if errors.Is(err, errUnauthenticated) {
				writeErr(w, http.StatusUnauthorized, "not authenticated")
				return
			}
			writeErr(w, http.StatusServiceUnavailable, "authentication temporarily unavailable")
			return
		}
		key := "panel|" + strconv.FormatInt(user.ID, 10)
		allowed, wait := s.panelLimiter.begin(key)
		if !allowed {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many requests; retry shortly")
			return
		}
		defer s.panelLimiter.finishCounted(key, true)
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

func (s *Server) currentUser(r *http.Request) (*db.User, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, errUnauthenticated
	}
	user, err := s.store.GetSessionUser(auth.HashToken(c.Value))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, errUnauthenticated
		}
		return nil, err
	}
	return user, nil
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
		// Count failures per client and token, and separately cap total
		// failures per client. Rotating tokens must not create unlimited
		// independent buckets from one source address.
		ip := s.clientIP(r)
		limiterKey := "mcpauth|" + ip + "|" + prefix
		ipKey := "mcpauthip|" + ip
		if ok, wait := s.mcpAuthIPLimiter.begin(ipKey); !ok {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many invalid api key attempts")
			return
		}
		if ok, wait := s.mcpAuthLimiter.begin(limiterKey); !ok {
			s.mcpAuthIPLimiter.finish(ipKey, true)
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many invalid api key attempts")
			return
		}
		key, err := s.store.GetKeyByHash(tokenHash)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				s.mcpAuthLimiter.finish(limiterKey, false)
				s.mcpAuthIPLimiter.finish(ipKey, false)
				writeErr(w, http.StatusUnauthorized, "invalid api key")
				return
			}
			// A database outage is not an invalid credential. Do not count
			// it toward the failure limiter, or a transient error would lock
			// out every client sharing the source address.
			s.mcpAuthLimiter.finish(limiterKey, true)
			s.mcpAuthIPLimiter.finish(ipKey, true)
			writeErr(w, http.StatusServiceUnavailable, "authentication temporarily unavailable")
			return
		}
		if !key.Enabled {
			s.mcpAuthLimiter.finish(limiterKey, false)
			s.mcpAuthIPLimiter.finish(ipKey, false)
			writeErr(w, http.StatusUnauthorized, "invalid api key")
			return
		}
		s.mcpAuthLimiter.reset(limiterKey)
		s.mcpAuthIPLimiter.finish(ipKey, true)
		reqKey := "mcpreq|" + strconv.FormatInt(key.ID, 10)
		if allowed, wait := s.mcpRequestLimiter.begin(reqKey); !allowed {
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "too many MCP requests; retry shortly")
			return
		}
		// Count the request immediately and release the in-flight slot so
		// long-lived SSE streams do not consume the burst budget while open.
		s.mcpRequestLimiter.finishCounted(reqKey, true)
		// Register cancellation before publishing the authenticated request so
		// a revocation racing with the middleware chain cannot miss it. Re-read
		// the key under the same registration window and reject if it changed.
		reqCtx, reqCancel := context.WithCancel(r.Context())
		cancelToken := s.registerStreamCancel(key.ID, key.UserID, reqCancel)
		defer s.unregisterStreamCancel(key.ID, key.UserID, cancelToken)
		defer reqCancel()
		current, kerr := s.store.GetKeyForCall(key.ID)
		if kerr != nil {
			if errors.Is(kerr, db.ErrNotFound) {
				writeErr(w, http.StatusUnauthorized, "invalid api key")
				return
			}
			writeErr(w, http.StatusServiceUnavailable, "authentication temporarily unavailable")
			return
		}
		if !current.Enabled || current.UserID != key.UserID || key.KeyHash == "" || current.KeyHash != key.KeyHash {
			writeErr(w, http.StatusUnauthorized, "invalid api key")
			return
		}
		key = current
		r = r.WithContext(mcp.WithKey(reqCtx, key))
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
		if isLegacyMCPUnknownSubpath(r.URL.Path) {
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
		// Protocol 2026-07-28 removed protocol-level sessions. mcp-go ignores
		// Mcp-Session-Id for modern requests on the Streamable HTTP endpoints.
		// Legacy /message endpoints still look up sessions by query parameter
		// and must always validate ownership, even if a client sends a modern
		// protocol header.
		var sessionID string
		skipSessionGuard := isStreamableMCPPath(r.URL.Path) && isModernMCPProtocol(r)
		if !skipSessionGuard {
			var err error
			sessionID, err = mcpSessionID(r)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "conflicting MCP session ids")
				return
			}
			if sessionID != "" && !validMCPSessionID(sessionID) {
				writeErr(w, http.StatusNotFound, "session not found")
				return
			}
			if sessionID != "" && !s.sessionOwnedBy(sessionID, key.ID) {
				writeErr(w, http.StatusNotFound, "session not found")
				return
			}
			if sessionID != "" && r.Method == http.MethodDelete {
				// The transport removes its own state on DELETE; release the
				// ownership entry too so a closed session stops counting against
				// the per-key and per-user binding limits.
				defer s.unbindMCPSession(sessionID)
			}
		}
		if r.Method == http.MethodGet && isLegacySSEPath(r.URL.Path) && !s.canBindMCPSession(key.ID, key.UserID) {
			writeErr(w, http.StatusServiceUnavailable, "too many active MCP sessions")
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r = r.WithContext(ctx)
		bw := &mcpSessionWriter{ResponseWriter: w, srv: s, keyID: key.ID, userID: key.UserID}
		if isLegacySSEPath(r.URL.Path) {
			bw.cancel = cancel
		}
		next.ServeHTTP(bw, r)
		if isLegacySSEPath(r.URL.Path) && bw.bound && bw.sessionID != "" {
			if s.mcp != nil {
				s.mcp.CancelSessionCalls(bw.sessionID)
			}
			s.unbindMCPSession(bw.sessionID)
		}
		if bw.rejected && bw.rejectedSessionID != "" {
			s.mcp.DropStreamableSession(bw.rejectedSessionID)
		}
	})
}

func isLegacySSEPath(path string) bool {
	return path == "/sse" || path == "/sse/"
}

func isLegacyMCPUnknownSubpath(path string) bool {
	for _, prefix := range []string{"/sse/", "/message/", "/messages/"} {
		if strings.HasPrefix(path, prefix) {
			switch {
			case prefix == "/sse/" && isLegacySSEPath(path):
				return false
			case prefix != "/sse/" && isLegacyMessagePath(path):
				return false
			default:
				return true
			}
		}
	}
	return false
}

func isStreamableMCPPath(path string) bool {
	path = strings.TrimSuffix(path, "/")
	return path == "/mcp" || path == "/mcp/rpc"
}

// mcpInitializeGuard rejects initialize requests before mcp-go allocates a
// transport session when the binding quota is already full. It only buffers
// small request bodies; oversized or chunked requests fall through to the
// post-response cleanup path.
func (s *Server) mcpInitializeGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := mcp.KeyFromContext(r.Context())
		if key == nil || r.Method != http.MethodPost || r.URL.Path != "/mcp" ||
			r.Header.Get(mcpgo.HeaderSessionID) != "" || isModernMCPProtocol(r) ||
			r.ContentLength < 0 || r.ContentLength > maxMCPInitializeProbe {
			next.ServeHTTP(w, r)
			return
		}
		oldBody := r.Body
		body, err := io.ReadAll(io.LimitReader(oldBody, maxMCPInitializeProbe+1))
		if err != nil {
			_ = oldBody.Close()
			writeErr(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if len(body) > maxMCPInitializeProbe {
			r.Body = &replayBody{Reader: io.MultiReader(bytes.NewReader(body), oldBody), Closer: oldBody}
			next.ServeHTTP(w, r)
			return
		}
		_ = oldBody.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if isLegacyInitializeBody(body) && !s.canBindMCPSession(key.ID, key.UserID) {
			writeErr(w, http.StatusServiceUnavailable, "too many active MCP sessions")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type replayBody struct {
	io.Reader
	io.Closer
}

func isLegacyInitializeBody(body []byte) bool {
	var peek struct {
		Method string `json:"method"`
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &peek); err != nil {
		return false
	}
	if peek.Method != "initialize" {
		return false
	}
	if raw, ok := peek.Params.Meta[mcpgo.MetaKeyProtocolVersion]; ok {
		var version string
		if json.Unmarshal(raw, &version) == nil && mcpgo.IsModernProtocol(version) {
			return false
		}
	}
	return true
}

func isModernMCPProtocol(r *http.Request) bool {
	return mcpgo.IsModernProtocol(strings.TrimSpace(r.Header.Get(mcpgo.HeaderProtocolVersion)))
}

func (s *Server) unbindMCPSession(sessionID string) {
	s.sessionMu.Lock()
	s.ensureSessionCountsLocked()
	s.untrackSessionOwnerLocked(sessionID)
	s.sessionMu.Unlock()
}

func (s *Server) ensureSessionCountsLocked() {
	if s.sessionKeyCount != nil && s.sessionUserCount != nil {
		return
	}
	s.sessionKeyCount = make(map[int64]int)
	s.sessionUserCount = make(map[int64]int)
	for _, owner := range s.sessionOwner {
		s.sessionKeyCount[owner.keyID]++
		s.sessionUserCount[owner.userID]++
	}
}

func (s *Server) trackSessionOwnerLocked(id string, owner mcpSessionOwner) {
	s.ensureSessionCountsLocked()
	if old, ok := s.sessionOwner[id]; ok {
		s.untrackSessionOwnerLocked(id)
		if old.keyID == owner.keyID && old.userID == owner.userID {
			// Re-track only the timestamp change.
			s.sessionOwner[id] = owner
			s.sessionKeyCount[owner.keyID]++
			s.sessionUserCount[owner.userID]++
			return
		}
	}
	s.sessionOwner[id] = owner
	s.sessionKeyCount[owner.keyID]++
	s.sessionUserCount[owner.userID]++
}

func (s *Server) untrackSessionOwnerLocked(id string) {
	owner, ok := s.sessionOwner[id]
	if !ok {
		return
	}
	delete(s.sessionOwner, id)
	if s.sessionKeyCount != nil {
		if s.sessionKeyCount[owner.keyID] > 1 {
			s.sessionKeyCount[owner.keyID]--
		} else {
			delete(s.sessionKeyCount, owner.keyID)
		}
	}
	if s.sessionUserCount != nil {
		if s.sessionUserCount[owner.userID] > 1 {
			s.sessionUserCount[owner.userID]--
		} else {
			delete(s.sessionUserCount, owner.userID)
		}
	}
}

func (s *Server) sweepExpiredSessionsLocked(now time.Time) {
	if now.Sub(s.sessionSweepAt) < time.Minute && len(s.sessionOwner) < maxMCPBoundSessions {
		return
	}
	s.sessionSweepAt = now
	var expired []string
	for id, owner := range s.sessionOwner {
		if now.Sub(owner.at) > mcpSessionIdleTTL {
			expired = append(expired, id)
		}
	}
	for _, id := range expired {
		s.untrackSessionOwnerLocked(id)
	}
}

func mcpSessionID(r *http.Request) (string, error) {
	header := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	if !isLegacyMessagePath(r.URL.Path) {
		// Streamable HTTP reads only the Mcp-Session-Id header. Ignoring a
		// query value here keeps the guard and the transport consistent.
		return header, nil
	}
	q := r.URL.Query()
	if q.Get("sessionId") == "" {
		for _, name := range []string{"session_id", "session", "sid"} {
			if v := q.Get(name); v != "" {
				q.Set("sessionId", v)
				r.URL.RawQuery = q.Encode()
				break
			}
		}
	}
	query := strings.TrimSpace(q.Get("sessionId"))
	if header != "" && query != "" && header != query {
		return "", errors.New("conflicting MCP session ids")
	}
	if query != "" {
		return query, nil
	}
	return header, nil
}

func isLegacyMessagePath(path string) bool {
	return path == "/message" || path == "/message/" || path == "/messages" || path == "/messages/"
}

func (s *Server) sessionOwnedBy(sessionID string, keyID int64) bool {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	owner, ok := s.sessionOwner[sessionID]
	if !ok {
		return false
	}
	if time.Since(owner.at) > mcpSessionIdleTTL {
		s.ensureSessionCountsLocked()
		s.untrackSessionOwnerLocked(sessionID)
		return false
	}
	if owner.keyID != keyID {
		return false
	}
	owner.at = time.Now()
	s.sessionOwner[sessionID] = owner
	return true
}

func (s *Server) bindMCPSession(sessionID string, keyID, userID int64) bool {
	sessionID = strings.TrimSpace(sessionID)
	if !validMCPSessionID(sessionID) {
		return false
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if s.sessionOwner == nil {
		s.sessionOwner = make(map[string]mcpSessionOwner)
	}
	s.ensureSessionCountsLocked()
	if owner, ok := s.sessionOwner[sessionID]; ok {
		// Never let a response from another request steal an existing id.
		if owner.keyID != keyID {
			return false
		}
		s.trackSessionOwnerLocked(sessionID, mcpSessionOwner{keyID: keyID, userID: userID, at: time.Now()})
		return true
	}
	if !s.mcpSessionCapacityLocked(keyID, userID, time.Now()) {
		return false
	}
	s.trackSessionOwnerLocked(sessionID, mcpSessionOwner{keyID: keyID, userID: userID, at: time.Now()})
	return true
}

func (s *Server) canBindMCPSession(keyID, userID int64) bool {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if s.sessionOwner == nil {
		s.sessionOwner = make(map[string]mcpSessionOwner)
	}
	s.ensureSessionCountsLocked()
	return s.mcpSessionCapacityLocked(keyID, userID, time.Now())
}

// mcpSessionCapacityLocked checks the global, per-key and per-user limits
// using maintained counters. Expired entries are swept periodically or when
// the global table is full. The caller must hold sessionMu.
func (s *Server) mcpSessionCapacityLocked(keyID, userID int64, now time.Time) bool {
	s.ensureSessionCountsLocked()
	s.sweepExpiredSessionsLocked(now)
	if len(s.sessionOwner) >= maxMCPBoundSessions {
		// Refuse new bindings instead of evicting a live session. Eviction
		// would turn a table-filling attack into random 404s for other clients.
		return false
	}
	return s.sessionKeyCount[keyID] < maxMCPBoundSessionsKey &&
		s.sessionUserCount[userID] < maxMCPBoundSessionsUser
}

type mcpSessionWriter struct {
	http.ResponseWriter
	srv               *Server
	keyID             int64
	userID            int64
	scanBuf           []byte
	bound             bool
	sessionID         string
	dataSeen          bool
	rejected          bool
	wroteHeader       bool
	cancel            context.CancelFunc
	rejectedSessionID string
}

func (w *mcpSessionWriter) WriteHeader(code int) {
	if w.rejected {
		return
	}
	if !w.captureHeader() {
		w.reject()
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *mcpSessionWriter) Write(p []byte) (int, error) {
	if w.rejected {
		return 0, errors.New("MCP session binding rejected")
	}
	if !w.captureHeader() {
		w.reject()
		return 0, errors.New("MCP session binding rejected")
	}
	if !w.bound && len(p) > 0 {
		// Keep a small tail across writes so a session id split between
		// chunks is still found, while fixed memory bounds a long stream.
		w.scanBuf = append(w.scanBuf, p...)
		w.captureSessionFromBytes()
		if w.rejected {
			return 0, errors.New("MCP session binding rejected")
		}
		const keep = 4096
		if !w.bound && len(w.scanBuf) > keep {
			w.scanBuf = append(w.scanBuf[:0], w.scanBuf[len(w.scanBuf)-keep:]...)
		}
	}
	return w.ResponseWriter.Write(p)
}

func (w *mcpSessionWriter) Flush() {
	if w.rejected {
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *mcpSessionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mcpSessionWriter) captureHeader() bool {
	if w.bound {
		return true
	}
	if id := w.ResponseWriter.Header().Get("Mcp-Session-Id"); id != "" {
		if w.srv.bindMCPSession(id, w.keyID, w.userID) {
			w.bound = true
			w.sessionID = id
			w.scanBuf = nil
			return true
		}
		w.rejectedSessionID = id
		return false
	}
	return true
}

func (w *mcpSessionWriter) reject() {
	if w.rejected {
		return
	}
	w.rejected = true
	w.Header().Del("Mcp-Session-Id")
	writeErr(w.ResponseWriter, http.StatusServiceUnavailable, "too many active MCP sessions")
}

func (w *mcpSessionWriter) captureSessionFromBytes() {
	for {
		idx := bytes.IndexByte(w.scanBuf, '\n')
		if idx < 0 {
			return
		}
		line := strings.TrimSuffix(string(w.scanBuf[:idx]), "\r")
		w.scanBuf = w.scanBuf[idx+1:]
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		// Only the first data event of the legacy transport is the endpoint.
		// Tool output can contain arbitrary data lines and must never be
		// interpreted as a session binding.
		if w.dataSeen {
			return
		}
		w.dataSeen = true
		if id := w.srv.sseEndpointSessionID(line); id != "" {
			if w.srv.bindMCPSession(id, w.keyID, w.userID) {
				w.bound = true
				w.sessionID = id
				w.scanBuf = nil
			} else {
				w.reject()
				if w.cancel != nil {
					w.cancel()
				}
			}
		}
		return
	}
}

func (s *Server) sseEndpointSessionID(line string) string {
	const prefix = "data:"
	if !strings.HasPrefix(line, prefix) {
		return ""
	}
	data := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	u, err := url.Parse(data)
	if err != nil {
		return ""
	}
	path := strings.TrimSuffix(u.Path, "/")
	allowed := path == "/message" || path == "/messages"
	if !allowed && s.cfg != nil && s.cfg.PublicBaseURL != "" {
		if base, perr := url.Parse(s.cfg.PublicBaseURL); perr == nil {
			prefixPath := strings.TrimRight(base.Path, "/")
			if prefixPath != "" {
				allowed = path == prefixPath+"/message" || path == prefixPath+"/messages"
			}
		}
	}
	if !allowed {
		return ""
	}
	q := u.Query()
	for _, name := range []string{"sessionId", "session_id", "session", "sid"} {
		if id := strings.TrimSpace(q.Get(name)); id != "" {
			return id
		}
	}
	return ""
}

func validMCPSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r >= 0x7f {
			return false
		}
		switch r {
		case '/', '\\', '"', '\'', '?', '#', '&':
			return false
		}
	}
	return true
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
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid request body")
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
			// Signed transfers are metered on success as well; otherwise the
			// nominal per-IP limit only applies to failed requests.
			s.transferLimiter.finishCounted(key, success)
		}()
		next(sw, r)
		panicked = false
	}
}

func (s *Server) clientIP(r *http.Request) string {
	if ip, ok := r.Context().Value(clientIPCtxKey{}).(string); ok {
		return ip
	}
	return s.computeClientIP(r)
}

func (s *Server) computeClientIP(r *http.Request) string {
	trusted := s.cfg.TrustedProxies
	if trusted == nil {
		trusted, _ = iputil.NewTrustedProxies(nil)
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

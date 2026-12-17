package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpgo "github.com/mark3labs/mcp-go/server"

	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/iputil"
	"github.com/ssdxftx/ai-terminal/internal/perm"
	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

type keyCtxKey struct{}
type ipCtxKey struct{}

// WithKey stores the authenticated MCP key in a context.
func WithKey(ctx context.Context, key *db.MCPKey) context.Context {
	return context.WithValue(ctx, keyCtxKey{}, key)
}

// KeyFromContext returns the authenticated MCP key, if any.
func KeyFromContext(ctx context.Context) *db.MCPKey {
	k, _ := ctx.Value(keyCtxKey{}).(*db.MCPKey)
	return k
}

// Server bundles the MCP server and its HTTP transports.
type Server struct {
	core           *mcpgo.MCPServer
	http           *mcpgo.StreamableHTTPServer
	sse            *mcpgo.SSEServer
	mgr            *sandbox.Manager
	store          *db.Store
	publicBaseURL  string
	trustedProxies *iputil.TrustedProxies

	touchMu sync.Mutex
	touched map[int64]time.Time

	rateMu         sync.Mutex
	callWindow     map[int64]callWindowEntry
	callUserWindow map[int64]callWindowEntry

	toolMu       sync.Mutex
	fsActive     int
	fsUserActive map[int64]int
	execActive   map[int64]int

	sessionStates atomic.Int64
	shuttingDown  atomic.Bool

	callMu             sync.Mutex
	activeCalls        int
	callSeq            uint64
	callCancels        map[int64]map[uint64]context.CancelFunc
	userCallCancels    map[int64]map[uint64]context.CancelFunc
	sessionCallCancels map[string]map[uint64]context.CancelFunc
	closedSessions     map[string]time.Time

	// testAfterKeyRead is an optional hook used by concurrency tests to pause
	// after a key snapshot is validated but before the tool handler runs.
	testAfterKeyRead func()
}

const (
	// maxMCPBodyBytes leaves room for JSON escaping around the 8 MiB tool
	// content limit while still bounding every transport. Escaping can expand
	// control characters several-fold, so keep a wider margin than the raw
	// content limit.
	maxMCPBodyBytes          = 32 << 20
	maxConcurrentFSTools     = 8
	maxConcurrentFSPerUser   = 4
	maxConcurrentExecPerUser = 4
	maxToolCallsPerMinute    = 240
	maxBatchMessages         = 100
	maxTouchedEntries        = 10000
	maxRateWindows           = 4096
	maxTransportSessions     = 8192
	transportSessionIdleTTL  = 24 * time.Hour
)

type callWindowEntry struct {
	start time.Time
	count int
}

// New builds the MCP server and registers every tool.
func New(mgr *sandbox.Manager, store *db.Store, publicBaseURL string, trustedProxies *iputil.TrustedProxies) *Server {
	if trustedProxies == nil {
		// A nil proxy list means "trust no forwarding headers". Callers that
		// need loopback proxy support must pass it explicitly.
		trustedProxies, _ = iputil.NewTrustedProxies(nil)
	}
	s := &Server{mgr: mgr, store: store, publicBaseURL: publicBaseURL, trustedProxies: trustedProxies}
	hooks := &mcpgo.Hooks{}
	hooks.AddOnRegisterSession(func(ctx context.Context, session mcpgo.ClientSession) {
		if s.sessionStates.Add(1) > maxTransportSessions {
			// Refuse unbounded per-session transport state. mcp-go registers
			// the session before invoking the hook, so unregister both the
			// core session and the transport-side session state.
			id := session.SessionID()
			s.core.UnregisterSession(ctx, id)
			if s.http != nil {
				s.DropStreamableSession(id)
			}
		}
	})
	hooks.AddOnUnregisterSession(func(context.Context, mcpgo.ClientSession) {
		if s.sessionStates.Add(-1) < 0 {
			s.sessionStates.Store(0)
		}
	})
	s.core = mcpgo.NewMCPServer(
		"ai-terminal",
		"1.0.0",
		mcpgo.WithToolCapabilities(false),
		mcpgo.WithRecovery(),
		mcpgo.WithInstructions("Terminal sandbox for AI. Commands run in an isolated sandbox; files live under /workspace."),
		mcpgo.WithToolFilter(s.toolFilter),
		mcpgo.WithHooks(hooks),
	)
	s.registerTools()
	s.http = mcpgo.NewStreamableHTTPServer(s.core,
		mcpgo.WithHTTPContextFunc(s.injectRequest),
		mcpgo.WithMaxRequestBodyBytes(maxMCPBodyBytes),
		// Streamable HTTP listening streams are idle by design. A heartbeat
		// keeps the response write deadline fresh without depending on client
		// traffic.
		mcpgo.WithHeartbeatInterval(25*time.Second),
		// Remove per-session tools, resources and log state after a day of
		// inactivity. Without this, clients that disconnect without DELETE
		// leave transport state behind until the process exits.
		mcpgo.WithSessionIdleTTL(transportSessionIdleTTL),
		// The endpoint is authenticated with a bearer key, so DNS-rebinding
		// protection (which rejects proxied Host headers on loopback) would
		// only break legitimate reverse-proxy deployments.
		mcpgo.WithDisableLocalhostProtection(true),
	)

	sseOpts := []mcpgo.SSEOption{
		mcpgo.WithSSEContextFunc(s.injectRequest),
		mcpgo.WithSSEDisableLocalhostProtection(true),
		mcpgo.WithSSEMaxRequestBodyBytes(maxMCPBodyBytes),
		mcpgo.WithKeepAlive(true),
		mcpgo.WithKeepAliveInterval(25 * time.Second),
		mcpgo.WithSSECORS(
			mcpgo.WithCORSAllowedOrigins("*"),
			mcpgo.WithCORSAllowedMethods(http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions),
			mcpgo.WithCORSAllowedHeaders("Authorization", "Content-Type", "Mcp-Session-Id", "MCP-Protocol-Version", "Last-Event-ID"),
			mcpgo.WithCORSExposedHeaders("Mcp-Session-Id"),
			mcpgo.WithCORSMaxAge(600),
		),
	}
	if s.publicBaseURL != "" {
		sseOpts = append(sseOpts, mcpgo.WithBaseURL(s.publicBaseURL))
	}
	s.sse = mcpgo.NewSSEServer(s.core, sseOpts...)
	return s
}

// Shutdown closes active Streamable HTTP and legacy SSE sessions so the
// caller can then drain the HTTP server without waiting for long-lived
// streams.
func (s *Server) Shutdown(ctx context.Context) error {
	s.callMu.Lock()
	s.shuttingDown.Store(true)
	cancels := s.collectAllCancelsLocked()
	s.callMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	var errs []error
	if s.http != nil {
		if err := s.http.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.sse != nil {
		// SSEServer.Shutdown is a no-op when the server was never Start()ed.
		// CloseSessions directly so embedded legacy SSE clients are released.
		s.sse.CloseSessions()
	}
	for {
		s.callMu.Lock()
		active := s.activeCalls
		s.callMu.Unlock()
		if active == 0 {
			break
		}
		select {
		case <-ctx.Done():
			errs = append(errs, ctx.Err())
			return errors.Join(errs...)
		case <-time.After(10 * time.Millisecond):
		}
	}
	return errors.Join(errs...)
}

func (s *Server) shutdownGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.shuttingDown.Load() {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"server shutting down"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// DropStreamableSession removes all mcp-go transport and core state for a
// session whose HTTP binding was rejected. mcp-go registers the session after
// writing the initialize response, so a rejected binding must clean it up
// explicitly instead of leaving activeSessions and per-session tools behind.
func (s *Server) DropStreamableSession(sessionID string) {
	if s.http == nil || sessionID == "" {
		return
	}
	req, err := http.NewRequest(http.MethodDelete, "/mcp", nil)
	if err != nil {
		return
	}
	req.Header.Set(mcp.HeaderSessionID, sessionID)
	s.http.ServeHTTP(&discardResponseWriter{header: make(http.Header)}, req)
}

type discardResponseWriter struct {
	header http.Header
}

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}

// injectRequest copies the authenticated key and client address into the
// context used by tool handlers.
func (s *Server) injectRequest(ctx context.Context, r *http.Request) context.Context {
	ctx = WithKey(ctx, KeyFromContext(r.Context()))
	ctx = context.WithValue(ctx, ipCtxKey{}, s.clientIP(r))
	return ctx
}

func (s *Server) clientIP(r *http.Request) string {
	trusted := s.trustedProxies
	if trusted == nil {
		trusted, _ = iputil.NewTrustedProxies(nil)
	}
	return trusted.ClientIP(r)
}

// Handler returns the compatibility dispatcher for the /mcp endpoint. It
// serves the Streamable HTTP transport and transparently falls back to the
// stateless JSON-RPC handler for legacy clients that skip the session
// handshake.
func (s *Server) Handler() http.Handler { return s.shutdownGuard(s.compatHandler()) }

// StreamableHandler exposes the raw Streamable HTTP transport.
func (s *Server) StreamableHandler() http.Handler { return s.shutdownGuard(s.http) }

// StatelessHandler exposes the sessionless JSON-RPC endpoint.
func (s *Server) StatelessHandler() http.Handler { return s.shutdownGuard(s.statelessHandler()) }

// SSEHandler exposes the legacy HTTP+SSE event stream (2024-11-05 transport).
func (s *Server) SSEHandler() http.Handler { return s.shutdownGuard(s.sse.SSEHandler()) }

// MessageHandler exposes the legacy SSE message endpoint. Query parameters
// such as session_id are normalized for clients that use a different spelling.
func (s *Server) MessageHandler() http.Handler {
	return s.shutdownGuard(normalizeLegacySession(s.sse.MessageHandler()))
}

// toolFilter hides tools the current key is not allowed to use.
func (s *Server) toolFilter(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	key := KeyFromContext(ctx)
	if key == nil || !key.Enabled {
		return nil
	}
	// Role changes must be visible immediately in tools/list; the cached
	// value is only an optimization and can show stale destructive tools.
	// Only container_reset needs a role lookup, so ordinary calls avoid a
	// database query on every filter invocation.
	var admin bool
	adminChecked := false
	out := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		bit, ok := perm.BitForTool(t.Name)
		if !ok {
			continue
		}
		allowed := perm.Has(key.Permissions, bit)
		if allowed && t.Name == "container_reset" {
			if !adminChecked {
				admin = s.keyIsAdminNow(key)
				adminChecked = true
			}
			allowed = admin
		}
		if allowed {
			out = append(out, t)
			continue
		}
		// mcp-go invokes the filter with a single requested tool for
		// tools/call and with the full catalogue for tools/list. Denied calls
		// never reach the tool handler, so rate-limit and audit them here.
		if len(tools) == 1 {
			s.recordDeniedToolCall(ctx, key, t.Name)
		}
	}
	return out
}

func (s *Server) recordDeniedToolCall(ctx context.Context, key *db.MCPKey, name string) {
	if key == nil {
		return
	}
	if !s.allowToolCall(key.ID, key.UserID) {
		return
	}
	ip, _ := ctx.Value(ipCtxKey{}).(string)
	s.addAudit(&key.UserID, &key.ID, "mcp.denied."+name, "permission denied", ip)
}

func (s *Server) addAudit(userID, keyID *int64, action, detail, ip string) {
	if err := s.store.AddAudit(userID, keyID, action, detail, ip); err != nil {
		slog.Warn("write audit log failed", "err", err, "action", action)
	}
}

// keyIsAdminNow reads the role from the database so role changes take effect
// immediately for both tools/list and destructive tool calls.
func (s *Server) keyIsAdminNow(key *db.MCPKey) bool {
	if key == nil {
		return false
	}
	role, err := s.store.GetUserRoleByID(key.UserID)
	return err == nil && role == "admin"
}

func (s *Server) touchKey(id int64) {
	s.touchMu.Lock()
	now := time.Now()
	if s.touched == nil {
		s.touched = make(map[int64]time.Time)
	}
	if len(s.touched) >= maxTouchedEntries {
		// Drop entries whose throttle window already expired. Only fall back
		// to a full reset if every entry was touched recently, avoiding a
		// burst of database writes from live keys.
		for id, last := range s.touched {
			if now.Sub(last) >= time.Minute {
				delete(s.touched, id)
			}
		}
		if len(s.touched) >= maxTouchedEntries {
			s.touched = make(map[int64]time.Time)
		}
	}
	if last, ok := s.touched[id]; ok && now.Sub(last) < time.Minute {
		s.touchMu.Unlock()
		return
	}
	s.touched[id] = now
	s.touchMu.Unlock()
	_ = s.store.TouchKeyUsed(id)
}

func (s *Server) jobAccess(ctx context.Context) sandbox.JobAccess {
	key := KeyFromContext(ctx)
	if key == nil {
		return sandbox.JobAccess{}
	}
	keyID := key.ID
	// Destructive and cross-user reads must observe role changes immediately.
	return sandbox.JobAccess{UserID: key.UserID, KeyID: &keyID, Admin: s.keyIsAdminNow(key)}
}

func (s *Server) sessionAccess(ctx context.Context) sandbox.SessionAccess {
	key := KeyFromContext(ctx)
	if key == nil {
		return sandbox.SessionAccess{}
	}
	keyID := key.ID
	return sandbox.SessionAccess{UserID: key.UserID, KeyID: &keyID, Admin: s.keyIsAdminNow(key)}
}

func (s *Server) wrap(name string, fn mcpgo.ToolHandlerFunc) mcpgo.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		key := KeyFromContext(ctx)
		if key == nil {
			return mcp.NewToolResultError("missing or invalid API key"), nil
		}
		// Register cancellation before the database validation so a revocation
		// that commits concurrently with the validation always reaches this
		// call. Shutdown checks the same lock, closing the snapshot gap.
		sessionID := ""
		if sess := mcpgo.ClientSessionFromContext(ctx); sess != nil {
			sessionID = sess.SessionID()
		}
		callCtx, cancel := context.WithCancel(ctx)
		token, ok, sessionClosed := s.beginToolCallSessionState(key.ID, key.UserID, sessionID, cancel)
		if !ok {
			cancel()
			if sessionClosed {
				return mcp.NewToolResultError("MCP session is closed"), nil
			}
			return mcp.NewToolResultError("server is shutting down"), nil
		}
		defer func() {
			s.endToolCallSession(key.ID, key.UserID, sessionID, token, cancel)
		}()

		current, err := s.store.GetKeyForCall(key.ID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return mcp.NewToolResultError("missing or invalid API key"), nil
			}
			slog.Error("load API key for tool call failed", "err", err, "key_id", key.ID)
			return mcp.NewToolResultError("authentication temporarily unavailable"), nil
		}
		if !current.Enabled || current.UserID != key.UserID || key.KeyHash == "" || current.KeyHash != key.KeyHash {
			return mcp.NewToolResultError("missing or invalid API key"), nil
		}
		key = current
		ctx = WithKey(ctx, key)
		bit, bitOK := perm.BitForTool(name)
		if !bitOK || !perm.Has(key.Permissions, bit) {
			s.recordDeniedToolCall(ctx, key, name)
			return mcp.NewToolResultError("permission denied"), nil
		}
		if name == "container_reset" && !s.keyIsAdminNow(key) {
			return mcp.NewToolResultError("container_reset requires an administrator key"), nil
		}
		if s.testAfterKeyRead != nil {
			s.testAfterKeyRead()
		}
		if err := callCtx.Err(); err != nil {
			return mcp.NewToolResultError("tool call canceled"), nil
		}
		if !s.allowToolCall(key.ID, key.UserID) {
			return mcp.NewToolResultError("tool call rate limit exceeded; retry shortly"), nil
		}
		if isFSBoundTool(name) {
			if !s.acquireFSTool(key.UserID) {
				return mcp.NewToolResultError("server is busy with file operations; retry shortly"), nil
			}
			defer s.releaseFSTool(key.UserID)
		}
		if name == "exec" || name == "run_code" {
			if !s.acquireUserExec(key.UserID) {
				return mcp.NewToolResultError("too many concurrent commands for this user"), nil
			}
			defer s.releaseUserExec(key.UserID)
		}
		s.touchKey(key.ID)
		ip, _ := ctx.Value(ipCtxKey{}).(string)
		s.addAudit(&key.UserID, &key.ID, "mcp."+name, auditSummary(req), ip)
		if err := callCtx.Err(); err != nil {
			return mcp.NewToolResultError("tool call canceled"), nil
		}
		return fn(WithKey(callCtx, key), req)
	}
}

func (s *Server) beginToolCall(keyID, userID int64, cancel context.CancelFunc) (uint64, bool) {
	return s.beginToolCallSession(keyID, userID, "", cancel)
}

func (s *Server) beginToolCallSession(keyID, userID int64, sessionID string, cancel context.CancelFunc) (uint64, bool) {
	token, ok, _ := s.beginToolCallSessionState(keyID, userID, sessionID, cancel)
	return token, ok
}

func (s *Server) beginToolCallSessionState(keyID, userID int64, sessionID string, cancel context.CancelFunc) (uint64, bool, bool) {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	if s.shuttingDown.Load() {
		return 0, false, false
	}
	if sessionID != "" && s.sessionClosedLocked(sessionID, time.Now()) {
		return 0, false, true
	}
	s.activeCalls++
	token := s.registerToolCancelLocked(keyID, userID, sessionID, cancel)
	return token, true, false
}

func (s *Server) sessionClosedLocked(sessionID string, now time.Time) bool {
	if len(s.closedSessions) == 0 {
		return false
	}
	at, ok := s.closedSessions[sessionID]
	if !ok {
		return false
	}
	if now.Sub(at) > transportSessionIdleTTL {
		delete(s.closedSessions, sessionID)
		return false
	}
	return true
}

func (s *Server) endToolCall(keyID, userID int64, token uint64, cancel context.CancelFunc) {
	s.endToolCallSession(keyID, userID, "", token, cancel)
}

func (s *Server) endToolCallSession(keyID, userID int64, sessionID string, token uint64, cancel context.CancelFunc) {
	s.callMu.Lock()
	if s.activeCalls > 0 {
		s.activeCalls--
	}
	s.unregisterToolCancelLocked(keyID, userID, sessionID, token)
	s.callMu.Unlock()
	cancel()
}

func (s *Server) registerToolCancel(keyID, userID int64, cancel context.CancelFunc) uint64 {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	return s.registerToolCancelLocked(keyID, userID, "", cancel)
}

func (s *Server) registerToolCancelLocked(keyID, userID int64, sessionID string, cancel context.CancelFunc) uint64 {
	if s.callCancels == nil {
		s.callCancels = make(map[int64]map[uint64]context.CancelFunc)
	}
	if s.userCallCancels == nil {
		s.userCallCancels = make(map[int64]map[uint64]context.CancelFunc)
	}
	s.callSeq++
	token := s.callSeq
	if s.callCancels[keyID] == nil {
		s.callCancels[keyID] = make(map[uint64]context.CancelFunc)
	}
	s.callCancels[keyID][token] = cancel
	if userID != 0 {
		if s.userCallCancels[userID] == nil {
			s.userCallCancels[userID] = make(map[uint64]context.CancelFunc)
		}
		s.userCallCancels[userID][token] = cancel
	}
	if sessionID != "" {
		if s.sessionCallCancels == nil {
			s.sessionCallCancels = make(map[string]map[uint64]context.CancelFunc)
		}
		if s.sessionCallCancels[sessionID] == nil {
			s.sessionCallCancels[sessionID] = make(map[uint64]context.CancelFunc)
		}
		s.sessionCallCancels[sessionID][token] = cancel
	}
	return token
}

func (s *Server) unregisterToolCancel(keyID, userID int64, token uint64) {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	s.unregisterToolCancelLocked(keyID, userID, "", token)
}

func (s *Server) unregisterToolCancelLocked(keyID, userID int64, sessionID string, token uint64) {
	if m := s.callCancels[keyID]; m != nil {
		delete(m, token)
		if len(m) == 0 {
			delete(s.callCancels, keyID)
		}
	}
	if userID != 0 {
		if m := s.userCallCancels[userID]; m != nil {
			delete(m, token)
			if len(m) == 0 {
				delete(s.userCallCancels, userID)
			}
		}
	}
	if sessionID != "" {
		if m := s.sessionCallCancels[sessionID]; m != nil {
			delete(m, token)
			if len(m) == 0 {
				delete(s.sessionCallCancels, sessionID)
			}
		}
	}
}

// CancelAllCalls cancels every active tool handler during shutdown.
func (s *Server) CancelAllCalls() {
	s.callMu.Lock()
	cancels := s.collectAllCancelsLocked()
	s.callMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// collectAllCancelsLocked returns one cancel function per active call. The
// user map is a subset of the key map, so iterating the key map avoids calling
// each cancel twice. Callers must hold callMu.
func (s *Server) collectAllCancelsLocked() []context.CancelFunc {
	cancels := make([]context.CancelFunc, 0, len(s.callCancels))
	for _, m := range s.callCancels {
		for _, cancel := range m {
			cancels = append(cancels, cancel)
		}
	}
	return cancels
}

// CancelKeyCalls cancels tool handlers running under a revoked key. This also
// reaches legacy SSE message handlers whose mcp-go context is detached from
// the HTTP request.
func (s *Server) CancelKeyCalls(keyID int64) {
	s.callMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.callCancels[keyID]))
	for _, cancel := range s.callCancels[keyID] {
		cancels = append(cancels, cancel)
	}
	s.callMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// CancelUserCalls cancels every tool handler owned by a user.
func (s *Server) CancelUserCalls(userID int64) {
	if userID == 0 {
		return
	}
	s.callMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.userCallCancels[userID]))
	for _, cancel := range s.userCallCancels[userID] {
		cancels = append(cancels, cancel)
	}
	s.callMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// CancelSessionCalls cancels active tool calls associated with one MCP
// transport session. Legacy SSE handlers run tools on a detached context, so
// closing the SSE stream must explicitly cancel calls bound to its session.
func (s *Server) CancelSessionCalls(sessionID string) {
	if sessionID == "" {
		return
	}
	now := time.Now()
	s.callMu.Lock()
	if s.closedSessions == nil {
		s.closedSessions = make(map[string]time.Time)
	}
	for id, at := range s.closedSessions {
		if now.Sub(at) > transportSessionIdleTTL {
			delete(s.closedSessions, id)
		}
	}
	for len(s.closedSessions) >= maxTransportSessions {
		var oldestID string
		var oldest time.Time
		for id, at := range s.closedSessions {
			if oldestID == "" || at.Before(oldest) {
				oldestID, oldest = id, at
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.closedSessions, oldestID)
	}
	s.closedSessions[sessionID] = now
	cancels := make([]context.CancelFunc, 0, len(s.sessionCallCancels[sessionID]))
	for _, cancel := range s.sessionCallCancels[sessionID] {
		cancels = append(cancels, cancel)
	}
	s.callMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Server) allowToolCall(keyID, userID int64) bool {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	now := time.Now()
	if s.callWindow == nil {
		s.callWindow = make(map[int64]callWindowEntry)
	}
	if s.callUserWindow == nil {
		s.callUserWindow = make(map[int64]callWindowEntry)
	}
	if !rateWindowHasCapacity(s.callWindow, keyID, now) {
		return false
	}
	if userID != 0 && !rateWindowHasCapacity(s.callUserWindow, userID, now) {
		return false
	}
	bumpRateWindow(s.callWindow, keyID, now)
	if userID != 0 {
		bumpRateWindow(s.callUserWindow, userID, now)
	}
	return true
}

// rateWindowHasCapacity performs the bounded cleanup and capacity check for
// one rate-limit bucket. It mutates only expired entries.
func rateWindowHasCapacity(windows map[int64]callWindowEntry, id int64, now time.Time) bool {
	if _, exists := windows[id]; !exists && len(windows) >= maxRateWindows {
		for windowID, entry := range windows {
			if now.Sub(entry.start) >= time.Minute {
				delete(windows, windowID)
			}
		}
		if len(windows) >= maxRateWindows {
			// Refuse a new bucket instead of evicting an active one; eviction
			// would reset a live counter and let a burst of new ids bypass the
			// per-key or per-user limit.
			return false
		}
	}
	entry := windows[id]
	return entry.start.IsZero() || now.Sub(entry.start) >= time.Minute || entry.count < maxToolCallsPerMinute
}

func bumpRateWindow(windows map[int64]callWindowEntry, id int64, now time.Time) {
	entry := windows[id]
	if entry.start.IsZero() || now.Sub(entry.start) >= time.Minute {
		entry = callWindowEntry{start: now}
	}
	entry.count++
	windows[id] = entry
}

func isFSBoundTool(name string) bool {
	switch name {
	case "fs_list", "fs_read", "fs_search", "fs_write", "fs_edit", "fs_move", "fs_delete", "download_url":
		return true
	}
	return false
}

func (s *Server) acquireFSTool(userID int64) bool {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	if s.fsUserActive == nil {
		s.fsUserActive = make(map[int64]int)
	}
	if s.fsActive >= maxConcurrentFSTools || s.fsUserActive[userID] >= maxConcurrentFSPerUser {
		return false
	}
	s.fsActive++
	s.fsUserActive[userID]++
	return true
}

func (s *Server) releaseFSTool(userID int64) {
	s.toolMu.Lock()
	if s.fsActive > 0 {
		s.fsActive--
	}
	if s.fsUserActive[userID] > 0 {
		s.fsUserActive[userID]--
		if s.fsUserActive[userID] == 0 {
			delete(s.fsUserActive, userID)
		}
	}
	s.toolMu.Unlock()
}

func (s *Server) acquireUserExec(userID int64) bool {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	if s.execActive == nil {
		s.execActive = make(map[int64]int)
	}
	if s.execActive[userID] >= maxConcurrentExecPerUser {
		return false
	}
	s.execActive[userID]++
	return true
}

func (s *Server) releaseUserExec(userID int64) {
	s.toolMu.Lock()
	if s.execActive[userID] > 0 {
		s.execActive[userID]--
		if s.execActive[userID] == 0 {
			delete(s.execActive, userID)
		}
	}
	s.toolMu.Unlock()
}

func auditSummary(req mcp.CallToolRequest) string {
	args := req.GetArguments()
	if len(args) == 0 {
		return ""
	}
	// Build a sanitized copy so audit truncation never mutates the real
	// arguments before the tool handler runs. Nested values are bounded too;
	// otherwise a large request could be copied in full just for auditing.
	budget := 64
	safe := sanitizeAuditMap(args, 0, &budget)
	b, err := json.Marshal(safe)
	if err != nil {
		return ""
	}
	if len(b) > 500 {
		return truncateUTF8(string(b), 500) + "..."
	}
	return string(b)
}

func sanitizeAuditMap(args map[string]any, depth int, budget *int) map[string]any {
	capacity := len(args)
	if capacity > *budget {
		capacity = *budget
	}
	if capacity < 0 {
		capacity = 0
	}
	safe := make(map[string]any, capacity)
	for k, v := range args {
		if *budget <= 0 {
			break
		}
		safe[k] = sanitizeAuditValue(k, v, depth, budget)
	}
	return safe
}

func sensitiveAuditKey(key string) bool {
	key = strings.ToLower(key)
	for _, word := range []string{
		"content", "old_string", "new_string", "command", "code", "password",
		"passwd", "token", "secret", "env", "header", "api_key", "apikey",
		"authorization", "cookie", "private_key", "access_key", "credential",
	} {
		if strings.Contains(key, word) {
			return true
		}
	}
	return false
}

func sanitizeAuditValue(key string, v any, depth int, budget *int) any {
	if *budget <= 0 {
		return "<truncated>"
	}
	*budget--
	if depth >= 4 {
		return "<depth-limit>"
	}
	if sensitiveAuditKey(key) {
		return "<redacted>"
	}
	switch value := v.(type) {
	case string:
		if len(value) > 120 {
			return truncateUTF8(value, 120) + "...(truncated)"
		}
		return value
	case map[string]any:
		return sanitizeAuditMap(value, depth+1, budget)
	case []any:
		limit := len(value)
		if limit > 16 {
			limit = 16
		}
		out := make([]any, 0, limit)
		for _, item := range value[:limit] {
			if *budget <= 0 {
				out = append(out, "<truncated>")
				break
			}
			out = append(out, sanitizeAuditValue(key, item, depth+1, budget))
		}
		if len(value) > limit {
			out = append(out, "<truncated>")
		}
		return out
	default:
		return v
	}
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
	return s[:cut]
}

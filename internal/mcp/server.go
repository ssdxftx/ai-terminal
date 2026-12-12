package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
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

	adminMu    sync.Mutex
	adminCache map[int64]adminCacheEntry
	touchMu    sync.Mutex
	touched    map[int64]time.Time

	rateMu     sync.Mutex
	callWindow map[int64]callWindowEntry

	toolMu       sync.Mutex
	fsActive     int
	fsUserActive map[int64]int
	execActive   map[int64]int
}

const (
	// maxMCPBodyBytes leaves room for JSON escaping around the 8 MiB tool
	// content limit while still bounding every transport.
	maxMCPBodyBytes          = 16 << 20
	maxConcurrentFSTools     = 8
	maxConcurrentFSPerUser   = 4
	maxConcurrentExecPerUser = 4
	maxToolCallsPerMinute    = 240
	maxBatchMessages         = 100
	maxAdminCacheEntries     = 4096
	maxTouchedEntries        = 10000
	maxRateWindows           = 4096
)

type adminCacheEntry struct {
	admin bool
	at    time.Time
}

type callWindowEntry struct {
	start time.Time
	count int
}

// New builds the MCP server and registers every tool.
func New(mgr *sandbox.Manager, store *db.Store, publicBaseURL string, trustedProxies *iputil.TrustedProxies) *Server {
	if trustedProxies == nil {
		trustedProxies = iputil.LoopbackTrustedProxies()
	}
	s := &Server{mgr: mgr, store: store, publicBaseURL: publicBaseURL, trustedProxies: trustedProxies}
	s.core = mcpgo.NewMCPServer(
		"ai-terminal",
		"1.0.0",
		mcpgo.WithToolCapabilities(false),
		mcpgo.WithRecovery(),
		mcpgo.WithInstructions("Terminal sandbox for AI. Commands run in an isolated sandbox; files live under /workspace."),
		mcpgo.WithToolFilter(s.toolFilter),
	)
	s.registerTools()
	s.http = mcpgo.NewStreamableHTTPServer(s.core,
		mcpgo.WithHTTPContextFunc(s.injectRequest),
		mcpgo.WithMaxRequestBodyBytes(maxMCPBodyBytes),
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
	var errs []error
	if s.http != nil {
		if err := s.http.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.sse != nil {
		if err := s.sse.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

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
		trusted = iputil.LoopbackTrustedProxies()
	}
	return trusted.ClientIP(r)
}

// Handler returns the compatibility dispatcher for the /mcp endpoint. It
// serves the Streamable HTTP transport and transparently falls back to the
// stateless JSON-RPC handler for legacy clients that skip the session
// handshake.
func (s *Server) Handler() http.Handler { return s.compatHandler() }

// StreamableHandler exposes the raw Streamable HTTP transport.
func (s *Server) StreamableHandler() http.Handler { return s.http }

// StatelessHandler exposes the sessionless JSON-RPC endpoint.
func (s *Server) StatelessHandler() http.Handler { return s.statelessHandler() }

// SSEHandler exposes the legacy HTTP+SSE event stream (2024-11-05 transport).
func (s *Server) SSEHandler() http.Handler { return s.sse.SSEHandler() }

// MessageHandler exposes the legacy SSE message endpoint. Query parameters
// such as session_id are normalized for clients that use a different spelling.
func (s *Server) MessageHandler() http.Handler { return normalizeLegacySession(s.sse.MessageHandler()) }

// toolFilter hides tools the current key is not allowed to use.
func (s *Server) toolFilter(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	key := KeyFromContext(ctx)
	if key == nil || !key.Enabled {
		return nil
	}
	admin := s.keyIsAdmin(key)
	out := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		bit, ok := perm.BitForTool(t.Name)
		if !ok {
			continue
		}
		if t.Name == "container_reset" && !admin {
			continue
		}
		if perm.Has(key.Permissions, bit) {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) keyIsAdmin(key *db.MCPKey) bool {
	if key == nil {
		return false
	}
	s.adminMu.Lock()
	if e, ok := s.adminCache[key.UserID]; ok && time.Since(e.at) < 30*time.Second {
		s.adminMu.Unlock()
		return e.admin
	}
	s.adminMu.Unlock()
	user, err := s.store.GetUserByID(key.UserID)
	admin := err == nil && user.Role == "admin"
	s.adminMu.Lock()
	if s.adminCache == nil || len(s.adminCache) >= maxAdminCacheEntries {
		s.adminCache = make(map[int64]adminCacheEntry)
	}
	s.adminCache[key.UserID] = adminCacheEntry{admin: admin, at: time.Now()}
	s.adminMu.Unlock()
	return admin
}

// keyIsAdminNow bypasses the short-lived cache for destructive operations.
func (s *Server) keyIsAdminNow(key *db.MCPKey) bool {
	if key == nil {
		return false
	}
	user, err := s.store.GetUserByID(key.UserID)
	return err == nil && user.Role == "admin"
}

func (s *Server) touchKey(id int64) {
	s.touchMu.Lock()
	if s.touched == nil || len(s.touched) >= maxTouchedEntries {
		s.touched = make(map[int64]time.Time)
	}
	now := time.Now()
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
		if !s.allowToolCall(key.ID) {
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
		_ = s.store.AddAudit(nil, &key.ID, "mcp."+name, auditSummary(req), ip)
		return fn(ctx, req)
	}
}

func (s *Server) allowToolCall(keyID int64) bool {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	now := time.Now()
	if s.callWindow == nil {
		s.callWindow = make(map[int64]callWindowEntry)
	}
	if _, exists := s.callWindow[keyID]; !exists && len(s.callWindow) >= maxRateWindows {
		// Remove only expired windows. Resetting the whole map would let a
		// burst of new key ids erase every existing rate-limit counter.
		for id, entry := range s.callWindow {
			if now.Sub(entry.start) >= time.Minute {
				delete(s.callWindow, id)
			}
		}
		for len(s.callWindow) >= maxRateWindows {
			oldestID := int64(0)
			var oldest time.Time
			for id, entry := range s.callWindow {
				if oldestID == 0 || entry.start.Before(oldest) {
					oldestID, oldest = id, entry.start
				}
			}
			if oldestID == 0 {
				break
			}
			delete(s.callWindow, oldestID)
		}
	}
	e := s.callWindow[keyID]
	if e.start.IsZero() || now.Sub(e.start) >= time.Minute {
		e = callWindowEntry{start: now}
	}
	if e.count >= maxToolCallsPerMinute {
		return false
	}
	e.count++
	s.callWindow[keyID] = e
	return true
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
	// arguments before the tool handler runs.
	safe := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok && len(s) > 120 {
			switch k {
			case "content", "old_string", "new_string", "command", "code":
				safe[k] = truncateUTF8(s, 120) + "...(truncated)"
				continue
			}
		}
		safe[k] = v
	}
	b, err := json.Marshal(safe)
	if err != nil {
		return ""
	}
	if len(b) > 500 {
		return truncateUTF8(string(b), 500) + "..."
	}
	return string(b)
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

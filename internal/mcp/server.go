package mcp

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpgo "github.com/mark3labs/mcp-go/server"

	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/perm"
	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

type keyCtxKey struct{}
type hostCtxKey struct{}
type schemeCtxKey struct{}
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
	core          *mcpgo.MCPServer
	http          *mcpgo.StreamableHTTPServer
	sse           *mcpgo.SSEServer
	mgr           *sandbox.Manager
	store         *db.Store
	publicBaseURL string
}

// New builds the MCP server and registers every tool.
func New(mgr *sandbox.Manager, store *db.Store, publicBaseURL string) *Server {
	s := &Server{mgr: mgr, store: store, publicBaseURL: publicBaseURL}
	s.core = mcpgo.NewMCPServer(
		"ai-terminal",
		"1.0.0",
		mcpgo.WithToolCapabilities(false),
		mcpgo.WithRecovery(),
		mcpgo.WithInstructions("Terminal sandbox for AI. Commands run inside an isolated Docker container; files live under /workspace."),
		mcpgo.WithToolFilter(s.toolFilter),
	)
	s.registerTools()
	s.http = mcpgo.NewStreamableHTTPServer(s.core,
		mcpgo.WithHTTPContextFunc(s.injectRequest),
		// The endpoint is authenticated with a bearer key, so DNS-rebinding
		// protection (which rejects proxied Host headers on loopback) would
		// only break legitimate reverse-proxy deployments.
		mcpgo.WithDisableLocalhostProtection(true),
	)

	sseOpts := []mcpgo.SSEOption{
		mcpgo.WithSSEContextFunc(s.injectRequest),
		mcpgo.WithSSEDisableLocalhostProtection(true),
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

// injectRequest copies the authenticated key plus host/scheme information from
// the HTTP request into the context used by tool handlers.
func (s *Server) injectRequest(ctx context.Context, r *http.Request) context.Context {
	ctx = WithKey(ctx, KeyFromContext(r.Context()))
	host := r.Host
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if trustedPeer(r.RemoteAddr) {
		if xf := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xf != "" {
			host = xf
		}
		if xp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xp == "http" || xp == "https" {
			scheme = xp
		}
	}
	ctx = context.WithValue(ctx, hostCtxKey{}, host)
	ctx = context.WithValue(ctx, schemeCtxKey{}, scheme)
	ctx = context.WithValue(ctx, ipCtxKey{}, requestIP(r))
	return ctx
}

func trustedPeer(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

func requestIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if trustedPeer(r.RemoteAddr) {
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
	user, err := s.store.GetUserByID(key.UserID)
	return err == nil && user.Role == "admin"
}

func (s *Server) jobAccess(ctx context.Context) sandbox.JobAccess {
	key := KeyFromContext(ctx)
	if key == nil {
		return sandbox.JobAccess{}
	}
	keyID := key.ID
	return sandbox.JobAccess{UserID: key.UserID, KeyID: &keyID, Admin: s.keyIsAdmin(key)}
}

func (s *Server) wrap(name string, fn mcpgo.ToolHandlerFunc) mcpgo.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		key := KeyFromContext(ctx)
		if key == nil {
			return mcp.NewToolResultError("missing or invalid API key"), nil
		}
		_ = s.store.TouchKeyUsed(key.ID)
		ip, _ := ctx.Value(ipCtxKey{}).(string)
		_ = s.store.AddAudit(nil, &key.ID, "mcp."+name, auditSummary(req), ip)
		return fn(ctx, req)
	}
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
			case "content", "old_string", "new_string":
				safe[k] = s[:120] + "...(truncated)"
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
		return string(b[:500]) + "..."
	}
	return string(b)
}

package httpapi

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
)

const csrfCookie = "at_csrf"

func isMutating(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// csrf implements the double-submit cookie pattern for panel API mutations.
// The cookie is readable by the panel JavaScript, while cross-site attackers
// cannot read it and therefore cannot set the matching header.
func (s *Server) csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if c, err := r.Cookie(csrfCookie); err == nil {
			token = c.Value
		}
		if token == "" && r.URL.Path != "/api/csrf" {
			generated, err := auth.RandomID(16)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "random generation failed")
				return
			}
			token = generated
			s.setCSRFCookie(w, token)
		}
		if isMutating(r.Method) && strings.HasPrefix(r.URL.Path, "/api/") {
			header := r.Header.Get("X-CSRF-Token")
			if header == "" || !auth.ConstantTimeEqual(header, token) {
				writeErr(w, http.StatusForbidden, "invalid csrf token")
				return
			}
			// SameSite+Lax and the double-submit cookie are the primary
			// defense. Reject an Origin from another host as defense in depth
			// when the browser provides one.
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || u.User != nil || !s.originAllowed(r, u) {
					writeErr(w, http.StatusForbidden, "cross-origin request rejected")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijacking not supported")
	}
	return h.Hijack()
}

func logPath(p string) string {
	if strings.HasPrefix(p, "/preview-site/") {
		return "/preview-site/<redacted>"
	}
	return p
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		slog.Info("http request",
			"method", r.Method,
			"path", logPath(r.URL.Path),
			"status", status,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"ip", s.clientIP(r),
		)
	})
}

func (s *Server) publicBaseURL() *url.URL {
	if s == nil || s.cfg == nil || s.cfg.PublicBaseURL == "" {
		return nil
	}
	if s.publicBase != nil {
		return s.publicBase
	}
	parsed, _ := url.Parse(s.cfg.PublicBaseURL)
	return parsed
}

// originAllowed accepts the request Host, the configured public origin, and
// the first X-Forwarded-Host value when the immediate peer is a trusted
// proxy. Comparing only r.Host breaks deployments where nginx rewrites Host.
func (s *Server) originAllowed(r *http.Request, u *url.URL) bool {
	if u == nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	public := s.publicBaseURL()
	if strings.EqualFold(u.Host, r.Host) {
		if r.TLS != nil {
			return strings.EqualFold(u.Scheme, "https")
		}
		if public != nil && strings.EqualFold(public.Host, r.Host) && public.Scheme != "" {
			return strings.EqualFold(u.Scheme, public.Scheme)
		}
		return true
	}
	if public != nil && public.Host != "" && strings.EqualFold(u.Host, public.Host) {
		return public.Scheme == "" || strings.EqualFold(u.Scheme, public.Scheme)
	}
	if s.cfg.TrustedProxies != nil && s.cfg.TrustedProxies.Trusts(r.RemoteAddr) {
		forwarded := r.Header.Get("X-Forwarded-Host")
		if i := strings.IndexByte(forwarded, ','); i >= 0 {
			forwarded = forwarded[:i]
		}
		if strings.TrimSpace(forwarded) != "" && strings.EqualFold(u.Host, strings.TrimSpace(forwarded)) {
			proto := r.Header.Get("X-Forwarded-Proto")
			if proto == "" || strings.EqualFold(u.Scheme, strings.TrimSpace(proto)) {
				return true
			}
		}
	}
	return false
}

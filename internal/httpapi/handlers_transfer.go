package httpapi

import (
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

const (
	maxUploadBytes      = 200 << 20
	transferIdleTimeout = 5 * time.Minute
)

// idleResponseWriter extends the write deadline every time progress is made, so
// a slow but active transfer is not cut off by a fixed absolute deadline.
const transferDeadlineRefresh = time.Second

func refreshTransferDeadline(rc *http.ResponseController, timeout time.Duration, last *time.Time, write bool) {
	now := time.Now()
	if !last.IsZero() && now.Sub(*last) < transferDeadlineRefresh {
		return
	}
	*last = now
	if write {
		_ = rc.SetWriteDeadline(now.Add(timeout))
	} else {
		_ = rc.SetReadDeadline(now.Add(timeout))
	}
}

type idleResponseWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
	last    time.Time
}

func (i *idleResponseWriter) Write(p []byte) (int, error) {
	refreshTransferDeadline(i.rc, i.timeout, &i.last, true)
	return i.ResponseWriter.Write(p)
}

func (i *idleResponseWriter) Flush() {
	refreshTransferDeadline(i.rc, i.timeout, &i.last, true)
	if f, ok := i.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (i *idleResponseWriter) Unwrap() http.ResponseWriter { return i.ResponseWriter }

type idleReadSeeker struct {
	rs      io.ReadSeeker
	rc      *http.ResponseController
	timeout time.Duration
	last    time.Time
}

func (i *idleReadSeeker) Read(p []byte) (int, error) {
	refreshTransferDeadline(i.rc, i.timeout, &i.last, false)
	return i.rs.Read(p)
}

func (i *idleReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return i.rs.Seek(offset, whence)
}

type idleReader struct {
	r       io.Reader
	rc      *http.ResponseController
	timeout time.Duration
	last    time.Time
}

func (i *idleReader) Read(p []byte) (int, error) {
	refreshTransferDeadline(i.rc, i.timeout, &i.last, false)
	return i.r.Read(p)
}

func contentDisposition(kind, name string) string {
	if v := mime.FormatMediaType(kind, map[string]string{"filename": name}); v != "" {
		return v
	}
	return kind
}

func (s *Server) handleTransferDownload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	if err := s.mgr.VerifyTransfer("down", rel, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	file, fi, err := s.openDownload(rel)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeErr(w, http.StatusNotFound, "file not found")
			return
		}
		writeErr(w, http.StatusBadRequest, "file is unavailable")
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", fi.Name()))
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	setNoStore(w)
	if r.Method == http.MethodHead {
		return
	}
	rc := http.NewResponseController(w)
	_, _ = io.Copy(&idleResponseWriter{ResponseWriter: w, rc: rc, timeout: transferIdleTimeout}, file)
}

func (s *Server) handleTransferArchive(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	if err := s.mgr.VerifyTransfer("archive", name, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	file, fi, err := s.mgr.OpenTransfer(name)
	if err != nil {
		if errors.Is(err, sandbox.ErrNotExist) {
			writeErr(w, http.StatusNotFound, "archive not found")
			return
		}
		writeErr(w, http.StatusBadRequest, "archive is unavailable")
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", fi.Name()))
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	setNoStore(w)
	if r.Method == http.MethodHead {
		return
	}
	rc := http.NewResponseController(w)
	_, _ = io.Copy(&idleResponseWriter{ResponseWriter: w, rc: rc, timeout: transferIdleTimeout}, file)
}

func (s *Server) acquireUpload(ip string) bool {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	if s.uploadPerIP == nil {
		s.uploadPerIP = make(map[string]int)
	}
	if len(s.uploadPerIP) > 10000 {
		for key, n := range s.uploadPerIP {
			if n == 0 {
				delete(s.uploadPerIP, key)
			}
		}
		if len(s.uploadPerIP) > 10000 {
			return false
		}
	}
	if s.uploadPerIP[ip] >= 2 {
		return false
	}
	select {
	case s.uploadSem <- struct{}{}:
		s.uploadPerIP[ip]++
		return true
	default:
		return false
	}
}

func (s *Server) releaseUpload(ip string) {
	<-s.uploadSem
	s.uploadMu.Lock()
	if s.uploadPerIP[ip] > 1 {
		s.uploadPerIP[ip]--
	} else {
		delete(s.uploadPerIP, ip)
	}
	s.uploadMu.Unlock()
}

func (s *Server) handleTransferUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	action := "up"
	if q.Get("mode") == "new" {
		action = "upnew"
	}
	if err := s.mgr.VerifyTransfer(action, rel, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	ip := s.clientIP(r)
	if !s.acquireUpload(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many concurrent uploads")
		return
	}
	defer s.releaseUpload(ip)
	defer r.Body.Close()
	rc := http.NewResponseController(w)
	src := &idleReader{
		r:       http.MaxBytesReader(w, r.Body, maxUploadBytes),
		rc:      rc,
		timeout: transferIdleTimeout,
	}
	var written int64
	if action == "upnew" {
		written, err = s.mgr.WriteFileFromExclusiveContext(r.Context(), rel, src, maxUploadBytes)
	} else {
		written, err = s.mgr.WriteFileFromContext(r.Context(), rel, src, maxUploadBytes)
	}
	_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || errors.Is(err, sandbox.ErrQuotaExceeded) || errors.Is(err, sandbox.ErrFileTooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, "upload too large")
			return
		}
		if errors.Is(err, sandbox.ErrAlreadyExists) {
			writeErr(w, http.StatusConflict, "file already exists")
			return
		}
		writeErr(w, http.StatusBadRequest, "upload failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bytes": written, "path": rel})
}

func previewContentType(name string) (string, bool) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8", true
	case ".css":
		return "text/css; charset=utf-8", true
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8", true
	case ".json":
		return "application/json; charset=utf-8", true
	case ".svg":
		return "image/svg+xml", false
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	case ".ico":
		return "image/x-icon", true
	case ".pdf":
		return "application/pdf", true
	case ".txt", ".md", ".log", ".csv":
		return "text/plain; charset=utf-8", true
	}
	return "application/octet-stream", false
}

func setNoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

func setPreviewHeaders(w http.ResponseWriter, name, ctype string, inline, strict bool) {
	setPreviewHeadersForOrigin(w, name, ctype, inline, strict, "")
}

func previewRequestOrigins(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if !validOriginHost(host) {
		return ""
	}
	return "http://" + host + " https://" + host
}

func validOriginHost(host string) bool {
	if host == "" || strings.ContainsAny(host, " \t\r\n;,\"'()/?#@\\*") {
		return false
	}
	if strings.Contains(host, "://") {
		return false
	}
	if strings.HasPrefix(host, "[") {
		end := strings.LastIndex(host, "]")
		if end <= 1 {
			return false
		}
		ipText := host[1:end]
		if net.ParseIP(ipText) == nil || !strings.Contains(ipText, ":") {
			return false
		}
		rest := host[end+1:]
		if rest == "" {
			return true
		}
		return strings.HasPrefix(rest, ":") && validHostPort(rest[1:])
	}
	if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ".") {
		return true
	}
	name := host
	if strings.Contains(host, ":") {
		h, port, err := net.SplitHostPort(host)
		if err != nil || !validHostPort(port) {
			return false
		}
		name = h
		if ip := net.ParseIP(name); ip != nil && strings.Contains(name, ".") {
			return true
		}
	}
	if len(name) == 0 || len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
				return false
			}
		}
	}
	return true
}

func validHostPort(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n <= 65535
}

// previewRequestOriginsForRequest resolves the browser-visible origin using
// the same precedence as Origin checks: configured public URL, trusted proxy
// forwarded host, then the request Host.
func (s *Server) previewRequestOriginsForRequest(r *http.Request) string {
	if base := s.publicBaseURL(); base != nil && base.Host != "" && validOriginHost(base.Host) &&
		(base.Scheme == "http" || base.Scheme == "https") &&
		base.User == nil && base.RawQuery == "" && base.Fragment == "" {
		return base.Scheme + "://" + base.Host
	}
	if s != nil && s.cfg != nil && s.cfg.TrustedProxies != nil && s.cfg.TrustedProxies.Trusts(r.RemoteAddr) {
		host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
		if i := strings.IndexByte(host, ','); i >= 0 {
			host = strings.TrimSpace(host[:i])
		}
		proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")))
		if i := strings.IndexByte(proto, ','); i >= 0 {
			proto = strings.TrimSpace(proto[:i])
		}
		if validOriginHost(host) && (proto == "http" || proto == "https") {
			return proto + "://" + host
		}
	}
	return previewRequestOrigins(r)
}

func setPreviewHeadersForOrigin(w http.ResponseWriter, name, ctype string, inline, strict bool, allowedOrigin string) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	kind := "attachment"
	if inline {
		kind = "inline"
	}
	w.Header().Set("Content-Disposition", contentDisposition(kind, name))
	switch ctype {
	case "text/html; charset=utf-8":
		if strict {
			// Single-file previews have no legitimate reason to contact other
			// origins. Block fetch, forms and frames so a malicious HTML file
			// cannot probe the viewer's network.
			w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; img-src data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'none'; form-action 'none'; frame-src 'none'; base-uri 'none'")
		} else {
			// Static site previews need their own relative assets, but still
			// must not exfiltrate data to arbitrary origins. A sandboxed
			// document has an opaque origin, where 'self' does not match the
			// preview URL, so include the explicit request origin as well.
			sources := "'self'"
			if allowedOrigin != "" {
				sources += " " + allowedOrigin
			}
			csp := "sandbox allow-scripts allow-forms; " +
				"default-src " + sources + " data: blob:; " +
				"img-src " + sources + " data: blob:; " +
				"style-src " + sources + " 'unsafe-inline'; " +
				"script-src " + sources + " 'unsafe-inline'; " +
				"connect-src " + sources + "; " +
				"form-action " + sources + "; " +
				"frame-src " + sources + "; base-uri 'none'"
			w.Header().Set("Content-Security-Policy", csp)
		}
	case "image/svg+xml":
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
	}
}

func (s *Server) handleTransferPreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	if err := s.mgr.VerifyTransfer("view", rel, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	f, info, err := s.mgr.Open(rel)
	if err != nil {
		if errors.Is(err, errNotFound) || errors.Is(err, sandbox.ErrNotExist) {
			writeErr(w, http.StatusNotFound, "file not found")
			return
		}
		writeErr(w, http.StatusBadRequest, "file is unavailable")
		return
	}
	defer f.Close()
	ctype, inline := previewContentType(info.Name())
	setPreviewHeaders(w, info.Name(), ctype, inline, true)
	rc := http.NewResponseController(w)
	http.ServeContent(
		&idleResponseWriter{ResponseWriter: w, rc: rc, timeout: transferIdleTimeout},
		r, info.Name(), info.ModTime(),
		&idleReadSeeker{rs: f, rc: rc, timeout: transferIdleTimeout},
	)
}

func (s *Server) handlePreviewSiteRedirect(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if _, _, err := s.mgr.VerifySite(token); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired preview")
		return
	}
	http.Redirect(w, r, "/preview-site/"+token+"/", http.StatusFound)
}

func (s *Server) handlePreviewSite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	rel, _, err := s.mgr.VerifySite(token)
	if err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired preview")
		return
	}
	rest := r.PathValue("rest")
	clean := strings.TrimPrefix(path.Clean("/"+rest), "/")
	if clean == "" || strings.HasSuffix(rest, "/") {
		clean = path.Join(clean, "index.html")
	}
	f, fi, isDir, err := s.mgr.OpenPreviewPath(rel, clean)
	if err == nil && isDir {
		if rest != "" && !strings.HasSuffix(r.URL.Path, "/") {
			target := (&url.URL{Path: r.URL.Path + "/", RawQuery: r.URL.RawQuery}).RequestURI()
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		clean = path.Join(clean, "index.html")
		f, fi, _, err = s.mgr.OpenPreviewPath(rel, clean)
	}
	if err != nil {
		if errors.Is(err, sandbox.ErrNotExist) || errors.Is(err, sandbox.ErrNotRegular) {
			writeErr(w, http.StatusNotFound, "file not found")
			return
		}
		writeErr(w, http.StatusBadRequest, "file is unavailable")
		return
	}
	defer f.Close()
	ctype, inline := previewContentType(clean)
	setPreviewHeadersForOrigin(w, fi.Name(), ctype, inline, false, s.previewRequestOriginsForRequest(r))
	rc := http.NewResponseController(w)
	http.ServeContent(
		&idleResponseWriter{ResponseWriter: w, rc: rc, timeout: transferIdleTimeout},
		r, fi.Name(), fi.ModTime(),
		&idleReadSeeker{rs: f, rc: rc, timeout: transferIdleTimeout},
	)
}

var errNotFound = errors.New("not found")

func (s *Server) openDownload(rel string) (*os.File, os.FileInfo, error) {
	// Archive downloads have their own endpoint and "archive" signature. The
	// download endpoint only serves regular workspace paths.
	f, info, err := s.mgr.Open(rel)
	if err != nil {
		if errors.Is(err, sandbox.ErrNotExist) {
			return nil, nil, errNotFound
		}
		return nil, nil, err
	}
	return f, info, nil
}

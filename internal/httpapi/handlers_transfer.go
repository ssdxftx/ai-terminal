package httpapi

import (
	"errors"
	"io"
	"mime"
	"net/http"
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
type idleResponseWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func (i *idleResponseWriter) Write(p []byte) (int, error) {
	_ = i.rc.SetWriteDeadline(time.Now().Add(i.timeout))
	return i.ResponseWriter.Write(p)
}

func (i *idleResponseWriter) Flush() {
	_ = i.rc.SetWriteDeadline(time.Now().Add(i.timeout))
	if f, ok := i.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (i *idleResponseWriter) Unwrap() http.ResponseWriter { return i.ResponseWriter }

type idleReadSeeker struct {
	rs      io.ReadSeeker
	rc      *http.ResponseController
	timeout time.Duration
}

func (i *idleReadSeeker) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(i.timeout))
	return i.rs.Read(p)
}

func (i *idleReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return i.rs.Seek(offset, whence)
}

type idleReader struct {
	r       io.Reader
	rc      *http.ResponseController
	timeout time.Duration
}

func (i *idleReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(i.timeout))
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
		written, err = s.mgr.WriteFileFromExclusive(rel, src, maxUploadBytes)
	} else {
		written, err = s.mgr.WriteFileFrom(rel, src, maxUploadBytes)
	}
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(err.Error(), "exceeds") {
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

func setPreviewHeaders(w http.ResponseWriter, name, ctype string, inline bool) {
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
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-modals allow-popups")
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
	setPreviewHeaders(w, info.Name(), ctype, inline)
	rc := http.NewResponseController(w)
	http.ServeContent(
		&idleResponseWriter{ResponseWriter: w, rc: rc, timeout: transferIdleTimeout},
		r, info.Name(), info.ModTime(),
		&idleReadSeeker{rs: f, rc: rc, timeout: transferIdleTimeout},
	)
}

func (s *Server) handlePreviewSiteRedirect(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	http.Redirect(w, r, "/preview-site/"+token+"/", http.StatusFound)
}

func (s *Server) handlePreviewSite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	rel, _, err := s.mgr.VerifySite(token)
	if err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired preview")
		return
	}
	root, err := s.mgr.OpenDirRoot(rel)
	if err != nil {
		writeErr(w, http.StatusNotFound, "preview directory not found")
		return
	}
	defer root.Close()

	rest := r.PathValue("rest")
	clean := strings.TrimPrefix(path.Clean("/"+rest), "/")
	if clean == "" || strings.HasSuffix(rest, "/") {
		clean = path.Join(clean, "index.html")
	}
	info, err := root.Lstat(clean)
	if err == nil && info.IsDir() {
		clean = path.Join(clean, "index.html")
	}
	f, fi, err := sandbox.OpenRegularFile(root, clean)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	defer f.Close()
	ctype, inline := previewContentType(clean)
	setPreviewHeaders(w, fi.Name(), ctype, inline)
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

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

	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

const maxUploadBytes = 200 << 20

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
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", fi.Name()))
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	_, _ = io.Copy(w, file)
}

func (s *Server) handleTransferUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	if err := s.mgr.VerifyTransfer("up", rel, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	select {
	case s.uploadSem <- struct{}{}:
		defer func() { <-s.uploadSem }()
	default:
		writeErr(w, http.StatusTooManyRequests, "too many concurrent uploads")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	written, err := s.mgr.WriteFileFrom(rel, r.Body, maxUploadBytes)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(err.Error(), "exceeds") {
			writeErr(w, http.StatusRequestEntityTooLarge, "upload too large")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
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
		if errors.Is(err, errNotFound) {
			writeErr(w, http.StatusNotFound, "file not found")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	defer f.Close()
	ctype, inline := previewContentType(info.Name())
	setPreviewHeaders(w, info.Name(), ctype, inline)
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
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
	info, err := root.Stat(clean)
	if err == nil && info.IsDir() {
		clean = path.Join(clean, "index.html")
		info, err = root.Stat(clean)
	}
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	f, err := root.Open(clean)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	ctype, inline := previewContentType(clean)
	setPreviewHeaders(w, fi.Name(), ctype, inline)
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

var errNotFound = errors.New("not found")

func (s *Server) openDownload(rel string) (*os.File, os.FileInfo, error) {
	if name := strings.TrimPrefix(rel, "@transfers/"); name != rel {
		f, info, err := s.mgr.OpenTransfer(name)
		if err != nil {
			if errors.Is(err, sandbox.ErrNotExist) {
				return nil, nil, errNotFound
			}
			return nil, nil, err
		}
		return f, info, nil
	}
	f, info, err := s.mgr.Open(rel)
	if err != nil {
		if errors.Is(err, sandbox.ErrNotExist) {
			return nil, nil, errNotFound
		}
		return nil, nil, err
	}
	return f, info, nil
}

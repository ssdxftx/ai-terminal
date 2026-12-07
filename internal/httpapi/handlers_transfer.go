package httpapi

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maxUploadBytes = 200 << 20

func (s *Server) handleTransferDownload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	if err := s.mgr.VerifyTransfer("down", path, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	abs, err := s.mgr.Resolve(path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open failed")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filepath.Base(abs)+"\"")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	_, _ = io.Copy(w, f)
}

func (s *Server) handleTransferUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	if err := s.mgr.VerifyTransfer("up", path, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "upload too large or unreadable")
		return
	}
	if err := s.mgr.WriteFile(path, string(data)); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bytes": len(data), "path": path})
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
		return "image/svg+xml", true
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

func (s *Server) handleTransferPreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	if err := s.mgr.VerifyTransfer("view", path, exp, q.Get("sig")); err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired signature")
		return
	}
	abs, err := s.mgr.Resolve(path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open failed")
		return
	}
	defer f.Close()
	ctype, inline := previewContentType(abs)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", disposition+"; filename=\""+filepath.Base(abs)+"\"")
	if ctype == "text/html; charset=utf-8" {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-modals allow-popups")
	}
	http.ServeContent(w, r, filepath.Base(abs), info.ModTime(), f)
}

func withinPath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func (s *Server) handlePreviewSiteRedirect(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	http.Redirect(w, r, "/preview-site/"+token+"/", http.StatusMovedPermanently)
}

func (s *Server) handlePreviewSite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	rel, _, err := s.mgr.VerifySite(token)
	if err != nil {
		writeErr(w, http.StatusForbidden, "invalid or expired preview")
		return
	}
	root, err := s.mgr.Resolve(rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		writeErr(w, http.StatusNotFound, "preview directory not found")
		return
	}
	rest := r.PathValue("rest")
	clean := filepath.Clean("/" + rest)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || strings.HasSuffix(rest, "/") || clean == "." {
		clean = filepath.Join(clean, "index.html")
	}
	full := filepath.Join(root, clean)
	if !withinPath(root, full) {
		writeErr(w, http.StatusBadRequest, "invalid path")
		return
	}
	if resolved, err := filepath.EvalSymlinks(full); err == nil {
		if !withinPath(root, resolved) {
			writeErr(w, http.StatusForbidden, "invalid path")
			return
		}
		full = resolved
	}
	st, err := os.Stat(full)
	if err == nil && st.IsDir() {
		full = filepath.Join(full, "index.html")
		st, err = os.Stat(full)
	}
	if err != nil || st.IsDir() {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open failed")
		return
	}
	defer f.Close()
	ctype, inline := previewContentType(full)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", disposition+"; filename=\""+filepath.Base(full)+"\"")
	if ctype == "text/html; charset=utf-8" {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-modals allow-popups")
	}
	http.ServeContent(w, r, filepath.Base(full), st.ModTime(), f)
}

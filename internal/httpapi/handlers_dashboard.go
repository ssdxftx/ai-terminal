package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := userFrom(r)
	access := sandbox.JobAccess{UserID: user.ID, Admin: user.Role == "admin"}
	st := s.mgr.Status(ctx)
	if user.Role != "admin" {
		st.Workspace = ""
		st.ContainerID = ""
		st.DockerError = ""
	}
	jobs, _ := s.mgr.ListJobsFor(ctx, access, 10)
	keys, _ := s.store.ListKeysByUser(user.ID)

	writeJSON(w, http.StatusOK, map[string]any{
		"sandbox":      st,
		"jobs":         jobs,
		"key_count":    len(keys),
		"image_exists": s.mgr.ImageExists(ctx),
		"limits": map[string]any{
			"memory":       s.cfg.SandboxMemory,
			"cpus":         s.cfg.SandboxCPUs,
			"pids":         s.cfg.SandboxPidsLimit,
			"exec_timeout": s.cfg.ExecTimeout.String(),
			"output_limit": s.cfg.OutputLimit,
			"idle_timeout": s.cfg.SandboxIdleTimeout.String(),
		},
	})
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var body struct {
		Wipe bool `json:"wipe"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	// Run the operation to completion even if the client disconnects; the
	// write deadline for this endpoint is extended in setResponseDeadlines.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 9*time.Minute)
	defer cancel()
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	unlock := s.mgr.LockAdminOps()
	defer unlock()
	err := s.mgr.Reset(opCtx, body.Wipe)
	if err != nil {
		slog.Warn("sandbox reset failed", "err", err)
		writeErr(w, http.StatusBadGateway, "sandbox reset failed")
		return
	}
	detail := "wipe=false"
	if body.Wipe {
		detail = "wipe=true"
	}
	_ = s.store.AddAudit(&user.ID, nil, "sandbox_reset", detail, s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"sandbox": s.mgr.Status(r.Context())})
}

func (s *Server) handleNetwork(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var body struct {
		Mode string `json:"mode"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	mode := strings.TrimSpace(body.Mode)
	if mode != "bridge" && mode != "none" {
		writeErr(w, http.StatusBadRequest, "mode must be bridge or none")
		return
	}
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 9*time.Minute)
	defer cancel()
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	unlock := s.mgr.LockAdminOps()
	defer unlock()
	err := s.mgr.SetNetwork(opCtx, mode)
	if err != nil {
		slog.Warn("sandbox network change failed", "err", err)
		writeErr(w, http.StatusBadGateway, "network change failed")
		return
	}
	_ = s.store.AddAudit(&user.ID, nil, "sandbox_network", mode, s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"sandbox": s.mgr.Status(r.Context())})
}

func (s *Server) handleJobsCleanup(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var (
		removed int
		err     error
	)
	if user.Role == "admin" {
		removed, err = s.mgr.CleanupJobs(7 * 24 * time.Hour)
	} else {
		// Match the button text and confirmation: keep recent history and
		// remove only the caller's jobs older than seven days.
		removed, err = s.mgr.CleanupJobsForUser(user.ID, 7*24*time.Hour)
	}
	if err != nil {
		slog.Warn("jobs cleanup failed", "err", err)
		writeErr(w, http.StatusInternalServerError, "cleanup failed")
		return
	}
	_ = s.store.AddAudit(&user.ID, nil, "jobs_cleanup", fmt.Sprintf("removed=%d", removed), s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	access := sandbox.JobAccess{UserID: user.ID, Admin: user.Role == "admin"}
	jobs, err := s.mgr.ListJobsFor(r.Context(), access, 50)
	if err != nil {
		slog.Warn("jobs cleanup failed", "err", err)
		writeErr(w, http.StatusInternalServerError, "cleanup failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/db"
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
	jobs, err := s.mgr.ListJobsFor(ctx, access, 10)
	if err != nil {
		slog.Warn("dashboard jobs query failed", "err", err, "user_id", user.ID)
		writeErr(w, http.StatusInternalServerError, "dashboard unavailable")
		return
	}
	keyCount, err := s.store.CountKeysByUser(user.ID)
	if err != nil {
		slog.Warn("dashboard keys query failed", "err", err, "user_id", user.ID)
		writeErr(w, http.StatusInternalServerError, "dashboard unavailable")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"sandbox":      st,
		"jobs":         jobs,
		"key_count":    keyCount,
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
	// Run the operation to completion even if the client disconnects, but tie
	// it to the server lifecycle so shutdown can cancel it.
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	unlock := s.mgr.LockAdminOps()
	defer unlock()
	opCtx, cancel := context.WithTimeout(s.operationContext(), 9*time.Minute)
	defer cancel()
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
	s.addAudit(&user.ID, nil, "sandbox_reset", detail, s.clientIP(r))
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
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	unlock := s.mgr.LockAdminOps()
	defer unlock()
	opCtx, cancel := context.WithTimeout(s.operationContext(), 9*time.Minute)
	defer cancel()
	err := s.mgr.SetNetwork(opCtx, mode)
	if err != nil {
		slog.Warn("sandbox network change failed", "err", err)
		writeErr(w, http.StatusBadGateway, "network change failed")
		return
	}
	s.addAudit(&user.ID, nil, "sandbox_network", mode, s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"sandbox": s.mgr.Status(r.Context())})
}

func (s *Server) handleJobsCleanup(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var (
		removed int
		err     error
	)
	cleanupCtx, cancel := context.WithTimeout(s.operationContext(), 9*time.Minute)
	defer cancel()
	if user.Role == "admin" {
		removed, err = s.mgr.CleanupJobs(cleanupCtx, 7*24*time.Hour)
	} else {
		// Match the button text and confirmation: keep recent history and
		// remove only the caller's jobs older than seven days.
		removed, err = s.mgr.CleanupJobsForUser(cleanupCtx, user.ID, 7*24*time.Hour)
	}
	if err != nil {
		slog.Warn("jobs cleanup failed", "err", err, "removed", removed)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "cleanup failed", "removed": removed})
		return
	}
	s.addAudit(&user.ID, nil, "jobs_cleanup", fmt.Sprintf("removed=%d", removed), s.clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	access := sandbox.JobAccess{UserID: user.ID, Admin: user.Role == "admin"}
	includeOutput := r.URL.Query().Get("include_output") != "0"
	var (
		jobs []*sandbox.JobView
		err  error
	)
	if includeOutput {
		jobs, err = s.mgr.ListJobsFor(r.Context(), access, 50)
	} else {
		jobs, err = s.mgr.ListJobsForSummary(r.Context(), access, 50)
	}
	if err != nil {
		slog.Warn("list jobs failed", "err", err, "user_id", user.ID)
		writeErr(w, http.StatusInternalServerError, "failed to list jobs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	access := sandbox.JobAccess{UserID: user.ID, Admin: user.Role == "admin"}
	job, err := s.mgr.JobStatusFor(r.Context(), r.PathValue("id"), access)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "job not found")
			return
		}
		slog.Warn("job detail query failed", "err", err, "job_id", r.PathValue("id"))
		writeErr(w, http.StatusInternalServerError, "job is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

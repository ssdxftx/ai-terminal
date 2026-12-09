package httpapi

import (
	"context"
	"fmt"
	"net/http"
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
	if err := s.mgr.Reset(opCtx, body.Wipe); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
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
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 9*time.Minute)
	defer cancel()
	s.settingsMu.Lock()
	err := s.mgr.SetNetwork(opCtx, body.Mode)
	s.settingsMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = s.store.AddAudit(&user.ID, nil, "sandbox_network", body.Mode, s.clientIP(r))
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
		removed, err = s.mgr.CleanupJobsForUser(user.ID, 7*24*time.Hour)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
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
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

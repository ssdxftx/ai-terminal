package mcp

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

func (s *Server) registerTools() {
	s.core.AddTool(mcp.NewTool("exec",
		mcp.WithDescription("Execute a shell command inside the sandbox and wait for it to finish. Commands run in /workspace. Pass session_id to keep cd, exports and variables between calls."),
		mcp.WithString("command", mcp.Required(), mcp.Description("Shell command to run.")),
		mcp.WithString("session_id", mcp.Description("Optional persistent session id (letters, digits, _ and -, max 64). Reuse it to keep shell state.")),
		mcp.WithNumber("timeout_seconds", mcp.Description("Optional timeout in seconds. Defaults to the server limit.")),
	), s.wrap("exec", s.handleExec))

	s.core.AddTool(mcp.NewTool("run_code",
		mcp.WithDescription("Run a short Python, Node.js or shell program inside the sandbox and return its output. The code is written to /workspace/.tmp for the run."),
		mcp.WithString("language", mcp.Required(), mcp.Description("python, node or sh.")),
		mcp.WithString("code", mcp.Required(), mcp.Description("Program source code.")),
		mcp.WithNumber("timeout_seconds", mcp.Description("Optional timeout in seconds.")),
	), s.wrap("run_code", s.handleRunCode))

	s.core.AddTool(mcp.NewTool("session_close",
		mcp.WithDescription("Close a persistent exec session and release its shell."),
		mcp.WithString("session_id", mcp.Required(), mcp.Description("Session id to close.")),
	), s.wrap("session_close", s.handleSessionClose))

	s.core.AddTool(mcp.NewTool("exec_background",
		mcp.WithDescription("Start a long-running shell command in the background. Returns a job id."),
		mcp.WithString("command", mcp.Required(), mcp.Description("Shell command to run in the background.")),
	), s.wrap("exec_background", s.handleExecBackground))

	s.core.AddTool(mcp.NewTool("job_status",
		mcp.WithDescription("Check a background job's status and recent output."),
		mcp.WithString("job_id", mcp.Required(), mcp.Description("Job id returned by exec_background.")),
	), s.wrap("job_status", s.handleJobStatus))

	s.core.AddTool(mcp.NewTool("job_kill",
		mcp.WithDescription("Terminate a running background job."),
		mcp.WithString("job_id", mcp.Required(), mcp.Description("Job id to terminate.")),
	), s.wrap("job_kill", s.handleJobKill))

	s.core.AddTool(mcp.NewTool("fs_list",
		mcp.WithDescription("List a directory in the workspace. Paths are relative to /workspace."),
		mcp.WithString("path", mcp.Description("Directory path. Defaults to /.")),
	), s.wrap("fs_list", s.handleFSList))

	s.core.AddTool(mcp.NewTool("fs_read",
		mcp.WithDescription("Read a text file from the workspace."),
		mcp.WithString("path", mcp.Required(), mcp.Description("File path relative to /workspace.")),
		mcp.WithNumber("max_bytes", mcp.Description("Maximum bytes to read. Defaults to 256 KiB.")),
	), s.wrap("fs_read", s.handleFSRead))

	s.core.AddTool(mcp.NewTool("fs_search",
		mcp.WithDescription("Search workspace files with a regular expression. Skips .git and node_modules."),
		mcp.WithString("pattern", mcp.Required(), mcp.Description("Regular expression to match per line.")),
		mcp.WithString("path", mcp.Description("File or directory to search. Defaults to /.")),
		mcp.WithString("glob", mcp.Description("Optional filename glob, for example *.go.")),
		mcp.WithBoolean("case_sensitive", mcp.Description("Match case sensitively. Defaults to false.")),
		mcp.WithNumber("max_results", mcp.Description("Maximum hits. Defaults to 100.")),
	), s.wrap("fs_search", s.handleFSSearch))

	s.core.AddTool(mcp.NewTool("fs_write",
		mcp.WithDescription("Write or overwrite a text file in the workspace."),
		mcp.WithString("path", mcp.Required(), mcp.Description("File path relative to /workspace.")),
		mcp.WithString("content", mcp.Required(), mcp.Description("Full file content.")),
	), s.wrap("fs_write", s.handleFSWrite))

	s.core.AddTool(mcp.NewTool("fs_edit",
		mcp.WithDescription("Replace an exact string in a workspace file."),
		mcp.WithString("path", mcp.Required(), mcp.Description("File path relative to /workspace.")),
		mcp.WithString("old_string", mcp.Required(), mcp.Description("Exact text to replace.")),
		mcp.WithString("new_string", mcp.Required(), mcp.Description("Replacement text.")),
		mcp.WithBoolean("replace_all", mcp.Description("Replace every occurrence instead of requiring uniqueness.")),
	), s.wrap("fs_edit", s.handleFSEdit))

	s.core.AddTool(mcp.NewTool("fs_move",
		mcp.WithDescription("Move or rename a file or directory in the workspace."),
		mcp.WithString("source", mcp.Required(), mcp.Description("Source path.")),
		mcp.WithString("destination", mcp.Required(), mcp.Description("Destination path.")),
	), s.wrap("fs_move", s.handleFSMove))

	s.core.AddTool(mcp.NewTool("fs_delete",
		mcp.WithDescription("Delete a file or directory in the workspace."),
		mcp.WithString("path", mcp.Required(), mcp.Description("Path to delete.")),
	), s.wrap("fs_delete", s.handleFSDelete))

	s.core.AddTool(mcp.NewTool("upload_url",
		mcp.WithDescription("Create a signed URL for uploading a file into the workspace. PUT raw bytes to the URL."),
		mcp.WithString("path", mcp.Required(), mcp.Description("Destination path relative to /workspace.")),
		mcp.WithNumber("expires_seconds", mcp.Description("URL lifetime in seconds. Defaults to 900.")),
	), s.wrap("upload_url", s.handleUploadURL))

	s.core.AddTool(mcp.NewTool("download_url",
		mcp.WithDescription("Create a signed URL for downloading a workspace file. Directories are packed into a tar.gz archive automatically. GET the URL to fetch bytes."),
		mcp.WithString("path", mcp.Required(), mcp.Description("File or directory path relative to /workspace.")),
		mcp.WithNumber("expires_seconds", mcp.Description("URL lifetime in seconds. Defaults to 900.")),
	), s.wrap("download_url", s.handleDownloadURL))

	s.core.AddTool(mcp.NewTool("preview_url",
		mcp.WithDescription("Create a signed inline preview URL for a workspace file (HTML, images, PDF, text, CSS/JS). HTML is served in a sandboxed opaque origin. Directories are not supported; use download_url to archive them."),
		mcp.WithString("path", mcp.Required(), mcp.Description("File path relative to /workspace.")),
		mcp.WithNumber("expires_seconds", mcp.Description("URL lifetime in seconds. Defaults to 900.")),
	), s.wrap("preview_url", s.handlePreviewURL))

	s.core.AddTool(mcp.NewTool("preview_site",
		mcp.WithDescription("Expose a workspace directory as a static site at a signed path on this server. Only static files are served; dynamic servers are not proxied."),
		mcp.WithString("path", mcp.Required(), mcp.Description("Directory path relative to /workspace.")),
		mcp.WithNumber("expires_seconds", mcp.Description("URL lifetime in seconds. Defaults to 900.")),
	), s.wrap("preview_site", s.handlePreviewSiteURL))

	s.core.AddTool(mcp.NewTool("container_status",
		mcp.WithDescription("Show sandbox status and resource configuration."),
	), s.wrap("container_status", s.handleContainerStatus))

	s.core.AddTool(mcp.NewTool("container_metrics",
		mcp.WithDescription("Show live CPU, memory, network and PID usage for the sandbox."),
	), s.wrap("container_metrics", s.handleContainerMetrics))

	s.core.AddTool(mcp.NewTool("container_reset",
		mcp.WithDescription("Reset the sandbox, restoring a clean state. Administrators only."),
		mcp.WithBoolean("wipe_workspace", mcp.Description("Also delete all workspace files.")),
	), s.wrap("container_reset", s.handleContainerReset))
}

func (s *Server) handleExec(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	command, err := req.RequireString("command")
	if err != nil {
		return mcp.NewToolResultError("command is required"), nil
	}
	timeout := toolTimeout(req)
	var res *sandbox.ExecResult
	if sessionID := strings.TrimSpace(req.GetString("session_id", "")); sessionID != "" {
		res, err = s.mgr.ExecSession(ctx, command, sessionID, timeout, s.sessionAccess(ctx))
	} else {
		res, err = s.mgr.Exec(ctx, command, timeout)
	}
	if err != nil {
		return mcp.NewToolResultErrorFromErr("exec failed", err), nil
	}
	return mcp.NewToolResultText(formatExec(res)), nil
}

func (s *Server) handleRunCode(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	language, err := req.RequireString("language")
	if err != nil {
		return mcp.NewToolResultError("language is required"), nil
	}
	code, err := req.RequireString("code")
	if err != nil {
		return mcp.NewToolResultError("code is required"), nil
	}
	timeout := toolTimeout(req)
	res, err := s.mgr.RunCode(ctx, language, code, timeout)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("run_code failed", err), nil
	}
	return mcp.NewToolResultText(formatExec(res)), nil
}

func (s *Server) handleSessionClose(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	sessionID, err := req.RequireString("session_id")
	if err != nil {
		return mcp.NewToolResultError("session_id is required"), nil
	}
	if err := s.mgr.CloseSession(ctx, sessionID, s.sessionAccess(ctx)); err != nil {
		return mcp.NewToolResultErrorFromErr("close session failed", err), nil
	}
	return mcp.NewToolResultText("session closed: " + sessionID), nil
}

func formatExec(res *sandbox.ExecResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	if res.TimedOut {
		b.WriteString("timed_out: true\n")
	}
	if res.Truncated {
		b.WriteString("truncated: true\n")
	}
	b.WriteString("--- stdout ---\n")
	b.WriteString(res.Stdout)
	if !strings.HasSuffix(res.Stdout, "\n") && res.Stdout != "" {
		b.WriteString("\n")
	}
	b.WriteString("--- stderr ---\n")
	b.WriteString(res.Stderr)
	if !strings.HasSuffix(res.Stderr, "\n") && res.Stderr != "" {
		b.WriteString("\n")
	}
	return b.String()
}

func (s *Server) handleExecBackground(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	command, err := req.RequireString("command")
	if err != nil {
		return mcp.NewToolResultError("command is required"), nil
	}
	id, err := s.mgr.StartBackground(ctx, command, s.jobAccess(ctx))
	if err != nil {
		return mcp.NewToolResultErrorFromErr("failed to start job", err), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("job_id: %s\nUse job_status to poll it.", id)), nil
}

func (s *Server) handleJobStatus(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("job_id")
	if err != nil {
		return mcp.NewToolResultError("job_id is required"), nil
	}
	v, err := s.mgr.JobStatusFor(ctx, id, s.jobAccess(ctx))
	if err != nil {
		return mcp.NewToolResultErrorFromErr("job not found", err), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "job_id: %s\nstatus: %s\n", v.ID, v.Status)
	if v.ExitCode != nil {
		fmt.Fprintf(&b, "exit_code: %d\n", *v.ExitCode)
	}
	if v.Truncated {
		b.WriteString("output_truncated: true\n")
	}
	b.WriteString("--- output (tail) ---\n")
	b.WriteString(v.Output)
	return mcp.NewToolResultText(b.String()), nil
}

func (s *Server) handleJobKill(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("job_id")
	if err != nil {
		return mcp.NewToolResultError("job_id is required"), nil
	}
	if err := s.mgr.JobKillFor(ctx, id, s.jobAccess(ctx)); err != nil {
		return mcp.NewToolResultErrorFromErr("failed to kill job", err), nil
	}
	return mcp.NewToolResultText("job terminated: " + id), nil
}

func (s *Server) handleFSList(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path := req.GetString("path", "/")
	entries, truncated, err := s.mgr.ListDir(path)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("list failed", err), nil
	}
	if len(entries) == 0 {
		return mcp.NewToolResultText("(empty directory)"), nil
	}
	var b strings.Builder
	for _, e := range entries {
		kind := "file"
		if e.IsDir {
			kind = "dir"
		}
		fmt.Fprintf(&b, "%s\t%s\t%d\t%s\n", kind, e.Path, e.Size, e.Mode)
	}
	if truncated {
		b.WriteString("(listing truncated)\n")
	}
	return mcp.NewToolResultText(b.String()), nil
}

func (s *Server) handleFSRead(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	maxBytes := int64(req.GetFloat("max_bytes", 256*1024))
	content, truncated, size, err := s.mgr.ReadFile(path, maxBytes)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("read failed", err), nil
	}
	header := fmt.Sprintf("size: %d bytes\n", size)
	if truncated {
		header += "truncated: true\n"
	}
	return mcp.NewToolResultText(header + "--- content ---\n" + content), nil
}

func (s *Server) handleFSSearch(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	pattern, err := req.RequireString("pattern")
	if err != nil {
		return mcp.NewToolResultError("pattern is required"), nil
	}
	path := req.GetString("path", "/")
	glob := req.GetString("glob", "")
	caseSensitive := req.GetBool("case_sensitive", false)
	max := int(req.GetFloat("max_results", 100))
	hits, truncated, err := s.mgr.Search(ctx, path, pattern, glob, caseSensitive, max)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("search failed", err), nil
	}
	if len(hits) == 0 {
		return mcp.NewToolResultText("(no matches)"), nil
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s:%d: %s\n", h.Path, h.Line, h.Text)
	}
	if truncated {
		b.WriteString("(truncated)\n")
	}
	return mcp.NewToolResultText(b.String()), nil
}

func (s *Server) handleFSWrite(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	content, err := req.RequireString("content")
	if err != nil {
		return mcp.NewToolResultError("content is required"), nil
	}
	if err := s.mgr.WriteFile(path, content); err != nil {
		return mcp.NewToolResultErrorFromErr("write failed", err), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("wrote %d bytes to %s", len(content), path)), nil
}

func (s *Server) handleFSEdit(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	oldStr, err := req.RequireString("old_string")
	if err != nil {
		return mcp.NewToolResultError("old_string is required"), nil
	}
	newStr, err := req.RequireString("new_string")
	if err != nil {
		return mcp.NewToolResultError("new_string is required"), nil
	}
	count, err := s.mgr.EditFile(path, oldStr, newStr, req.GetBool("replace_all", false))
	if err != nil {
		return mcp.NewToolResultErrorFromErr("edit failed", err), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("replaced %d occurrence(s) in %s", count, path)), nil
}

func (s *Server) handleFSMove(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	src, err := req.RequireString("source")
	if err != nil {
		return mcp.NewToolResultError("source is required"), nil
	}
	dst, err := req.RequireString("destination")
	if err != nil {
		return mcp.NewToolResultError("destination is required"), nil
	}
	if err := s.mgr.MoveFile(src, dst); err != nil {
		return mcp.NewToolResultErrorFromErr("move failed", err), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("moved %s -> %s", src, dst)), nil
}

func (s *Server) handleFSDelete(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	if err := s.mgr.DeleteContext(ctx, path); err != nil {
		return mcp.NewToolResultErrorFromErr("delete failed", err), nil
	}
	return mcp.NewToolResultText("deleted " + path), nil
}

func (s *Server) handleUploadURL(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("temporary access unavailable", err), nil
	}
	exp, sig, err := s.mgr.SignTransfer("up", path, ttl)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("sign failed", err), nil
	}
	q := url.Values{}
	q.Set("path", path)
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	link := "/transfer/upload?" + q.Encode()
	return mcp.NewToolResultText(fmt.Sprintf("Upload with: PUT %s\nMethod: PUT\nContent-Type: application/octet-stream\nExpires at: %s",
		s.absoluteURL(ctx, req, link), time.Unix(exp, 0).UTC().Format(time.RFC3339))), nil
}

func (s *Server) handleDownloadURL(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("temporary access unavailable", err), nil
	}
	downloadPath, archived, err := s.mgr.PrepareDownload(ctx, path)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("prepare download failed", err), nil
	}
	q := url.Values{}
	if archived {
		name := strings.TrimPrefix(downloadPath, sandbox.ArchivePrefix)
		exp, sig, err := s.mgr.SignTransfer("archive", name, ttl)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("sign failed", err), nil
		}
		q.Set("path", name)
		q.Set("exp", strconv.FormatInt(exp, 10))
		q.Set("sig", sig)
		link := "/transfer/archive?" + q.Encode()
		var b strings.Builder
		fmt.Fprintf(&b, "Download with: GET %s\n", s.absoluteURL(ctx, req, link))
		fmt.Fprintf(&b, "Source: %s\nFormat: tar.gz (directory archived)\n", path)
		fmt.Fprintf(&b, "Expires at: %s", time.Unix(exp, 0).UTC().Format(time.RFC3339))
		return mcp.NewToolResultText(b.String()), nil
	}
	exp, sig, err := s.mgr.SignTransfer("down", downloadPath, ttl)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("sign failed", err), nil
	}
	q.Set("path", downloadPath)
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	link := "/transfer/download?" + q.Encode()
	var b strings.Builder
	fmt.Fprintf(&b, "Download with: GET %s\n", s.absoluteURL(ctx, req, link))
	fmt.Fprintf(&b, "Expires at: %s", time.Unix(exp, 0).UTC().Format(time.RFC3339))
	return mcp.NewToolResultText(b.String()), nil
}

func (s *Server) handlePreviewURL(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("temporary access unavailable", err), nil
	}
	exp, sig, err := s.mgr.SignTransfer("view", path, ttl)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("sign failed", err), nil
	}
	q := url.Values{}
	q.Set("path", path)
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	link := "/transfer/preview?" + q.Encode()
	return mcp.NewToolResultText(fmt.Sprintf("Preview with: GET %s\nExpires at: %s\nNote: HTML runs in a sandboxed opaque origin; use download_url for directories and artifacts.",
		s.absoluteURL(ctx, req, link), time.Unix(exp, 0).UTC().Format(time.RFC3339))), nil
}

func (s *Server) handlePreviewSiteURL(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	if len(path) > 2048 {
		return mcp.NewToolResultError("path is too long for a preview site"), nil
	}
	info, err := s.mgr.Stat(path)
	if err != nil || !info.IsDir {
		return mcp.NewToolResultError("path must be a directory"), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("temporary access unavailable", err), nil
	}
	token, exp, err := s.mgr.SignSite(path, ttl)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("sign failed", err), nil
	}
	link := "/preview-site/" + token + "/"
	var b strings.Builder
	fmt.Fprintf(&b, "Preview site: GET %s\n", s.absoluteURL(ctx, req, link))
	if _, err := s.mgr.Stat(strings.TrimSuffix(path, "/") + "/index.html"); err != nil {
		b.WriteString("warning: index.html not found; the site root will return 404\n")
	}
	fmt.Fprintf(&b, "Expires at: %s\n", time.Unix(exp, 0).UTC().Format(time.RFC3339))
	b.WriteString("Static files only; dynamic servers are not proxied.\n")
	return mcp.NewToolResultText(b.String()), nil
}

func (s *Server) handleContainerStatus(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st := s.mgr.Status(ctx)
	var b strings.Builder
	fmt.Fprintf(&b, "available: %v\n", st.Available)
	if st.DockerError != "" {
		fmt.Fprintf(&b, "docker_error: %s\n", st.DockerError)
	}
	fmt.Fprintf(&b, "runtime: %s\nstate: %s\nrunning: %v\nimage: %s\nnetwork: %s\n",
		st.Runtime, st.State, st.Running, st.Image, st.Network)
	if s.keyIsAdmin(KeyFromContext(ctx)) {
		fmt.Fprintf(&b, "workspace: %s\n", st.Workspace)
		if st.ContainerID != "" {
			fmt.Fprintf(&b, "container_id: %s\n", st.ContainerID)
		}
	}
	return mcp.NewToolResultText(b.String()), nil
}

func (s *Server) handleContainerMetrics(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st, err := s.mgr.Stats(ctx)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("metrics failed", err), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "cpu_percent: %.2f\n", st.CPUPercent)
	fmt.Fprintf(&b, "memory: %s / %s (%.1f%%)\n", formatBytes(st.MemUsage), formatBytes(st.MemLimit), st.MemPercent)
	fmt.Fprintf(&b, "network_rx: %s\nnetwork_tx: %s\n", formatBytes(st.NetRx), formatBytes(st.NetTx))
	fmt.Fprintf(&b, "pids: %d\n", st.PIDs)
	return mcp.NewToolResultText(b.String()), nil
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (s *Server) handleContainerReset(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !s.keyIsAdminNow(KeyFromContext(ctx)) {
		return mcp.NewToolResultError("container_reset requires an administrator key"), nil
	}
	wipe := req.GetBool("wipe_workspace", false)
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 9*time.Minute)
	defer cancel()
	if err := s.mgr.Reset(opCtx, wipe); err != nil {
		return mcp.NewToolResultErrorFromErr("reset failed", err), nil
	}
	msg := "sandbox reset complete"
	if wipe {
		msg += " (workspace wiped)"
	}
	return mcp.NewToolResultText(msg), nil
}

func (s *Server) resolveAccessTTL(req mcp.CallToolRequest) (time.Duration, error) {
	requested := 15 * time.Minute
	if secs := req.GetFloat("expires_seconds", 0); secs > 0 {
		requested = time.Duration(secs * float64(time.Second))
	}
	return s.mgr.ClampAccessTTL(requested)
}

func (s *Server) absoluteURL(ctx context.Context, req mcp.CallToolRequest, p string) string {
	if s.publicBaseURL != "" {
		return s.publicBaseURL + p
	}
	// Without an explicitly configured public origin, return a relative URL.
	// Trusting the request Host header lets any MCP client mint signed links
	// pointing at an attacker-controlled domain.
	return p
}

func toolTimeout(req mcp.CallToolRequest) time.Duration {
	secs := req.GetFloat("timeout_seconds", 0)
	if secs <= 0 {
		return 0
	}
	maxSeconds := float64(time.Hour / time.Second)
	if secs >= maxSeconds {
		return time.Hour
	}
	d := time.Duration(secs * float64(time.Second))
	if d <= 0 {
		return time.Hour
	}
	return d
}

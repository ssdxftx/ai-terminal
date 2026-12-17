package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/perm"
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

// toolError maps internal failures to a small set of safe public messages and
// logs the detailed error server-side. Tool callers should never receive host
// paths, Docker/socket details or raw database errors.
func (s *Server) toolError(action string, err error) *mcp.CallToolResult {
	if err == nil {
		return mcp.NewToolResultError(action)
	}
	switch {
	case errors.Is(err, sandbox.ErrNotExist), errors.Is(err, db.ErrNotFound):
		if strings.Contains(action, "job") {
			return mcp.NewToolResultError(action)
		}
		return mcp.NewToolResultError("not found")
	case errors.Is(err, sandbox.ErrPathTooLong):
		return mcp.NewToolResultError("path is too long")
	case errors.Is(err, sandbox.ErrPathEscape):
		return mcp.NewToolResultError("path escapes the workspace")
	case errors.Is(err, sandbox.ErrIsDir):
		return mcp.NewToolResultError("path is a directory")
	case errors.Is(err, sandbox.ErrNotRegular):
		return mcp.NewToolResultError("path is not a regular file")
	case errors.Is(err, sandbox.ErrFileTooBig):
		return mcp.NewToolResultError("file is too large")
	case errors.Is(err, sandbox.ErrAccessDisabled):
		return mcp.NewToolResultError("temporary access is disabled")
	case errors.Is(err, sandbox.ErrSignatureInvalid):
		return mcp.NewToolResultError("invalid or expired signature")
	case errors.Is(err, sandbox.ErrUserLifecycle):
		return mcp.NewToolResultError("account is being modified; retry shortly")
	}
	slog.Warn("mcp tool failed", "action", action, "err", err)
	return mcp.NewToolResultError(action)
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
		return s.toolError("exec failed", err), nil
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
		return s.toolError("run_code failed", err), nil
	}
	return mcp.NewToolResultText(formatExec(res)), nil
}

func (s *Server) handleSessionClose(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	sessionID, err := req.RequireString("session_id")
	if err != nil {
		return mcp.NewToolResultError("session_id is required"), nil
	}
	if err := s.mgr.CloseSession(ctx, sessionID, s.sessionAccess(ctx)); err != nil {
		return s.toolError("close session failed", err), nil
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
		return s.toolError("failed to start job", err), nil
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
		return s.toolError("job not found", err), nil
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
		return s.toolError("failed to kill job", err), nil
	}
	return mcp.NewToolResultText("job terminated: " + id), nil
}

func (s *Server) handleFSList(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path := req.GetString("path", "/")
	entries, truncated, err := s.mgr.ListDirContext(ctx, path)
	if err != nil {
		return s.toolError("list failed", err), nil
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
	content, truncated, size, err := s.mgr.ReadFileContext(ctx, path, maxBytes)
	if err != nil {
		return s.toolError("read failed", err), nil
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
		return s.toolError("search failed", err), nil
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
	if err := s.mgr.WriteFileContext(ctx, path, content); err != nil {
		return s.toolError("write failed", err), nil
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
	count, err := s.mgr.EditFileContext(ctx, path, oldStr, newStr, req.GetBool("replace_all", false))
	if err != nil {
		return s.toolError("edit failed", err), nil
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
	key := KeyFromContext(ctx)
	canOverwrite := key != nil && perm.Has(key.Permissions, perm.FSWrite)
	var moveErr error
	if canOverwrite {
		moveErr = s.mgr.MoveFileContext(ctx, src, dst)
	} else {
		// Use RENAME_NOREPLACE so a target created between the permission
		// check and the rename cannot be overwritten without fs_write.
		moveErr = s.mgr.MoveFileNoReplaceContext(ctx, src, dst)
	}
	if moveErr != nil {
		return s.toolError("move failed", moveErr), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("moved %s -> %s", src, dst)), nil
}

func (s *Server) handleFSDelete(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	if err := s.mgr.DeleteContext(ctx, path); err != nil {
		return s.toolError("delete failed", err), nil
	}
	return mcp.NewToolResultText("deleted " + path), nil
}

func (s *Server) handleUploadURL(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	path, err = sandbox.NormalizePath(path)
	if err != nil {
		return mcp.NewToolResultError("invalid path"), nil
	}
	action := "up"
	mode := ""
	if info, statErr := s.mgr.StatContext(ctx, path); statErr == nil {
		if info.IsDir {
			return mcp.NewToolResultError("path is a directory"), nil
		}
		key := KeyFromContext(ctx)
		if key == nil || !perm.Has(key.Permissions, perm.FSWrite) {
			return mcp.NewToolResultError("file exists and overwriting requires fs_write permission"), nil
		}
	} else if errors.Is(statErr, sandbox.ErrNotExist) {
		// The signature is create-only, so a concurrent create cannot be
		// silently overwritten between URL generation and PUT.
		action = "upnew"
		mode = "new"
	} else {
		return s.toolError("prepare upload failed", statErr), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return s.toolError("temporary access unavailable", err), nil
	}
	exp, sig, err := s.mgr.SignTransfer(action, path, ttl)
	if err != nil {
		return s.toolError("sign failed", err), nil
	}
	q := url.Values{}
	q.Set("path", path)
	if mode != "" {
		q.Set("mode", mode)
	}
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
	path, err = sandbox.NormalizePath(path)
	if err != nil {
		return mcp.NewToolResultError("invalid path"), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return s.toolError("temporary access unavailable", err), nil
	}
	downloadPath, archived, err := s.mgr.PrepareDownload(ctx, path)
	if err != nil {
		return s.toolError("prepare download failed", err), nil
	}
	q := url.Values{}
	if archived {
		name := strings.TrimPrefix(downloadPath, sandbox.ArchivePrefix)
		exp, sig, err := s.mgr.SignTransfer("archive", name, ttl)
		if err != nil {
			return s.toolError("sign failed", err), nil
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
		return s.toolError("sign failed", err), nil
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
	path, err = sandbox.NormalizePath(path)
	if err != nil {
		return mcp.NewToolResultError("invalid path"), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return s.toolError("temporary access unavailable", err), nil
	}
	exp, sig, err := s.mgr.SignTransfer("view", path, ttl)
	if err != nil {
		return s.toolError("sign failed", err), nil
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
	path, err = sandbox.NormalizePath(path)
	if err != nil {
		return mcp.NewToolResultError("invalid path"), nil
	}
	info, err := s.mgr.StatContext(ctx, path)
	if err != nil || !info.IsDir {
		return mcp.NewToolResultError("path must be a directory"), nil
	}
	ttl, err := s.resolveAccessTTL(req)
	if err != nil {
		return s.toolError("temporary access unavailable", err), nil
	}
	token, exp, err := s.mgr.SignSite(path, ttl)
	if err != nil {
		return s.toolError("sign failed", err), nil
	}
	link := "/preview-site/" + token + "/"
	var b strings.Builder
	fmt.Fprintf(&b, "Preview site: GET %s\n", s.absoluteURL(ctx, req, link))
	if _, err := s.mgr.StatContext(ctx, strings.TrimSuffix(path, "/")+"/index.html"); err != nil {
		b.WriteString("warning: index.html not found; the site root will return 404\n")
	}
	fmt.Fprintf(&b, "Expires at: %s\n", time.Unix(exp, 0).UTC().Format(time.RFC3339))
	b.WriteString("Static files only; dynamic servers are not proxied.\n")
	return mcp.NewToolResultText(b.String()), nil
}

func (s *Server) handleContainerStatus(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st := s.mgr.Status(ctx)
	admin := s.keyIsAdminNow(KeyFromContext(ctx))
	var b strings.Builder
	fmt.Fprintf(&b, "available: %v\n", st.Available)
	fmt.Fprintf(&b, "runtime: %s\nstate: %s\nrunning: %v\n", st.Runtime, st.State, st.Running)
	if admin {
		if st.DockerError != "" {
			fmt.Fprintf(&b, "docker_error: %s\n", st.DockerError)
		}
		fmt.Fprintf(&b, "image: %s\nnetwork: %s\n", st.Image, st.Network)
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
		return s.toolError("metrics failed", err), nil
	}
	if st.Scope == "host" && !s.keyIsAdminNow(KeyFromContext(ctx)) {
		// Local mode reports host-wide CPU, memory and network counters.
		// Those describe the control host rather than this key's sandbox, so
		// keep them behind container_reset's administrator requirement.
		return mcp.NewToolResultError("host-wide metrics require an administrator key"), nil
	}
	var b strings.Builder
	if st.Scope != "" {
		fmt.Fprintf(&b, "scope: %s\n", st.Scope)
	}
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

func (s *Server) containerResetAllowed(ctx context.Context) bool {
	key := KeyFromContext(ctx)
	if key == nil || !perm.Has(key.Permissions, perm.ContainerReset) {
		return false
	}
	current, err := s.store.GetKeyForCall(key.ID)
	if err != nil || !current.Enabled || current.UserID != key.UserID ||
		key.KeyHash == "" || current.KeyHash != key.KeyHash {
		return false
	}
	if !perm.Has(current.Permissions, perm.ContainerReset) {
		return false
	}
	return s.keyIsAdminNow(current)
}

func (s *Server) handleContainerReset(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !s.containerResetAllowed(ctx) {
		return mcp.NewToolResultError("container_reset requires an administrator key"), nil
	}
	wipe := req.GetBool("wipe_workspace", false)
	opCtx, cancel := context.WithTimeout(ctx, 9*time.Minute)
	defer cancel()
	unlock := s.mgr.LockAdminOps()
	defer unlock()
	if err := opCtx.Err(); err != nil {
		return mcp.NewToolResultError("reset canceled"), nil
	}
	if !s.containerResetAllowed(opCtx) {
		return mcp.NewToolResultError("container_reset requires an administrator key"), nil
	}
	if err := s.mgr.Reset(opCtx, wipe); err != nil {
		return s.toolError("reset failed", err), nil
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
		return time.Millisecond
	}
	return d
}

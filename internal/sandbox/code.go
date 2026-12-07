package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
)

// RunCode writes a short program to the workspace and executes it in the
// sandbox, returning the normal exec result.
func (m *Manager) RunCode(ctx context.Context, language, code string, timeout time.Duration) (*ExecResult, error) {
	var runner, ext string
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "python", "python3", "py":
		runner, ext = "python3", ".py"
	case "node", "js", "javascript":
		runner, ext = "node", ".js"
	case "sh", "bash", "shell":
		runner, ext = "sh", ".sh"
	default:
		return nil, errors.New("language must be python, node or sh")
	}
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("code is empty")
	}
	if len(code) > 1<<20 {
		return nil, errors.New("code exceeds 1 MiB")
	}
	id, err := auth.RandomID(8)
	if err != nil {
		return nil, err
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}
	name := "tmp/run-" + id + ext
	if err := m.writeRuntime(name, []byte(code), 0o644); err != nil {
		return nil, err
	}
	defer func() { _ = m.removeRuntime(name) }()
	containerPath := runtimeContainerDir + "/" + name
	res, err := m.Exec(ctx, fmt.Sprintf("%s %s", runner, shellQuote(containerPath)), timeout)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

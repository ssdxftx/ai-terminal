package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration. Values are loaded from environment
// variables with sensible defaults so the binary can start with zero config.
type Config struct {
	ListenAddr string
	DataDir    string
	DBPath     string

	SecureCookies bool
	SessionTTL    time.Duration
	AllowRegister bool

	LoginMaxAttempts int
	LoginWindow      time.Duration
	LoginBlock       time.Duration

	SandboxImage       string
	SandboxNetwork     string
	SandboxMemory      string
	SandboxCPUs        float64
	SandboxPidsLimit   int64
	SandboxIdleTimeout time.Duration
	SandboxWorkspace   string
	RuntimeDir         string
	ExecTimeout        time.Duration
	OutputLimit        int
	MaxOutputBytes     int64

	// PublicBaseURL is the externally reachable origin (for example
	// https://mcp.example.com). When set, legacy SSE clients receive an
	// absolute message endpoint instead of a relative path.
	PublicBaseURL string
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return b
}

func envInt(key string, def int) int {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

func envInt64(key string, def int64) int64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return def
	}
	return n
}

func envFloat(key string, def float64) float64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return def
	}
	return f
}

func envDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return d
}

// Load reads configuration from the environment.
func Load() (*Config, error) {
	dataDir := env("AT_DATA_DIR", "./data")
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}
	dataDir = abs

	workspace := env("AT_SANDBOX_WORKSPACE", filepath.Join(dataDir, "workspace"))
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox workspace: %w", err)
	}
	runtimeDir := env("AT_RUNTIME_DIR", filepath.Join(dataDir, "runtime"))
	runtimeDir, err = filepath.Abs(runtimeDir)
	if err != nil {
		return nil, fmt.Errorf("resolve runtime dir: %w", err)
	}
	if err := validateHostDir("sandbox workspace", workspace); err != nil {
		return nil, err
	}
	if err := validateHostDir("runtime dir", runtimeDir); err != nil {
		return nil, err
	}
	if pathContains(workspace, runtimeDir) || pathContains(runtimeDir, workspace) {
		return nil, fmt.Errorf("sandbox workspace and runtime dir must not contain each other")
	}

	publicURL := strings.TrimRight(env("AT_PUBLIC_URL", ""), "/")
	secureCookies := envBool("AT_SECURE_COOKIES", true)
	if _, set := os.LookupEnv("AT_SECURE_COOKIES"); !set && strings.HasPrefix(strings.ToLower(publicURL), "https://") {
		secureCookies = true
	}

	cfg := &Config{
		ListenAddr: env("AT_LISTEN_ADDR", ":8080"),
		DataDir:    dataDir,
		DBPath:     env("AT_DB_PATH", filepath.Join(dataDir, "ai-terminal.db")),

		SecureCookies: secureCookies,
		SessionTTL:    envDuration("AT_SESSION_TTL", 7*24*time.Hour),
		AllowRegister: envBool("AT_ALLOW_REGISTER", true),

		LoginMaxAttempts: envInt("AT_LOGIN_MAX_ATTEMPTS", 5),
		LoginWindow:      envDuration("AT_LOGIN_WINDOW", 15*time.Minute),
		LoginBlock:       envDuration("AT_LOGIN_BLOCK", 15*time.Minute),

		SandboxImage:       env("AT_SANDBOX_IMAGE", "ai-terminal-sandbox:alpine"),
		SandboxNetwork:     env("AT_SANDBOX_NETWORK", "bridge"),
		SandboxMemory:      env("AT_SANDBOX_MEMORY", "512m"),
		SandboxCPUs:        envFloat("AT_SANDBOX_CPUS", 1.0),
		SandboxPidsLimit:   envInt64("AT_SANDBOX_PIDS", 256),
		SandboxIdleTimeout: envDuration("AT_SANDBOX_IDLE", 30*time.Minute),
		SandboxWorkspace:   workspace,
		RuntimeDir:         runtimeDir,
		ExecTimeout:        envDuration("AT_EXEC_TIMEOUT", 120*time.Second),
		OutputLimit:        envInt("AT_OUTPUT_LIMIT", 100000),
		MaxOutputBytes:     envInt64("AT_MAX_OUTPUT_BYTES", 4<<20),
		PublicBaseURL:      publicURL,
	}

	if cfg.OutputLimit <= 0 {
		cfg.OutputLimit = 100000
	}
	if cfg.SandboxCPUs <= 0 {
		cfg.SandboxCPUs = 1.0
	}
	if cfg.SandboxPidsLimit <= 0 {
		cfg.SandboxPidsLimit = 256
	}
	if cfg.LoginMaxAttempts <= 0 {
		cfg.LoginMaxAttempts = 5
	}
	if cfg.LoginWindow <= 0 {
		cfg.LoginWindow = 15 * time.Minute
	}
	if cfg.LoginBlock <= 0 {
		cfg.LoginBlock = 15 * time.Minute
	}
	return cfg, nil
}

// EnsureDirs creates the data, database, workspace and runtime directories.
func (c *Config) EnsureDirs() error {
	for _, dir := range []string{c.DataDir, filepath.Dir(c.DBPath), c.SandboxWorkspace, c.RuntimeDir} {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create dir %s: %w", dir, err)
		}
	}
	return nil
}

func validateHostDir(label, dir string) error {
	clean := filepath.Clean(dir)
	if clean == string(filepath.Separator) {
		return fmt.Errorf("%s must not be the filesystem root", label)
	}
	for _, forbidden := range []string{"/etc", "/proc", "/sys", "/dev", "/boot", "/root", "/home", "/var/run", "/run", "/usr", "/bin", "/sbin", "/lib", "/lib64"} {
		if clean == forbidden || pathContains(forbidden, clean) {
			return fmt.Errorf("%s must not be inside %s", label, forbidden)
		}
	}
	return nil
}

func pathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

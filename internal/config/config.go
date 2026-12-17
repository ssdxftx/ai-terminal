package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/iputil"
)

// Config holds all runtime configuration. Values are loaded from environment
// variables with sensible defaults so the binary can start with zero config.
type Config struct {
	ListenAddr string
	DataDir    string
	DBPath     string

	SecureCookies          bool
	SessionTTL             time.Duration
	AllowRegister          bool
	BootstrapToken         string
	AllowInsecureBootstrap bool

	LoginMaxAttempts int
	LoginWindow      time.Duration
	LoginBlock       time.Duration

	SandboxRuntime     string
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
	WorkspaceQuota     int64

	// PublicBaseURL is the externally reachable origin (for example
	// https://mcp.example.com). When set, legacy SSE clients receive an
	// absolute message endpoint instead of a relative path.
	PublicBaseURL string

	// TrustedProxies lists peers allowed to supply forwarding headers.
	TrustedProxies *iputil.TrustedProxies
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

// envBoolStrict is used for security-sensitive switches. A typo must stop the
// process instead of silently falling back to a more permissive default.
func envBoolStrict(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean (true/false/1/0): %w", key, err)
	}
	return b, nil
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

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

const MaxSandboxMemory = 64 << 30

// ParseMemory converts a Docker-style memory value (512m, 2g, 512mb) to bytes.
func ParseMemory(value string) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(value))
	if s == "" {
		return 512 << 20, nil
	}
	mult := int64(1 << 20)
	switch {
	case strings.HasSuffix(s, "g"), strings.HasSuffix(s, "gb"):
		mult = 1 << 30
		s = strings.TrimSuffix(strings.TrimSuffix(s, "gb"), "g")
	case strings.HasSuffix(s, "m"), strings.HasSuffix(s, "mb"):
		mult = 1 << 20
		s = strings.TrimSuffix(strings.TrimSuffix(s, "mb"), "m")
	case strings.HasSuffix(s, "k"), strings.HasSuffix(s, "kb"):
		mult = 1 << 10
		s = strings.TrimSuffix(strings.TrimSuffix(s, "kb"), "k")
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, fmt.Errorf("invalid memory value %q", value)
	}
	bytes := n * float64(mult)
	if bytes > float64(MaxSandboxMemory) {
		return 0, fmt.Errorf("memory value %q exceeds the %d GiB limit", value, MaxSandboxMemory>>30)
	}
	if bytes > math.MaxInt64 {
		return 0, fmt.Errorf("memory value %q is too large", value)
	}
	rounded := int64(bytes)
	if rounded <= 0 {
		return 0, fmt.Errorf("memory value %q rounds to zero", value)
	}
	return rounded, nil
}

// validateEnvSyntax rejects malformed numeric values instead of silently
// falling back to a default. Security-sensitive limits must not change because
// of a typo.
func validateEnvSyntax() error {
	for _, item := range []struct {
		key  string
		kind string
	}{
		{"AT_SESSION_TTL", "duration"},
		{"AT_LOGIN_MAX_ATTEMPTS", "int"},
		{"AT_LOGIN_WINDOW", "duration"},
		{"AT_LOGIN_BLOCK", "duration"},
		{"AT_SANDBOX_CPUS", "float"},
		{"AT_SANDBOX_PIDS", "int64"},
		{"AT_SANDBOX_IDLE", "duration"},
		{"AT_EXEC_TIMEOUT", "duration"},
		{"AT_OUTPUT_LIMIT", "int"},
		{"AT_MAX_OUTPUT_BYTES", "int64"},
		{"AT_WORKSPACE_QUOTA", "int64"},
	} {
		raw, ok := os.LookupEnv(item.key)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		value := strings.TrimSpace(raw)
		var err error
		switch item.kind {
		case "int":
			_, err = strconv.Atoi(value)
		case "int64":
			_, err = strconv.ParseInt(value, 10, 64)
		case "float":
			_, err = strconv.ParseFloat(value, 64)
		case "duration":
			_, err = time.ParseDuration(value)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", item.key, err)
		}
	}
	return nil
}

// Load reads configuration from the environment.
func Load() (*Config, error) {
	if err := validateEnvSyntax(); err != nil {
		return nil, err
	}
	dataDir := env("AT_DATA_DIR", "./data")
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}
	dataDir = canonicalHostPath(abs)
	if err := validateHostDir("data dir", dataDir); err != nil {
		return nil, err
	}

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
	// Canonicalize mount sources so Docker Inspect comparisons and bind
	// specifications use the same path even when the data directory is reached
	// through a symlink.
	workspace = canonicalHostPath(workspace)
	runtimeDir = canonicalHostPath(runtimeDir)
	for _, p := range []struct {
		label string
		path  string
	}{
		{"sandbox workspace", workspace},
		{"runtime dir", runtimeDir},
	} {
		// Docker bind syntax uses ':' and ',' as separators. Reject paths that
		// would be parsed as a different mount specification.
		if strings.ContainsAny(p.path, ":,") {
			return nil, fmt.Errorf("%s must not contain ':' or ','", p.label)
		}
	}
	if err := validateHostDir("sandbox workspace", workspace); err != nil {
		return nil, err
	}
	if err := validateHostDir("runtime dir", runtimeDir); err != nil {
		return nil, err
	}
	if pathContains(canonicalHostPath(workspace), canonicalHostPath(runtimeDir)) ||
		pathContains(canonicalHostPath(runtimeDir), canonicalHostPath(workspace)) {
		return nil, fmt.Errorf("sandbox workspace and runtime dir must not contain each other")
	}
	if pathContains(canonicalHostPath(workspace), canonicalHostPath(dataDir)) || pathContains(canonicalHostPath(runtimeDir), canonicalHostPath(dataDir)) {
		return nil, fmt.Errorf("data dir must not be inside the sandbox workspace or runtime dir")
	}

	dbPath := env("AT_DB_PATH", filepath.Join(dataDir, "ai-terminal.db"))
	dbPath, err = filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := validateHostDir("database", dbPath); err != nil {
		return nil, err
	}
	realDB := canonicalHostPath(dbPath)
	if pathContains(canonicalHostPath(workspace), realDB) || pathContains(canonicalHostPath(runtimeDir), realDB) {
		return nil, fmt.Errorf("database must not be inside the sandbox workspace or runtime dir")
	}
	dbPath = realDB

	runtimeMode := strings.ToLower(strings.TrimSpace(env("AT_SANDBOX_RUNTIME", "docker")))
	if runtimeMode != "docker" && runtimeMode != "local" {
		return nil, fmt.Errorf("AT_SANDBOX_RUNTIME must be docker or local")
	}
	if runtimeMode == "local" {
		// Local commands run as the unprivileged sandbox user. /root is
		// normally 0700 root:root, so a path below it validates but is not
		// traversable by the command process.
		for _, p := range []struct {
			label string
			path  string
		}{
			{"data dir", dataDir},
			{"sandbox workspace", workspace},
			{"runtime dir", runtimeDir},
			{"database", dbPath},
		} {
			if pathContains("/root", canonicalHostPath(p.path)) {
				return nil, fmt.Errorf("%s must not be under /root in local runtime mode", p.label)
			}
		}
	}
	network := strings.TrimSpace(env("AT_SANDBOX_NETWORK", "none"))
	if network != "none" && network != "bridge" {
		return nil, fmt.Errorf("AT_SANDBOX_NETWORK must be none or bridge")
	}
	if runtimeMode == "local" {
		// A single process cannot be detached from the container network
		// namespace without extra privileges. Report the real state instead of
		// claiming the sandbox is offline.
		network = "bridge"
	}

	publicURL := strings.TrimRight(env("AT_PUBLIC_URL", ""), "/")
	if publicURL != "" {
		if strings.ContainsAny(publicURL, "\r\n\t ") {
			return nil, fmt.Errorf("AT_PUBLIC_URL must not contain whitespace or control characters")
		}
		u, err := url.Parse(publicURL)
		if err != nil || u.Opaque != "" || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" || !validPublicHost(u.Host) {
			return nil, fmt.Errorf("AT_PUBLIC_URL must be an http(s) URL with a valid host and no userinfo, query or fragment")
		}
	}
	secureCookies, err := envBoolStrict("AT_SECURE_COOKIES", true)
	if err != nil {
		return nil, err
	}
	if _, set := os.LookupEnv("AT_SECURE_COOKIES"); !set && strings.HasPrefix(strings.ToLower(publicURL), "https://") {
		secureCookies = true
	}
	allowRegister, err := envBoolStrict("AT_ALLOW_REGISTER", false)
	if err != nil {
		return nil, err
	}
	allowInsecureBootstrap, err := envBoolStrict("AT_ALLOW_INSECURE_BOOTSTRAP", false)
	if err != nil {
		return nil, err
	}
	memory := env("AT_SANDBOX_MEMORY", "512m")
	if memBytes, err := ParseMemory(memory); err != nil {
		return nil, fmt.Errorf("AT_SANDBOX_MEMORY: %w", err)
	} else if memBytes < 16<<20 {
		return nil, fmt.Errorf("AT_SANDBOX_MEMORY must be at least 16 MiB")
	}

	trustedSpec, trustedSet := os.LookupEnv("AT_TRUSTED_PROXIES")
	if !trustedSet {
		// local commands share the loopback interface with the control
		// process, so do not trust X-Forwarded-For by default there.
		trustedSpec = "127.0.0.0/8,::1/128"
		if runtimeMode == "local" {
			trustedSpec = ""
		}
	}
	trustedProxies, err := iputil.NewTrustedProxies(splitCSV(trustedSpec))
	if err != nil {
		return nil, fmt.Errorf("parse trusted proxies: %w", err)
	}

	cfg := &Config{
		ListenAddr: env("AT_LISTEN_ADDR", ":8080"),
		DataDir:    dataDir,
		DBPath:     dbPath,

		SecureCookies:          secureCookies,
		SessionTTL:             envDuration("AT_SESSION_TTL", 7*24*time.Hour),
		AllowRegister:          allowRegister,
		BootstrapToken:         strings.TrimSpace(env("AT_BOOTSTRAP_TOKEN", "")),
		AllowInsecureBootstrap: allowInsecureBootstrap,

		LoginMaxAttempts: envInt("AT_LOGIN_MAX_ATTEMPTS", 5),
		LoginWindow:      envDuration("AT_LOGIN_WINDOW", 15*time.Minute),
		LoginBlock:       envDuration("AT_LOGIN_BLOCK", 15*time.Minute),

		SandboxRuntime:     runtimeMode,
		SandboxImage:       env("AT_SANDBOX_IMAGE", "ai-terminal-sandbox:alpine"),
		SandboxNetwork:     network,
		SandboxMemory:      memory,
		SandboxCPUs:        envFloat("AT_SANDBOX_CPUS", 1.0),
		SandboxPidsLimit:   envInt64("AT_SANDBOX_PIDS", 256),
		SandboxIdleTimeout: envDuration("AT_SANDBOX_IDLE", 30*time.Minute),
		SandboxWorkspace:   workspace,
		RuntimeDir:         runtimeDir,
		ExecTimeout:        envDuration("AT_EXEC_TIMEOUT", 120*time.Second),
		OutputLimit:        envInt("AT_OUTPUT_LIMIT", 100000),
		MaxOutputBytes:     envInt64("AT_MAX_OUTPUT_BYTES", 4<<20),
		WorkspaceQuota:     envInt64("AT_WORKSPACE_QUOTA", 2<<30),
		PublicBaseURL:      publicURL,
		TrustedProxies:     trustedProxies,
	}

	if cfg.OutputLimit < 1024 {
		cfg.OutputLimit = 1024
	}
	if cfg.OutputLimit > 1<<20 {
		cfg.OutputLimit = 1 << 20
	}
	if cfg.MaxOutputBytes < 64<<10 {
		cfg.MaxOutputBytes = 64 << 10
	}
	if cfg.MaxOutputBytes > 64<<20 {
		cfg.MaxOutputBytes = 64 << 20
	}
	if cfg.ExecTimeout < time.Second {
		cfg.ExecTimeout = time.Second
	}
	if cfg.ExecTimeout > time.Hour {
		cfg.ExecTimeout = time.Hour
	}
	if cfg.SessionTTL < 5*time.Minute {
		cfg.SessionTTL = 5 * time.Minute
	}
	if cfg.SessionTTL > 30*24*time.Hour {
		cfg.SessionTTL = 30 * 24 * time.Hour
	}
	if math.IsNaN(cfg.SandboxCPUs) || math.IsInf(cfg.SandboxCPUs, 0) {
		return nil, fmt.Errorf("AT_SANDBOX_CPUS must be a finite number")
	}
	if cfg.SandboxCPUs < 0.01 {
		return nil, fmt.Errorf("AT_SANDBOX_CPUS must be at least 0.01")
	}
	if cfg.SandboxCPUs > 64 {
		return nil, fmt.Errorf("AT_SANDBOX_CPUS must not exceed 64")
	}
	if cfg.SandboxPidsLimit <= 0 {
		cfg.SandboxPidsLimit = 256
	}
	if cfg.SandboxPidsLimit > 65536 {
		return nil, fmt.Errorf("AT_SANDBOX_PIDS must not exceed 65536")
	}
	if cfg.WorkspaceQuota <= 0 {
		cfg.WorkspaceQuota = 2 << 30
	}
	if cfg.WorkspaceQuota < 64<<20 {
		cfg.WorkspaceQuota = 64 << 20
	}
	if cfg.WorkspaceQuota > 64<<30 {
		cfg.WorkspaceQuota = 64 << 30
	}
	if cfg.LoginMaxAttempts <= 0 {
		cfg.LoginMaxAttempts = 5
	}
	if cfg.LoginMaxAttempts > 1000 {
		cfg.LoginMaxAttempts = 1000
	}
	if cfg.LoginWindow <= 0 {
		cfg.LoginWindow = 15 * time.Minute
	}
	if cfg.LoginWindow > 24*time.Hour {
		cfg.LoginWindow = 24 * time.Hour
	}
	if cfg.LoginBlock <= 0 {
		cfg.LoginBlock = 15 * time.Minute
	}
	if cfg.LoginBlock > 24*time.Hour {
		cfg.LoginBlock = 24 * time.Hour
	}
	if cfg.SandboxIdleTimeout < 0 {
		return nil, fmt.Errorf("AT_SANDBOX_IDLE must not be negative")
	}
	if cfg.SandboxIdleTimeout > 7*24*time.Hour {
		cfg.SandboxIdleTimeout = 7 * 24 * time.Hour
	}
	return cfg, nil
}

// EnsureDirs creates the data, database, workspace and runtime directories.
func (c *Config) EnsureDirs() error {
	dirs := []struct {
		label string
		path  string
	}{
		{"data dir", c.DataDir},
		{"sandbox workspace", c.SandboxWorkspace},
		{"runtime dir", c.RuntimeDir},
	}
	if strings.TrimSpace(c.DBPath) != "" {
		dirs = append(dirs, struct {
			label string
			path  string
		}{"database dir", filepath.Dir(c.DBPath)})
	}
	for _, d := range dirs {
		if strings.TrimSpace(d.path) == "" {
			continue
		}
		if err := validateHostDir(d.label, d.path); err != nil {
			return err
		}
		mode := c.dirMode(d.label)
		if d.label == "database dir" && c.SandboxRuntime == "local" && filepath.Clean(d.path) != filepath.Clean(c.DataDir) {
			mode = 0o700
		}
		if err := os.MkdirAll(d.path, mode); err != nil {
			return fmt.Errorf("create %s %s: %w", d.label, d.path, err)
		}
		if err := restrictDir(d.path, c.DataDir, mode); err != nil {
			return fmt.Errorf("restrict %s %s: %w", d.label, d.path, err)
		}
	}
	return nil
}

func (c *Config) dirMode(label string) os.FileMode {
	if c.SandboxRuntime == "local" {
		switch label {
		case "data dir", "database dir":
			return 0o710
		case "sandbox workspace":
			return 0o770 | os.ModeSetgid
		case "runtime dir":
			return 0o750
		}
	}
	return 0o750
}

func validateHostDir(label, dir string) error {
	clean := canonicalHostPath(dir)
	if clean == string(filepath.Separator) {
		return fmt.Errorf("%s must not be the filesystem root", label)
	}
	// Shared system roots are only rejected as an exact path. Dedicated
	// subdirectories such as /home/app/ai-terminal remain valid.
	for _, root := range []string{"/root", "/home", "/tmp", "/var/tmp", "/var", "/opt", "/srv", "/mnt", "/media"} {
		if clean == filepath.Clean(root) {
			return fmt.Errorf("%s must not be %s", label, root)
		}
	}
	// World-writable temporary roots are not safe parents for control state:
	// another local user can pre-create or rename entries between checks.
	if !allowTmpData() {
		for _, shared := range []string{"/tmp", "/var/tmp"} {
			if pathContains(shared, clean) {
				return fmt.Errorf("%s must not be inside %s (set AT_ALLOW_TMP_DATA=1 to override)", label, shared)
			}
		}
	}
	// These are shared subdirectories owned by other services. A dedicated
	// application directory below them (for example /var/lib/ai-terminal) is
	// still allowed.
	for _, shared := range []string{
		"/var/lib", "/var/log", "/var/cache", "/var/spool", "/var/mail",
		"/var/backups", "/var/lib/docker", "/var/lib/containers", "/var/lib/systemd",
	} {
		if clean == shared {
			return fmt.Errorf("%s must not be the shared directory %s", label, shared)
		}
	}
	// A one-level path below /home is a user's home directory. Dedicated
	// application directories below it remain valid.
	if rel, err := filepath.Rel("/home", clean); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
		if !strings.Contains(rel, string(filepath.Separator)) {
			return fmt.Errorf("%s must not be a user home directory", label)
		}
	}
	for _, forbidden := range []string{"/etc", "/proc", "/sys", "/dev", "/boot", "/var/run", "/run", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/var/lib/docker", "/var/lib/containers", "/var/lib/systemd"} {
		if clean == forbidden || pathContains(forbidden, clean) {
			return fmt.Errorf("%s must not be inside %s", label, forbidden)
		}
	}
	return nil
}

// canonicalHostPath resolves symlinks in the longest existing prefix so a
// not-yet-created directory cannot hide a sensitive target behind a link.
func allowTmpData() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AT_ALLOW_TMP_DATA"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func canonicalHostPath(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
		cur = parent
	}
	return abs
}

func pathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func restrictDir(dir, dataDir string, mode os.FileMode) error {
	clean := filepath.Clean(dir)
	for _, shared := range []string{string(filepath.Separator), "/tmp", "/var/tmp", "/home", "/root", "/opt", "/var", os.TempDir()} {
		if clean == filepath.Clean(shared) {
			return nil
		}
	}
	info, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to chmod symbolic link %s", clean)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", clean)
	}
	// Only tighten directories owned by this application. Shared directories
	// outside the data root are left untouched; they must already be private.
	if pathContains(canonicalHostPath(dataDir), canonicalHostPath(clean)) {
		desired := mode.Perm() | (mode & os.ModeSetgid)
		if info.Mode().Perm()&0o007 == 0 {
			// Do not add world access to a directory that an operator already
			// created without it. Only group bits may be added for local mode.
			desired &^= 0o007
		}
		return os.Chmod(clean, desired)
	}
	// Local mode intentionally gives the sandbox group access to its workspace
	// and runtime directories even when they live outside the data root. Only
	// apply this to group-accessible modes; a custom 0700 database directory is
	// left untouched rather than chmod-ing a directory outside the data root.
	if mode&0o070 != 0 {
		return os.Chmod(clean, mode)
	}
	if info.Mode().Perm()&0o027 != 0 {
		return fmt.Errorf("directory %s is outside the data dir and is group-writable or world-accessible; move it under the data dir or set mode 0750", clean)
	}
	return nil
}

func validPublicHost(host string) bool {
	if host == "" || strings.ContainsAny(host, " \t\r\n;,\"'()/?#@\\*") || strings.Contains(host, "://") {
		return false
	}
	if strings.HasPrefix(host, "[") {
		end := strings.LastIndex(host, "]")
		if end <= 1 {
			return false
		}
		ipText := host[1:end]
		if net.ParseIP(ipText) == nil || !strings.Contains(ipText, ":") {
			return false
		}
		rest := host[end+1:]
		if rest == "" {
			return true
		}
		if !strings.HasPrefix(rest, ":") {
			return false
		}
		return validPublicPort(rest[1:])
	}
	if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ".") {
		return true
	}
	name := host
	if strings.Contains(host, ":") {
		h, port, err := net.SplitHostPort(host)
		if err != nil || !validPublicPort(port) {
			return false
		}
		name = h
		if ip := net.ParseIP(name); ip != nil && strings.Contains(name, ".") {
			return true
		}
	}
	if len(name) == 0 || len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
				return false
			}
		}
	}
	return true
}

func validPublicPort(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n <= 65535
}

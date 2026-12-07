package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

const (
	// DefaultID is the single sandbox managed by this build.
	DefaultID      = "default"
	containerName  = "ai-terminal-sandbox"
	networkSetting = "sandbox.network"
)

var (
	ErrDockerUnavailable = errors.New("docker is not available")
	ErrImageMissing      = errors.New("sandbox image not found; build it with deploy/install.sh")
)

// Status is a snapshot of sandbox state for the panel.
type Status struct {
	Available   bool   `json:"available"`
	DockerError string `json:"docker_error,omitempty"`
	ContainerID string `json:"container_id"`
	State       string `json:"state"`
	Running     bool   `json:"running"`
	Image       string `json:"image"`
	Network     string `json:"network"`
	CreatedAt   int64  `json:"created_at"`
	LastUsedAt  int64  `json:"last_used_at"`
	Workspace   string `json:"workspace"`
}

// Manager owns the Docker sandbox lifecycle.
type Manager struct {
	cfg   *config.Config
	store *db.Store
	cli   *client.Client
	dErr  error

	mu          sync.Mutex
	networkMode string
	lastUsed    time.Time
	active      int
	execSlots   chan struct{}

	sessMu   sync.Mutex
	sessions map[string]*shellSession
}

const (
	maxConcurrentExec = 16
	maxExecTimeout    = time.Hour
)

// New builds a manager and probes Docker connectivity.
func New(cfg *config.Config, store *db.Store) *Manager {
	m := &Manager{cfg: cfg, store: store, networkMode: cfg.SandboxNetwork}
	if v, err := store.GetSetting(networkSetting, cfg.SandboxNetwork); err == nil && strings.TrimSpace(v) != "" {
		m.networkMode = v
	}
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		m.dErr = err
		return m
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx); err != nil {
		m.dErr = err
		_ = cli.Close()
		return m
	}
	m.cli = cli
	return m
}

// Close releases the Docker client.
func (m *Manager) Close() error {
	if m.cli != nil {
		return m.cli.Close()
	}
	return nil
}

// Available reports whether Docker is reachable.
func (m *Manager) Available() bool { return m.cli != nil }

// Network returns the current network mode.
func (m *Manager) Network() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.networkMode
}

func (m *Manager) touch() {
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
}

func (m *Manager) beginActivity() {
	m.mu.Lock()
	m.active++
	m.lastUsed = time.Now()
	m.mu.Unlock()
}

func (m *Manager) endActivity() {
	m.mu.Lock()
	if m.active > 0 {
		m.active--
	}
	m.lastUsed = time.Now()
	m.mu.Unlock()
}

func (m *Manager) execSlot(ctx context.Context) (func(), error) {
	m.mu.Lock()
	if m.execSlots == nil {
		m.execSlots = make(chan struct{}, maxConcurrentExec)
	}
	slots := m.execSlots
	m.mu.Unlock()
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func clampExecTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	if d > maxExecTimeout {
		return maxExecTimeout
	}
	return d
}

func ensureHostDir(dir, label string) error {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return fmt.Errorf("create %s: %w", label, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat %s: %w", label, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symbolic link", label)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", label)
	}
	return nil
}

func (m *Manager) wipeRuntime() error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"jobs", "sessions", "transfers", "tmp"} {
		if err := root.RemoveAll(name); err != nil {
			return err
		}
		if err := root.MkdirAll(name, 0o777); err != nil {
			return err
		}
	}
	return nil
}

// Ensure makes sure the sandbox container exists and is running.
func (m *Manager) Ensure(ctx context.Context) (*db.SandboxMeta, error) {
	if m.cli == nil {
		if m.dErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrDockerUnavailable, m.dErr)
		}
		return nil, ErrDockerUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := ensureHostDir(m.cfg.SandboxWorkspace, "workspace"); err != nil {
		return nil, err
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}

	if _, _, err := m.cli.ImageInspectWithRaw(ctx, m.cfg.SandboxImage); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrImageMissing, m.cfg.SandboxImage)
	}

	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}

	if meta != nil && meta.ContainerID != "" {
		insp, err := m.cli.ContainerInspect(ctx, meta.ContainerID)
		if err == nil {
			if !m.hasRuntimeMount(&insp) {
				// An older container may lack the private runtime mount.
				_ = m.cli.ContainerRemove(ctx, meta.ContainerID, container.RemoveOptions{Force: true})
			} else if insp.State != nil && insp.State.Running {
				meta.Status = "running"
				meta.LastUsedAt = time.Now().Unix()
				_ = m.store.UpsertSandbox(meta)
				m.lastUsed = time.Now()
				return meta, nil
			} else if err := m.cli.ContainerStart(ctx, meta.ContainerID, container.StartOptions{}); err == nil {
				meta.Status = "running"
				meta.LastUsedAt = time.Now().Unix()
				_ = m.store.UpsertSandbox(meta)
				m.lastUsed = time.Now()
				return meta, nil
			}
		}
		// Stale reference: fall through and recreate.
	}

	id, err := m.createLocked(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	meta = &db.SandboxMeta{
		ID:          DefaultID,
		Image:       m.cfg.SandboxImage,
		NetworkMode: m.networkMode,
		ContainerID: id,
		Status:      "running",
		CreatedAt:   now,
		LastUsedAt:  now,
	}
	if err := m.store.UpsertSandbox(meta); err != nil {
		return nil, err
	}
	m.lastUsed = time.Now()
	return meta, nil
}

func (m *Manager) hasRuntimeMount(insp *container.InspectResponse) bool {
	if insp == nil {
		return false
	}
	for _, mount := range insp.Mounts {
		if mount.Destination == runtimeContainerDir && mount.Source == m.runtimeRootDir() {
			return true
		}
	}
	return false
}

func (m *Manager) createLocked(ctx context.Context) (string, error) {
	mem, err := parseMemory(m.cfg.SandboxMemory)
	if err != nil {
		return "", err
	}
	pids := m.cfg.SandboxPidsLimit
	hostCfg := &container.HostConfig{
		Binds: []string{
			fmt.Sprintf("%s:/workspace", m.cfg.SandboxWorkspace),
			fmt.Sprintf("%s:%s", m.runtimeRootDir(), runtimeContainerDir),
		},
		NetworkMode: container.NetworkMode(m.networkMode),
		CapDrop: []string{
			"ALL",
		},
		CapAdd: []string{
			"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "SETPCAP",
			"SETFCAP", "NET_BIND_SERVICE", "SYS_CHROOT",
		},
		SecurityOpt: []string{"no-new-privileges"},
		Resources: container.Resources{
			Memory:     mem,
			MemorySwap: mem,
			NanoCPUs:   int64(m.cfg.SandboxCPUs * 1e9),
			PidsLimit:  &pids,
			Ulimits: []*container.Ulimit{
				{Name: "nofile", Soft: 4096, Hard: 8192},
			},
		},
		LogConfig: container.LogConfig{
			Type:   "json-file",
			Config: map[string]string{"max-size": "10m", "max-file": "3"},
		},
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
	}
	cfg := &container.Config{
		Image:      m.cfg.SandboxImage,
		Cmd:        []string{"sleep", "infinity"},
		WorkingDir: "/workspace",
		Env:        []string{"HOME=/root", "TERM=xterm-256color"},
	}
	resp, err := m.cli.ContainerCreate(ctx, cfg, hostCfg, nil, nil, containerName)
	if err != nil {
		// Name conflict: remove and retry once.
		if strings.Contains(strings.ToLower(err.Error()), "conflict") {
			_ = m.removeByName(ctx)
			resp, err = m.cli.ContainerCreate(ctx, cfg, hostCfg, nil, nil, containerName)
		}
		if err != nil {
			return "", fmt.Errorf("create container: %w", err)
		}
	}
	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return "", fmt.Errorf("start container: %w", err)
	}
	return resp.ID, nil
}

func (m *Manager) removeByName(ctx context.Context) error {
	list, err := m.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("name", containerName))})
	if err != nil {
		return err
	}
	for _, c := range list {
		_ = m.cli.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
	}
	return nil
}

// Status returns the current sandbox status.
func (m *Manager) Status(ctx context.Context) Status {
	st := Status{
		Available: m.cli != nil,
		Image:     m.cfg.SandboxImage,
		Network:   m.Network(),
		Workspace: m.cfg.SandboxWorkspace,
	}
	if m.dErr != nil {
		st.DockerError = m.dErr.Error()
	}
	if m.cli == nil {
		return st
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta == nil {
		st.State = "absent"
		return st
	}
	st.ContainerID = meta.ContainerID
	st.CreatedAt = meta.CreatedAt
	st.LastUsedAt = meta.LastUsedAt
	if meta.ContainerID == "" {
		st.State = "absent"
		return st
	}
	insp, err := m.cli.ContainerInspect(ctx, meta.ContainerID)
	if err != nil {
		st.State = "absent"
		return st
	}
	if insp.State != nil {
		st.State = insp.State.Status
		st.Running = insp.State.Running
	}
	return st
}

// Reset recreates the sandbox, optionally wiping the workspace.
func (m *Manager) Reset(ctx context.Context, wipe bool) error {
	if m.cli == nil {
		return ErrDockerUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if meta, err := m.store.GetSandbox(DefaultID); err == nil && meta.ContainerID != "" {
		_ = m.cli.ContainerRemove(ctx, meta.ContainerID, container.RemoveOptions{Force: true})
	}
	_ = m.removeByName(ctx)
	_ = m.store.DeleteSandbox(DefaultID)

	if wipe {
		if err := wipeDir(m.cfg.SandboxWorkspace); err != nil {
			return err
		}
		if err := m.wipeRuntime(); err != nil {
			return err
		}
	}
	if err := ensureHostDir(m.cfg.SandboxWorkspace, "workspace"); err != nil {
		return err
	}

	id, err := m.createLocked(ctx)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	meta := &db.SandboxMeta{
		ID: DefaultID, Image: m.cfg.SandboxImage, NetworkMode: m.networkMode,
		ContainerID: id, Status: "running", CreatedAt: now, LastUsedAt: now,
	}
	return m.store.UpsertSandbox(meta)
}

// SetNetwork persists and applies a new network mode by recreating the container.
func (m *Manager) SetNetwork(ctx context.Context, mode string) error {
	mode = strings.TrimSpace(mode)
	if mode != "bridge" && mode != "none" {
		return fmt.Errorf("unsupported network mode %q", mode)
	}
	m.mu.Lock()
	previous := m.networkMode
	m.networkMode = mode
	m.mu.Unlock()
	if err := m.store.SetSetting(networkSetting, mode); err != nil {
		m.mu.Lock()
		m.networkMode = previous
		m.mu.Unlock()
		return err
	}
	if m.cli == nil {
		return nil
	}
	if err := m.Reset(ctx, false); err != nil {
		_ = m.store.SetSetting(networkSetting, previous)
		m.mu.Lock()
		m.networkMode = previous
		m.mu.Unlock()
		return err
	}
	return nil
}

func wipeDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func parseMemory(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToLower(s))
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
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid memory value %q", s)
	}
	return int64(n * float64(mult)), nil
}

// StartIdleReaper periodically stops the sandbox after it has been idle.
func (m *Manager) StartIdleReaper(ctx context.Context) {
	timeout := m.cfg.SandboxIdleTimeout
	if timeout <= 0 {
		return
	}
	interval := timeout / 2
	if interval < time.Minute {
		interval = time.Minute
	}
	if interval > 5*time.Minute {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.reapIdle(ctx, timeout)
			}
		}
	}()
}

func (m *Manager) reapIdle(ctx context.Context, timeout time.Duration) {
	if m.cli == nil {
		return
	}
	m.mu.Lock()
	last := m.lastUsed
	m.mu.Unlock()

	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta == nil || meta.ContainerID == "" {
		return
	}
	if last.IsZero() && meta.LastUsedAt > 0 {
		last = time.Unix(meta.LastUsedAt, 0)
	}
	if last.IsZero() || time.Since(last) < timeout {
		return
	}
	m.mu.Lock()
	active := m.active
	m.mu.Unlock()
	if active > 0 {
		return
	}
	if running, err := m.store.CountRunningJobs(); err != nil || running > 0 {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_ = m.cli.ContainerStop(stopCtx, meta.ContainerID, container.StopOptions{})
	meta.Status = "stopped"
	_ = m.store.UpsertSandbox(meta)
}

// imageExists is used by the panel to show a friendly hint.
func (m *Manager) ImageExists(ctx context.Context) bool {
	if m.cli == nil {
		return false
	}
	_, _, err := m.cli.ImageInspectWithRaw(ctx, m.cfg.SandboxImage)
	return err == nil
}

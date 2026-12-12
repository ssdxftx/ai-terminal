package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

const (
	// DefaultID is the single sandbox managed by this build.
	DefaultID      = "default"
	containerName  = "ai-terminal-sandbox"
	networkSetting = "sandbox.network"
	managedLabel   = "ai-terminal.managed"
	instanceLabel  = "ai-terminal.instance"
	localID        = "local"

	// NetworkSettingKey is the settings key that stores the sandbox network mode.
	NetworkSettingKey = networkSetting
)

var (
	ErrDockerUnavailable = errors.New("docker is not available")
	ErrImageMissing      = errors.New("sandbox image not found; build it with deploy/install.sh")
	ErrSandboxNotRunning = errors.New("sandbox is not running")
)

// Status is a snapshot of sandbox state for the panel.
type Status struct {
	Available   bool   `json:"available"`
	Runtime     string `json:"runtime"`
	DockerError string `json:"docker_error,omitempty"`
	ContainerID string `json:"container_id,omitempty"`
	State       string `json:"state"`
	Running     bool   `json:"running"`
	Image       string `json:"image"`
	Network     string `json:"network"`
	CreatedAt   int64  `json:"created_at"`
	LastUsedAt  int64  `json:"last_used_at"`
	Workspace   string `json:"workspace,omitempty"`
}

// Manager owns the Docker sandbox lifecycle.
type Manager struct {
	cfg         *config.Config
	store       *db.Store
	instanceID  string
	runtimeMode string
	cli         atomic.Pointer[client.Client]
	dErr        error

	mu                     sync.Mutex
	dockerMu               sync.Mutex
	dockerRetryAt          time.Time
	jobQuotaMu             sync.Mutex
	jobStorageMu           sync.Mutex
	jobStorage             map[string]int64
	jobStorageOwner        map[string]int64
	jobStorageUserReserved map[int64]int64
	jobStorageReserved     int64
	archiveMu              sync.Mutex
	archiveReserved        int64
	archiveActive          int
	ensureMu               sync.Mutex
	adminOpMu              sync.Mutex
	lifecycle              sync.RWMutex
	secretMu               sync.Mutex
	secretValue            string
	secretAt               time.Time
	secretValid            bool
	accessMu               sync.Mutex
	accessEnabled          bool
	accessMaxTTL           time.Duration
	accessAt               time.Time
	accessValid            bool
	networkMode            string
	lastUsed               time.Time
	lastPersisted          time.Time
	active                 int
	execSlots              chan struct{}

	sessMu     sync.Mutex
	sessInitMu sync.Mutex
	sessions   map[string]*shellSession

	localProcMu sync.Mutex
	localProcs  map[int]struct{}

	localRunner   []string
	localEnvPath  string
	localUID      int
	localGID      int
	localGroups   []int
	localStatsMu  sync.Mutex
	localCPU      uint64
	localCPUTime  time.Time
	localDirsMu   sync.Mutex
	localDirsDone bool
	localDirsErr  error

	quotaScanMu   sync.Mutex
	quotaMu       sync.Mutex
	quotaUsage    int64
	quotaAt       time.Time
	quotaValid    bool
	quotaReserved int64

	workspaceReady atomic.Bool
	runtimeReady   atomic.Bool
	imageMu        sync.Mutex
	imageChecked   time.Time
	imageOK        bool
}

const (
	maxConcurrentExec = 16
	maxExecTimeout    = time.Hour
)

func instanceIDFor(dataDir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(dataDir)))
	return hex.EncodeToString(sum[:6])
}

func (m *Manager) sandboxName() string {
	if m.instanceID == "" {
		return containerName
	}
	return containerName + "-" + m.instanceID
}

// New builds a manager and probes Docker connectivity.
func New(cfg *config.Config, store *db.Store) *Manager {
	mode := strings.TrimSpace(cfg.SandboxNetwork)
	if mode != "bridge" && mode != "none" {
		mode = "none"
	}
	m := &Manager{cfg: cfg, store: store, instanceID: instanceIDFor(cfg.DataDir), networkMode: mode, runtimeMode: cfg.SandboxRuntime}
	if m.runtimeMode == "" {
		m.runtimeMode = "docker"
	}
	if v, err := store.GetSetting(networkSetting, mode); err == nil {
		if v = strings.TrimSpace(v); v == "bridge" || v == "none" {
			m.networkMode = v
		}
	}
	if m.runtimeMode == "local" {
		// Local mode runs inside the application container. It cannot enforce
		// a private network namespace without extra privileges, so report the
		// effective state honestly.
		m.networkMode = "bridge"
		m.configureLocalRunner()
		return m
	}
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		m.setDockerErr(err)
		return m
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx); err != nil {
		m.setDockerErr(err)
		m.dockerRetryAt = time.Now().Add(5 * time.Second)
		_ = cli.Close()
		return m
	}
	m.cli.Store(cli)
	return m
}

func (m *Manager) docker() *client.Client { return m.cli.Load() }

// isLocal reports whether commands run directly in this process namespace
// instead of a managed Docker container.
func (m *Manager) isLocal() bool { return m.runtimeMode == "local" }

// configureLocalRunner selects the unprivileged user used for local commands.
// The control process may keep root so commands cannot read its environment,
// /proc entries or the SQLite database. A non-root control process cannot drop
// privileges further; in that case commands share the server UID.
func (m *Manager) configureLocalRunner() {
	if os.Geteuid() != 0 {
		return
	}
	su, err := exec.LookPath("su-exec")
	if err != nil {
		return
	}
	u, err := user.Lookup("sandbox")
	if err != nil {
		return
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil || uid <= 0 || uid == os.Geteuid() {
		return
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil || gid <= 0 {
		return
	}
	envPath, err := exec.LookPath("env")
	if err != nil {
		return
	}
	m.localRunner = []string{su, "sandbox"}
	m.localEnvPath = envPath
	m.localUID = uid
	m.localGID = gid
	m.localGroups = []int{gid}
	if ids, err := u.GroupIds(); err == nil {
		for _, raw := range ids {
			if extra, err := strconv.Atoi(raw); err == nil && extra > 0 && extra != gid {
				m.localGroups = append(m.localGroups, extra)
			}
		}
	}
}

// LocalDropsPrivileges reports whether local commands run under a separate UID.
func (m *Manager) LocalDropsPrivileges() bool { return len(m.localRunner) > 0 }

// LocalCommandUser returns the local command user, or an empty string when
// commands share the control process UID.
func (m *Manager) LocalCommandUser() string {
	if len(m.localRunner) > 1 {
		return m.localRunner[1]
	}
	return ""
}

// LocalSandboxIDs returns the UID and GID used for local commands. Zero values
// mean commands share the control process identity.
func (m *Manager) LocalSandboxIDs() (int, int) {
	return m.localUID, m.localGID
}

// LocalSandboxGroups returns the sandbox user's primary and supplementary
// group IDs. It is used to detect accidental Docker socket exposure.
func (m *Manager) LocalSandboxGroups() []int {
	return m.localGroups
}

// Runtime returns the selected sandbox runtime ("docker" or "local").
func (m *Manager) Runtime() string { return m.runtimeMode }

// runtimeExecDir is the runtime directory as seen by commands. Docker mounts
// it at a fixed path; local mode uses the host path directly.
func (m *Manager) runtimeExecDir() string {
	if m.isLocal() {
		return m.runtimeRootDir()
	}
	return runtimeContainerDir
}

// workspaceExecDir is the workspace directory as seen by commands.
func (m *Manager) workspaceExecDir() string {
	if m.isLocal() {
		return m.workspacePath()
	}
	return "/workspace"
}

func (m *Manager) dockerErr() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dErr
}

func (m *Manager) setDockerErr(err error) {
	m.mu.Lock()
	m.dErr = err
	m.mu.Unlock()
}

// ensureDocker lazily reconnects after a failed startup probe. Reconnection is
// serialized and rate-limited so a permanently unavailable daemon does not
// slow every request.
func (m *Manager) ensureDocker(ctx context.Context) error {
	if m.isLocal() || m.docker() != nil {
		return nil
	}
	m.dockerMu.Lock()
	defer m.dockerMu.Unlock()
	if m.docker() != nil {
		return nil
	}
	if !m.dockerRetryAt.IsZero() && time.Now().Before(m.dockerRetryAt) {
		if err := m.dockerErr(); err != nil {
			return fmt.Errorf("%w: %v", ErrDockerUnavailable, err)
		}
		return ErrDockerUnavailable
	}
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		m.setDockerErr(err)
		m.dockerRetryAt = time.Now().Add(5 * time.Second)
		return fmt.Errorf("%w: %v", ErrDockerUnavailable, err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(pingCtx); err != nil {
		_ = cli.Close()
		m.setDockerErr(err)
		m.dockerRetryAt = time.Now().Add(5 * time.Second)
		return fmt.Errorf("%w: %v", ErrDockerUnavailable, err)
	}
	old := m.cli.Swap(cli)
	if old != nil {
		_ = old.Close()
	}
	m.setDockerErr(nil)
	m.dockerRetryAt = time.Time{}
	return nil
}

// Close releases the Docker client.
// LockAdminOps serializes destructive container operations (reset, network
// changes) across HTTP and MCP callers. The returned function unlocks it.
func (m *Manager) LockAdminOps() func() {
	m.adminOpMu.Lock()
	return m.adminOpMu.Unlock
}

func (m *Manager) Close() error {
	m.dockerMu.Lock()
	defer m.dockerMu.Unlock()
	if cli := m.cli.Swap(nil); cli != nil {
		return cli.Close()
	}
	return nil
}

// Available reports whether the selected runtime is usable.
func (m *Manager) Available() bool { return m.isLocal() || m.docker() != nil }

// UsesUserns reports whether Docker is running rootless or with userns-remap.
func (m *Manager) UsesUserns(ctx context.Context) bool {
	if m.isLocal() || m.docker() == nil {
		return false
	}
	info, err := m.docker().Info(ctx)
	if err != nil {
		return false
	}
	for _, opt := range info.SecurityOptions {
		if strings.Contains(opt, "name=userns") || strings.Contains(opt, "name=rootless") {
			return true
		}
	}
	return false
}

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

func (m *Manager) ensureWorkspaceDir() error {
	dir := m.cfg.SandboxWorkspace
	perm := m.workspaceDirPerm()
	if err := os.MkdirAll(dir, perm.Perm()); err != nil {
		return fmt.Errorf("create workspace: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat workspace: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("workspace must not be a symbolic link")
	}
	if !info.IsDir() {
		return errors.New("workspace is not a directory")
	}
	if m.isLocal() && os.Geteuid() == 0 && m.localUID > 0 {
		if err := os.Chown(dir, m.localUID, m.localGID); err != nil {
			return fmt.Errorf("chown workspace: %w", err)
		}
	}
	if err := os.Chmod(dir, perm); err != nil {
		return fmt.Errorf("chmod workspace: %w", err)
	}
	return nil
}

func (m *Manager) wipeRuntime(ctx context.Context) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"jobs", "sessions", "transfers", "tmp"} {
		if err := removeAllContext(ctx, root, name); err != nil {
			return err
		}
		if err := root.MkdirAll(name, m.runtimeSubdirPerm(name).Perm()); err != nil {
			return err
		}
		if err := m.prepareRuntimeSubdir(root, name, m.runtimeSubdirPerm(name)); err != nil {
			return err
		}
	}
	return nil
}

// Ensure makes sure the sandbox container exists and is running. It records
// activity because callers are user operations.
func (m *Manager) Ensure(ctx context.Context) (*db.SandboxMeta, error) {
	return m.ensure(ctx, true)
}

// ensure is Ensure with an explicit activity flag. Read-only monitoring uses
// touch=false so polling metrics cannot keep an idle sandbox alive.
func (m *Manager) ensure(ctx context.Context, touch bool) (*db.SandboxMeta, error) {
	if m.isLocal() {
		return m.ensureLocal(ctx, touch)
	}
	if err := m.ensureDocker(ctx); err != nil {
		return nil, err
	}
	m.ensureMu.Lock()
	defer m.ensureMu.Unlock()
	m.mu.Lock()
	network := m.networkMode
	m.mu.Unlock()

	if err := m.ensureWorkspaceDir(); err != nil {
		return nil, err
	}
	m.workspaceReady.Store(true)
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}

	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}

	if meta == nil || meta.ContainerID == "" {
		if !touch {
			return nil, ErrSandboxNotRunning
		}
	} else {
		insp, err := m.docker().ContainerInspect(ctx, meta.ContainerID)
		if err != nil && !errdefs.IsNotFound(err) {
			// A transient Docker error is not evidence that the container is
			// gone. Recreating it here would kill a live sandbox.
			return nil, fmt.Errorf("inspect sandbox container: %w", err)
		}
		if errdefs.IsNotFound(err) {
			if !touch {
				return nil, ErrSandboxNotRunning
			}
		} else {
			if !m.hasRequiredMounts(&insp) {
				if !touch {
					return nil, ErrSandboxNotRunning
				}
				// An older container may lack the private runtime mount.
				_ = m.docker().ContainerRemove(ctx, meta.ContainerID, container.RemoveOptions{Force: true})
			} else if insp.State != nil && insp.State.Running {
				return m.markRunning(meta, touch), nil
			} else if !touch {
				return nil, ErrSandboxNotRunning
			} else if err := m.docker().ContainerStart(ctx, meta.ContainerID, container.StartOptions{}); err == nil {
				return m.markRunning(meta, touch), nil
			} else if !errdefs.IsNotFound(err) {
				return nil, fmt.Errorf("start sandbox container: %w", err)
			}
		}
		// The container is confirmed missing (or was just removed); recreate.
	}

	id, err := m.createLocked(ctx, network)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	meta = &db.SandboxMeta{
		ID:          DefaultID,
		Image:       m.cfg.SandboxImage,
		NetworkMode: network,
		ContainerID: id,
		Status:      "running",
		CreatedAt:   now,
		LastUsedAt:  now,
	}
	if err := m.store.UpsertSandbox(meta); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
	return meta, nil
}

func (m *Manager) markRunning(meta *db.SandboxMeta, touch bool) *db.SandboxMeta {
	changed := meta.Status != "running"
	meta.Status = "running"
	if touch {
		now := time.Now()
		meta.LastUsedAt = now.Unix()
		m.mu.Lock()
		m.lastUsed = now
		// Persisting every command would serialize on the single SQLite
		// connection. The in-memory timestamp drives the idle reaper while the
		// persisted one is only a restart fallback, so a coarse interval is
		// enough.
		if changed || m.lastPersisted.IsZero() || now.Sub(m.lastPersisted) >= 30*time.Second {
			m.lastPersisted = now
			changed = true
		}
		m.mu.Unlock()
	}
	if changed {
		_ = m.store.UpsertSandbox(meta)
	}
	return meta
}

func (m *Manager) checkContainerWorkspaceMounts(ctx context.Context, containerID string) error {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	out, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", "cat /proc/self/mountinfo"})
	if err != nil {
		return fmt.Errorf("inspect sandbox mounts: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("inspect sandbox mounts: exit %d", code)
	}
	if nested := nestedMountTargets([]byte(out), "/workspace"); len(nested) > 0 {
		return fmt.Errorf("sandbox workspace contains nested mounts: %s", strings.Join(nested, ", "))
	}
	return nil
}

func (m *Manager) hasRequiredMounts(insp *container.InspectResponse) bool {
	if insp == nil {
		return false
	}
	wantWorkspace := canonicalMountPath(m.cfg.SandboxWorkspace)
	wantRuntime := canonicalMountPath(m.runtimeRootDir())
	wantTransfers := filepath.Join(wantRuntime, "transfers")
	workspaceOK := false
	runtimeOK := false
	transfersOK := false
	for _, mount := range insp.Mounts {
		source := canonicalMountPath(mount.Source)
		switch mount.Destination {
		case "/workspace":
			workspaceOK = source == wantWorkspace && mount.RW
		case runtimeContainerDir:
			runtimeOK = source == wantRuntime && mount.RW
		case runtimeContainerDir + "/transfers":
			// Older containers only had the writable runtime root. Recreate
			// them so generated archives stay read-only inside the sandbox.
			transfersOK = source == wantTransfers && !mount.RW
		}
	}
	return workspaceOK && runtimeOK && transfersOK
}

func (m *Manager) ensureImage(ctx context.Context) error {
	if _, _, err := m.docker().ImageInspectWithRaw(ctx, m.cfg.SandboxImage); err != nil {
		return fmt.Errorf("%w: %s", ErrImageMissing, m.cfg.SandboxImage)
	}
	return nil
}

func (m *Manager) createLocked(ctx context.Context, network string) (string, error) {
	return m.createLockedNamed(ctx, network, m.sandboxName(), true)
}

func (m *Manager) createLockedNamed(ctx context.Context, network, name string, replaceManaged bool) (string, error) {
	if err := m.ensureImage(ctx); err != nil {
		return "", err
	}
	mem, err := parseMemory(m.cfg.SandboxMemory)
	if err != nil {
		return "", err
	}
	if mem < 16<<20 {
		return "", errors.New("sandbox memory must be at least 16 MiB")
	}
	nanoCPUs := int64(m.cfg.SandboxCPUs * 1e9)
	if nanoCPUs < int64(0.01*1e9) {
		return "", errors.New("sandbox CPU limit must be at least 0.01")
	}
	pids := m.cfg.SandboxPidsLimit
	if network != "bridge" && network != "none" {
		network = "none"
	}
	hostCfg := &container.HostConfig{
		Binds: []string{
			fmt.Sprintf("%s:/workspace", m.cfg.SandboxWorkspace),
			fmt.Sprintf("%s:%s", m.runtimeRootDir(), runtimeContainerDir),
			fmt.Sprintf("%s:%s:ro", filepath.Join(m.runtimeRootDir(), "transfers"), runtimeContainerDir+"/transfers"),
		},
		NetworkMode: container.NetworkMode(network),
		CapDrop: []string{
			"ALL",
		},
		// SETFCAP is omitted so the container cannot write file capabilities
		// onto the host bind mount. FSETID is also omitted as defense in
		// depth, but root-owned setuid bits are still possible under rootful
		// Docker; production deployments must use userns-remap/rootless
		// Docker or a nosuid mount for the data directory.
		CapAdd: []string{
			"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "SETGID", "SETUID", "SETPCAP",
			"NET_BIND_SERVICE", "SYS_CHROOT",
		},
		SecurityOpt: []string{"no-new-privileges"},
		Resources: container.Resources{
			Memory:     mem,
			MemorySwap: mem,
			NanoCPUs:   nanoCPUs,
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
		Labels:     map[string]string{managedLabel: "true", instanceLabel: m.instanceID},
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("container name is empty")
	}
	resp, err := m.docker().ContainerCreate(ctx, cfg, hostCfg, nil, nil, name)
	if err != nil {
		if replaceManaged && strings.Contains(strings.ToLower(err.Error()), "conflict") {
			// Name conflict during normal Ensure: remove only our managed
			// container and retry once. Reset uses a temporary name so it can
			// preserve the old container until the replacement is running.
			if rerr := m.removeByName(ctx); rerr != nil {
				return "", rerr
			}
			resp, err = m.docker().ContainerCreate(ctx, cfg, hostCfg, nil, nil, name)
		}
		if err != nil {
			return "", fmt.Errorf("create container: %w", err)
		}
	}
	if err := m.docker().ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true})
		return "", fmt.Errorf("start container: %w", err)
	}
	if err := m.checkContainerWorkspaceMounts(ctx, resp.ID); err != nil {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true})
		return "", err
	}
	return resp.ID, nil
}

func (m *Manager) removeByName(ctx context.Context) error {
	args := []filters.KeyValuePair{filters.Arg("label", managedLabel+"=true")}
	if m.instanceID != "" {
		args = append(args, filters.Arg("label", instanceLabel+"="+m.instanceID))
	}
	list, err := m.docker().ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(args...),
	})
	if err != nil {
		return err
	}
	for _, c := range list {
		_ = m.docker().ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
	}
	// Refuse to delete an unmanaged container that happens to use our name.
	all, err := m.docker().ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return err
	}
	ours := m.sandboxName()
	for _, c := range all {
		for _, name := range c.Names {
			if strings.TrimPrefix(name, "/") != ours {
				continue
			}
			if c.Labels[managedLabel] == "true" && c.Labels[instanceLabel] == m.instanceID {
				continue
			}
			return fmt.Errorf("container name %s is used by another container %s; remove it manually", ours, c.ID)
		}
	}
	return nil
}

func (m *Manager) managedContainer(c container.Summary) bool {
	return c.Labels[managedLabel] == "true" && c.Labels[instanceLabel] == m.instanceID
}

func (m *Manager) containerByName(ctx context.Context, name string) (*container.Summary, error) {
	list, err := m.docker().ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	for i := range list {
		for _, candidate := range list[i].Names {
			if strings.TrimPrefix(candidate, "/") == name {
				return &list[i], nil
			}
		}
	}
	return nil, nil
}

func (m *Manager) removeManagedExcept(ctx context.Context, keepID string) {
	args := []filters.KeyValuePair{filters.Arg("label", managedLabel+"=true")}
	if m.instanceID != "" {
		args = append(args, filters.Arg("label", instanceLabel+"="+m.instanceID))
	}
	list, err := m.docker().ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(args...),
	})
	if err != nil {
		return
	}
	for _, c := range list {
		if c.ID == keepID || c.ID == "" {
			continue
		}
		_ = m.docker().ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
	}
}

// Status returns the current sandbox status.
func (m *Manager) Status(ctx context.Context) Status {
	if m.isLocal() {
		return m.localStatus(ctx)
	}
	// Recover a client that was unavailable at startup so the panel reflects
	// Docker coming back without waiting for the next tool call.
	_ = m.ensureDocker(ctx)
	st := Status{
		Available: m.docker() != nil,
		Runtime:   m.runtimeMode,
		Image:     m.cfg.SandboxImage,
		Network:   m.Network(),
		Workspace: m.cfg.SandboxWorkspace,
	}
	if err := m.dockerErr(); err != nil {
		st.DockerError = err.Error()
	}
	if m.docker() == nil {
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
	insp, err := m.docker().ContainerInspect(ctx, meta.ContainerID)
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
	if m.isLocal() {
		return m.resetLocal(ctx, wipe)
	}
	if err := m.ensureDocker(ctx); err != nil {
		return err
	}
	// Validate every value needed to create the replacement before touching
	// the current container. A bad memory value or missing image must never
	// destroy live state.
	if err := m.ensureImage(ctx); err != nil {
		return err
	}
	if _, err := parseMemory(m.cfg.SandboxMemory); err != nil {
		return err
	}
	if err := m.ensureWorkspaceDir(); err != nil {
		return err
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		return err
	}
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	m.mu.Lock()
	network := m.networkMode
	m.mu.Unlock()

	oldMeta, _ := m.store.GetSandbox(DefaultID)
	suffix, err := randomToken(4)
	if err != nil {
		return err
	}
	canonical := m.sandboxName()
	temporary := canonical + "-new-" + suffix
	newID, err := m.createLockedNamed(ctx, network, temporary, false)
	if err != nil {
		return err
	}
	removeNew := func() {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), newID, container.RemoveOptions{Force: true})
	}

	// The canonical name belongs to the old container. Refuse to replace an
	// unmanaged container, then move the old one aside so the new container
	// can take its name without ever leaving the service without a container.
	oldCanonical, err := m.containerByName(ctx, canonical)
	if err != nil {
		removeNew()
		return err
	}
	if oldCanonical != nil && !m.managedContainer(*oldCanonical) {
		removeNew()
		return fmt.Errorf("container name %s is used by another container %s; remove it manually", canonical, oldCanonical.ID)
	}
	oldTemporary := ""
	if oldCanonical != nil && oldCanonical.ID != newID {
		oldTemporary = canonical + "-old-" + suffix
		if err := m.docker().ContainerRename(ctx, oldCanonical.ID, oldTemporary); err != nil {
			removeNew()
			return fmt.Errorf("move old container aside: %w", err)
		}
	}
	if err := m.docker().ContainerRename(ctx, newID, canonical); err != nil {
		if oldTemporary != "" && oldCanonical != nil {
			_ = m.docker().ContainerRename(context.WithoutCancel(ctx), oldCanonical.ID, canonical)
		}
		removeNew()
		return fmt.Errorf("rename replacement container: %w", err)
	}

	if oldCanonical != nil && oldCanonical.ID != newID {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), oldCanonical.ID, container.RemoveOptions{Force: true})
	}
	if oldMeta != nil && oldMeta.ContainerID != "" && oldMeta.ContainerID != newID {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), oldMeta.ContainerID, container.RemoveOptions{Force: true})
	}
	m.removeManagedExcept(ctx, newID)

	now := time.Now().Unix()
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
	meta := &db.SandboxMeta{
		ID: DefaultID, Image: m.cfg.SandboxImage, NetworkMode: network,
		ContainerID: newID, Status: "running", CreatedAt: now, LastUsedAt: now,
	}
	if err := m.store.UpsertSandbox(meta); err != nil {
		return err
	}
	if err := m.resetRuntimeState(ctx); err != nil {
		return err
	}
	if err := m.resetTransfers(ctx); err != nil {
		return err
	}
	if wipe {
		if err := m.ensureWorkspaceDir(); err != nil {
			return err
		}
		if err := wipeWorkspace(ctx, m.cfg.SandboxWorkspace); err != nil {
			return err
		}
		if err := m.wipeRuntime(ctx); err != nil {
			return err
		}
		m.invalidateWorkspaceUsage()
	}
	return nil
}

// resetRuntimeState clears control state that belonged to the previous
// container. Persistent shells are gone after a reset, and abandoned running
// jobs must not keep the idle reaper disabled.
func (m *Manager) resetRuntimeState(ctx context.Context) error {
	// Serialize with session creation and orphan cleanup so a reset cannot
	// remove a directory while ExecSession is still writing its owner/script.
	m.sessInitMu.Lock()
	defer m.sessInitMu.Unlock()
	now := time.Now().Unix()
	if _, err := m.store.FailRunningJobs(DefaultID, -1, now); err != nil {
		return err
	}
	if err := m.store.DeleteAllSessionOwners(); err != nil {
		return err
	}
	m.sessMu.Lock()
	oldSessions := m.sessions
	m.sessions = make(map[string]*shellSession)
	m.sessMu.Unlock()
	for _, s := range oldSessions {
		s.markClosed()
	}

	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"sessions", "jobs"} {
		if err := removeAllContext(ctx, root, name); err != nil {
			return err
		}
		if err := root.MkdirAll(name, m.runtimeSubdirPerm(name).Perm()); err != nil {
			return err
		}
		if err := m.prepareRuntimeSubdir(root, name, m.runtimeSubdirPerm(name)); err != nil {
			return err
		}
	}
	m.resetJobStorage()
	return nil
}

// resetTransfers invalidates archives created before a reset. A signed
// download URL must not keep serving a snapshot of the previous sandbox.
func (m *Manager) resetTransfers(ctx context.Context) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	if err := removeAllContext(ctx, root, "transfers"); err != nil {
		return err
	}
	if err := root.MkdirAll("transfers", m.runtimeSubdirPerm("transfers")); err != nil {
		return err
	}
	return m.prepareRuntimeSubdir(root, "transfers", m.runtimeSubdirPerm("transfers"))
}

// ApplyNetwork changes the in-memory network mode and recreates the container.
// It does not write the database; callers that need persistence use SetNetwork
// or update the settings transaction themselves.
func (m *Manager) ApplyNetwork(ctx context.Context, mode string) error {
	mode = strings.TrimSpace(mode)
	if mode != "bridge" && mode != "none" {
		return fmt.Errorf("unsupported network mode %q", mode)
	}
	if m.isLocal() {
		if mode != "bridge" {
			return errors.New("local runtime cannot disable the container network; use Docker mode for network isolation")
		}
		m.mu.Lock()
		m.networkMode = "bridge"
		m.mu.Unlock()
		return nil
	}
	if err := m.ensureDocker(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	previous := m.networkMode
	same := previous == mode
	m.networkMode = mode
	m.mu.Unlock()
	if same {
		matched, err := m.networkMatches(ctx, mode)
		if err != nil {
			return err
		}
		if matched {
			return nil
		}
	}
	if err := m.ensureDocker(ctx); err != nil {
		return err
	}
	if err := m.Reset(ctx, false); err != nil {
		m.mu.Lock()
		m.networkMode = previous
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *Manager) networkMatches(ctx context.Context, mode string) (bool, error) {
	if m.isLocal() {
		return m.Network() == mode, nil
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	if m.docker() == nil {
		return false, ErrDockerUnavailable
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta.ContainerID == "" {
		_, err := m.Ensure(ctx)
		return err == nil, err
	}
	insp, err := m.docker().ContainerInspect(ctx, meta.ContainerID)
	if errdefs.IsNotFound(err) {
		_, err := m.Ensure(ctx)
		return err == nil, err
	}
	if err != nil {
		return false, fmt.Errorf("inspect sandbox container: %w", err)
	}
	if insp.HostConfig == nil {
		return false, errors.New("sandbox container has no host config; recreate it")
	}
	return string(insp.HostConfig.NetworkMode) == mode, nil
}

// SetNetwork persists and applies a new network mode by recreating the container.
func (m *Manager) SetNetwork(ctx context.Context, mode string) error {
	mode = strings.TrimSpace(mode)
	if mode != "bridge" && mode != "none" {
		return fmt.Errorf("unsupported network mode %q", mode)
	}
	m.mu.Lock()
	previous := m.networkMode
	m.mu.Unlock()
	if previous == mode {
		if err := m.ApplyNetwork(ctx, mode); err != nil {
			return err
		}
		stored, _ := m.store.GetSetting(networkSetting, "")
		if strings.TrimSpace(stored) != mode {
			return m.store.SetSetting(networkSetting, mode)
		}
		return nil
	}
	if err := m.ApplyNetwork(ctx, mode); err != nil {
		return err
	}
	if err := m.store.SetSetting(networkSetting, mode); err != nil {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		_ = m.ApplyNetwork(rollbackCtx, previous)
		cancel()
		return err
	}
	return nil
}

func wipeWorkspace(ctx context.Context, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	rootInfo, err := root.Lstat(".")
	if err != nil {
		return err
	}
	mounts, err := mountPointsChecked()
	if err != nil {
		return fmt.Errorf("read mount table: %w", err)
	}
	canonicalRoot := canonicalMountPath(root.Name())
	// Delete in bounded batches. Reading every entry at once lets a workspace
	// with millions of files exhaust the control process.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, err := root.Open(".")
		if err != nil {
			return err
		}
		entries, readErr := d.ReadDir(256)
		closeErr := d.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(entries) == 0 {
			return nil
		}
		removed := 0
		skipped := 0
		for _, e := range entries {
			info, ierr := e.Info()
			if ierr != nil {
				return ierr
			}
			// Never follow a workspace entry into a nested mount. A wipe must
			// only clear the workspace filesystem itself.
			if !sameDevice(rootInfo, info) {
				skipped++
				continue
			}
			if err := removeAllContextMountsCanonical(ctx, root, e.Name(), mounts, canonicalRoot); err != nil {
				if errors.Is(err, ErrCrossDevice) {
					skipped++
					continue
				}
				return err
			}
			removed++
		}
		if removed == 0 {
			// The directory is non-empty but every remaining entry is a mount
			// point or otherwise outside this filesystem. Returning success is
			// safe and prevents an unbounded spin while holding the lifecycle
			// lock. Tell the caller explicitly that entries were skipped.
			if skipped > 0 {
				return fmt.Errorf("%w: %d mount point(s) were left in place", ErrCrossDevice, skipped)
			}
			return nil
		}
	}
}

func parseMemory(s string) (int64, error) {
	return config.ParseMemory(s)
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
	if m.isLocal() || m.docker() == nil {
		return
	}
	// The reaper takes the exclusive lifecycle lock so it cannot race a
	// concurrent Ensure that is recreating the container.
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()

	m.mu.Lock()
	last := m.lastUsed
	active := m.active
	m.mu.Unlock()

	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil || meta == nil || meta.ContainerID == "" {
		return
	}
	// Preserve the persisted timestamp fallback across process restarts.
	if last.IsZero() && meta.LastUsedAt > 0 {
		last = time.Unix(meta.LastUsedAt, 0)
	}
	if last.IsZero() || time.Since(last) < timeout || active > 0 {
		return
	}
	if running, err := m.store.CountRunningJobs(); err != nil || running > 0 {
		return
	}
	if m.hasLiveSessions(timeout) {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := m.docker().ContainerStop(stopCtx, meta.ContainerID, container.StopOptions{}); err != nil {
		return
	}
	meta.Status = "stopped"
	_ = m.store.UpsertSandbox(meta)
}

// hasLiveSessions reports whether a persistent shell is still registered.
// Stopping the container would discard cd/export/background state even though
// the session was designed to survive between commands.
func (m *Manager) hasLiveSessions(idleTimeout time.Duration) bool {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	now := time.Now()
	for _, s := range m.sessions {
		if s.isClosed() {
			continue
		}
		// A session that has not run a command within the idle window must not
		// pin the container forever. Its runtime directory remains, so a later
		// command can restart the shell after the container is recreated.
		if idleTimeout <= 0 || s.idleFor(now) < idleTimeout {
			return true
		}
	}
	return false
}

// imageExists is used by the panel to show a friendly hint.
func (m *Manager) ImageExists(ctx context.Context) bool {
	if m.isLocal() {
		return true
	}
	if m.docker() == nil {
		return false
	}
	m.imageMu.Lock()
	if !m.imageChecked.IsZero() && time.Since(m.imageChecked) < 30*time.Second {
		ok := m.imageOK
		m.imageMu.Unlock()
		return ok
	}
	m.imageMu.Unlock()
	_, _, err := m.docker().ImageInspectWithRaw(ctx, m.cfg.SandboxImage)
	ok := err == nil
	m.imageMu.Lock()
	m.imageOK = ok
	m.imageChecked = time.Now()
	m.imageMu.Unlock()
	return ok
}

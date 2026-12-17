package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	ErrUserLifecycle     = errors.New("account credentials are being changed; retry shortly")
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
	jobStorageMu           sync.Mutex
	jobStorage             map[string]int64
	jobStorageOwner        map[string]int64
	jobStorageUserReserved map[int64]int64
	jobScanMu              sync.Mutex
	jobScanSem             chan struct{}
	jobScanCache           map[string]jobScanCacheEntry
	jobPIDCache            map[string]jobScanCacheEntry
	archiveMu              sync.Mutex
	archiveReserved        int64
	archiveActive          int
	ensureMu               sync.Mutex
	adminOpMu              sync.Mutex
	lifecycle              lifecycleLock
	activeOpsMu            sync.Mutex
	activeOps              map[uint64]context.CancelFunc
	nextOpID               uint64
	secretMu               sync.Mutex
	secretValue            string
	secretAt               time.Time
	secretValid            bool
	accessMu               sync.Mutex
	accessEnabled          bool
	accessMaxTTL           time.Duration
	accessAt               time.Time
	accessValid            bool
	accessGen              uint64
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

	userLifecycleMu sync.Mutex
	userLifecycle   map[int64]*userLifecycleGate

	quotaScanMu   sync.Mutex
	quotaMu       sync.Mutex
	quotaUsage    int64
	quotaAt       time.Time
	quotaValid    bool
	quotaReserved int64

	jobOpLocks     [64]sync.Mutex
	writePathLocks [64]sync.Mutex

	sessionQuotaMu    sync.Mutex
	sessionQuotaUsed  int64
	sessionQuotaAt    time.Time
	sessionQuotaValid bool
	writeTempsMu      sync.Mutex
	writeTemps        map[string]struct{}

	runtimeReady atomic.Bool
	runtimeMu    sync.Mutex
	imageMu      sync.Mutex
	imageChecked time.Time
	imageOK      bool

	bgWG sync.WaitGroup
}

type userLifecycleGate struct {
	rw      sync.RWMutex
	count   int
	readers int
	barrier chan struct{}
}

type jobScanCacheEntry struct {
	alive bool
	err   error
	at    time.Time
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

// BeginUserLifecycle blocks new runtime sessions and jobs for a user while
// credentials or the account are being rotated or deleted. The returned
// function releases the block and is safe to call more than once.
func (m *Manager) userGateLocked(userID int64) *userLifecycleGate {
	if m.userLifecycle == nil {
		m.userLifecycle = make(map[int64]*userLifecycleGate)
	}
	g := m.userLifecycle[userID]
	if g == nil {
		g = &userLifecycleGate{}
		m.userLifecycle[userID] = g
	}
	return g
}

func (m *Manager) BeginUserLifecycle(userID int64) func() {
	if userID <= 0 {
		return func() {}
	}
	m.userLifecycleMu.Lock()
	g := m.userGateLocked(userID)
	first := g.count == 0
	if first {
		g.barrier = make(chan struct{})
	}
	g.count++
	barrier := g.barrier
	m.userLifecycleMu.Unlock()
	if first {
		// Hold the write side until the cleanup performed by the caller is
		// complete. Existing session creation / job starts hold the read side
		// from their checks through resource publication.
		g.rw.Lock()
		close(barrier)
	} else {
		// Every concurrent caller must wait for the same drain barrier before
		// running its cleanup, otherwise the second caller could proceed while
		// older readers are still publishing resources.
		<-barrier
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			m.userLifecycleMu.Lock()
			if g.count > 1 {
				g.count--
				m.userLifecycleMu.Unlock()
				return
			}
			g.count = 0
			if g.readers == 0 && m.userLifecycle[userID] == g {
				delete(m.userLifecycle, userID)
			}
			m.userLifecycleMu.Unlock()
			g.rw.Unlock()
		})
	}
}

// BeginUserOperation acquires the per-user read side for an operation that
// must not overlap a credential/account lifecycle window. The caller must call
// the returned release function.
func (m *Manager) BeginUserOperation(userID int64) (func(), error) {
	return m.beginUserOperation(userID)
}

// beginUserOperation acquires the per-user read side for session creation or
// a background job launch. It returns ErrUserLifecycle while BeginUserLifecycle
// holds the write side, and blocks new lifecycle transitions until the
// operation finishes publication.
func (m *Manager) beginUserOperation(userID int64) (func(), error) {
	if userID <= 0 {
		return func() {}, nil
	}
	m.userLifecycleMu.Lock()
	g := m.userGateLocked(userID)
	if g.count > 0 {
		m.userLifecycleMu.Unlock()
		return nil, ErrUserLifecycle
	}
	g.readers++
	g.rw.RLock()
	m.userLifecycleMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.userLifecycleMu.Lock()
			if g.readers > 0 {
				g.readers--
			}
			if g.readers == 0 && g.count == 0 && m.userLifecycle[userID] == g {
				delete(m.userLifecycle, userID)
			}
			m.userLifecycleMu.Unlock()
			g.rw.RUnlock()
		})
	}, nil
}

// UserLifecycleBlocked reports whether the user is in a credential/account
// rotation window.
func (m *Manager) UserLifecycleBlocked(userID int64) bool {
	if userID <= 0 {
		return false
	}
	m.userLifecycleMu.Lock()
	defer m.userLifecycleMu.Unlock()
	g := m.userLifecycle[userID]
	return g != nil && g.count > 0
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
	// Reconnection must not inherit a request context that may already be
	// canceled; otherwise one client disconnect would poison the shared
	// dockerRetryAt cache for every other caller.
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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

// WaitBackground waits for the manager's maintenance goroutines to observe
// context cancellation. It lets main close the database after they stop.
func (m *Manager) WaitBackground(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		m.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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
	known := map[string]struct{}{"jobs": {}, "sessions": {}, "transfers": {}, "tmp": {}}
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
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir, err := root.Open(".")
		if err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(256)
		closeErr := dir.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		removed := 0
		for _, entry := range entries {
			if _, ok := known[entry.Name()]; ok {
				continue
			}
			if err := removeAllContext(ctx, root, entry.Name()); err != nil {
				return err
			}
			removed++
		}
		if removed == 0 {
			return nil
		}
	}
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
				_ = m.docker().ContainerRemove(ctx, meta.ContainerID, container.RemoveOptions{Force: true, RemoveVolumes: true})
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
	if int64(len(out)) >= m.cfg.MaxOutputBytes {
		return errors.New("inspect sandbox mounts: mountinfo output truncated")
	}
	for _, target := range []string{"/workspace", runtimeContainerDir + "/jobs", runtimeContainerDir + "/sessions"} {
		if nested := nestedMountTargets([]byte(out), target); len(nested) > 0 {
			return fmt.Errorf("sandbox mount %s contains nested mounts: %s", target, strings.Join(nested, ", "))
		}
	}
	return nil
}

func (m *Manager) containerMountsError(insp *container.InspectResponse) error {
	if insp == nil {
		return errors.New("sandbox container inspect returned no data")
	}
	wantWorkspace := canonicalMountPath(m.cfg.SandboxWorkspace)
	wantRuntime := canonicalMountPath(m.runtimeRootDir())
	want := map[string]string{
		"/workspace":                      wantWorkspace,
		runtimeContainerDir + "/jobs":     filepath.Join(wantRuntime, "jobs"),
		runtimeContainerDir + "/sessions": filepath.Join(wantRuntime, "sessions"),
	}
	seen := make(map[string]bool)
	for _, mp := range insp.Mounts {
		if mp.Destination == "/tmp" {
			if string(mp.Type) == "tmpfs" && mp.RW && !seen["/tmp"] {
				seen["/tmp"] = true
				continue
			}
			return fmt.Errorf("sandbox has unexpected mount at /tmp (%s)", mp.Type)
		}
		source, ok := want[mp.Destination]
		if !ok {
			return fmt.Errorf("sandbox has unexpected mount at %s", mp.Destination)
		}
		if seen[mp.Destination] {
			return fmt.Errorf("sandbox has duplicate mount at %s", mp.Destination)
		}
		if string(mp.Type) != "bind" || !mp.RW {
			return fmt.Errorf("sandbox mount %s must be a writable bind mount", mp.Destination)
		}
		if canonicalMountPath(mp.Source) != source {
			return fmt.Errorf("sandbox mount %s has unexpected source", mp.Destination)
		}
		seen[mp.Destination] = true
	}
	for dest := range want {
		if !seen[dest] {
			return fmt.Errorf("sandbox is missing required mount %s", dest)
		}
	}
	return nil
}

func (m *Manager) hasRequiredMounts(insp *container.InspectResponse) bool {
	return m.containerMountsError(insp) == nil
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
	initProcess := true
	hostCfg := &container.HostConfig{
		// Docker's init reaps orphaned grandchildren. Without it the image's
		// sleep infinity PID 1 never waits, so double-forked processes become
		// permanent zombies until the PID limit is exhausted.
		Init: &initProcess,
		Binds: []string{
			fmt.Sprintf("%s:/workspace", m.cfg.SandboxWorkspace),
			// Only the two writable runtime subdirectories are mounted. The
			// runtime root, transfers and tmp remain outside the sandbox so a
			// command cannot fill unbudgeted host paths or leave files that
			// reset does not know about.
			fmt.Sprintf("%s:%s/jobs", filepath.Join(m.runtimeRootDir(), "jobs"), runtimeContainerDir),
			fmt.Sprintf("%s:%s/sessions", filepath.Join(m.runtimeRootDir(), "sessions"), runtimeContainerDir),
		},
		NetworkMode: container.NetworkMode(network),
		// Keep the writable surface inside the host-managed bind mounts and a
		// bounded memory-backed /tmp. Without this, commands can fill the
		// Docker data directory through the container rootfs even though the
		// application only accounts for workspace usage.
		ReadonlyRootfs: true,
		Tmpfs: map[string]string{
			"/tmp": "rw,nosuid,nodev,size=256m",
		},
		CapDrop: []string{
			"ALL",
		},
		// SETFCAP is omitted so the container cannot write file capabilities
		// onto the host bind mount. FSETID is also omitted as defense in
		// depth, but root-owned setuid bits are still possible under rootful
		// Docker; production deployments must use userns-remap/rootless
		// Docker or a nosuid mount for the data directory.
		CapAdd: []string{
			"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "SETGID", "SETUID",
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
		Env:        []string{"HOME=/tmp", "TMPDIR=/tmp", "TERM=xterm-256color"},
		Labels:     map[string]string{managedLabel: "true", instanceLabel: m.instanceID},
		// Do not inherit VOLUME declarations from a custom image. The exact
		// Inspect check below rejects any extra mount that Docker still adds.
		Volumes: map[string]struct{}{},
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
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return "", fmt.Errorf("start container: %w", err)
	}
	if insp, err := m.docker().ContainerInspect(ctx, resp.ID); err != nil {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return "", fmt.Errorf("inspect new container: %w", err)
	} else if err := m.containerMountsError(&insp); err != nil {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return "", err
	}
	if err := m.checkContainerWorkspaceMounts(ctx, resp.ID); err != nil {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return "", err
	}
	if err := m.checkContainerPrerequisites(ctx, resp.ID); err != nil {
		_ = m.docker().ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return "", err
	}
	return resp.ID, nil
}

func (m *Manager) checkContainerPrerequisites(ctx context.Context, containerID string) error {
	if m.isLocal() {
		return nil
	}
	probe := "import ctypes, os, sys\n" + pythonSupervisorHardening + `
if not _hardening_prepare():
    sys.stderr.write("sandbox supervisor hardening is unavailable\n")
    sys.exit(111)
`
	script := "command -v python3 >/dev/null 2>&1 || { echo 'python3 is required by the sandbox image' >&2; exit 127; }; python3 -c " + shellQuote(probe)
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	out, code, err := m.execRaw(checkCtx, containerID, []string{"sh", "-c", script})
	if err != nil {
		return fmt.Errorf("verify sandbox runtime prerequisites: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("verify sandbox runtime prerequisites (exit %d): %s", code, strings.TrimSpace(out))
	}
	return nil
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
		_ = m.docker().ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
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

func (m *Manager) removeManagedExcept(ctx context.Context, keepID string) error {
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
	var errs []error
	for _, c := range list {
		if c.ID == keepID || c.ID == "" {
			continue
		}
		if err := m.docker().ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !errdefs.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("remove managed container %s: %w", c.ID, err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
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
		if errdefs.IsNotFound(err) {
			st.State = "absent"
			return st
		}
		st.State = "degraded"
		st.Running = false
		st.DockerError = err.Error()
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
	if _, ok := ctx.Deadline(); ok {
		m.cancelLifecycleOperations()
	}
	if err := m.lifecycle.LockContext(ctx); err != nil {
		return fmt.Errorf("acquire sandbox reset lock: %w", err)
	}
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
	removeNew := func() error {
		err := m.docker().ContainerRemove(context.WithoutCancel(ctx), newID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		if err != nil && !errdefs.IsNotFound(err) {
			return fmt.Errorf("remove replacement container %s: %w", newID, err)
		}
		return nil
	}

	// The canonical name belongs to the old container. Refuse to replace an
	// unmanaged container, then move the old one aside so the new container
	// can take its name without ever leaving the service without a container.
	oldCanonical, err := m.containerByName(ctx, canonical)
	if err != nil {
		return errors.Join(err, removeNew())
	}
	if oldCanonical != nil && !m.managedContainer(*oldCanonical) {
		return errors.Join(fmt.Errorf("container name %s is used by another container %s; remove it manually", canonical, oldCanonical.ID), removeNew())
	}
	oldTemporary := ""
	if oldCanonical != nil && oldCanonical.ID != newID {
		oldTemporary = canonical + "-old-" + suffix
		if err := m.docker().ContainerRename(ctx, oldCanonical.ID, oldTemporary); err != nil {
			return errors.Join(fmt.Errorf("move old container aside: %w", err), removeNew())
		}
	}
	if err := m.docker().ContainerRename(ctx, newID, canonical); err != nil {
		var rollbackErrs []error
		if oldTemporary != "" && oldCanonical != nil {
			rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			if rerr := m.docker().ContainerRename(rollbackCtx, oldCanonical.ID, canonical); rerr != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("restore previous container name: %w", rerr))
			}
			rollbackCancel()
		}
		if rerr := removeNew(); rerr != nil {
			rollbackErrs = append(rollbackErrs, rerr)
		}
		rollbackErrs = append([]error{fmt.Errorf("rename replacement container: %w", err)}, rollbackErrs...)
		return errors.Join(rollbackErrs...)
	}

	now := time.Now().Unix()
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
	meta := &db.SandboxMeta{
		ID: DefaultID, Image: m.cfg.SandboxImage, NetworkMode: network,
		ContainerID: newID, Status: "running", CreatedAt: now, LastUsedAt: now,
	}
	// Commit the new canonical container before deleting the old one. If the
	// database write fails, the old container is still untouched and can be
	// renamed back into place.
	if err := m.store.UpsertSandbox(meta); err != nil {
		var rollbackErrs []error
		rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if rerr := m.docker().ContainerRemove(rollbackCtx, newID, container.RemoveOptions{Force: true, RemoveVolumes: true}); rerr != nil && !errdefs.IsNotFound(rerr) {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("remove replacement container: %w", rerr))
		}
		if oldTemporary != "" && oldCanonical != nil {
			if rerr := m.docker().ContainerRename(rollbackCtx, oldCanonical.ID, canonical); rerr != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("restore previous container name: %w", rerr))
			}
		}
		rollbackCancel()
		rollbackErrs = append([]error{fmt.Errorf("persist replacement sandbox: %w", err)}, rollbackErrs...)
		return errors.Join(rollbackErrs...)
	}

	var removeErrs []error
	removedIDs := map[string]bool{newID: true}
	for _, oldID := range []string{func() string {
		if oldCanonical != nil {
			return oldCanonical.ID
		}
		return ""
	}(), func() string {
		if oldMeta != nil {
			return oldMeta.ContainerID
		}
		return ""
	}()} {
		if oldID == "" || removedIDs[oldID] {
			continue
		}
		removedIDs[oldID] = true
		if err := m.docker().ContainerRemove(context.WithoutCancel(ctx), oldID, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !errdefs.IsNotFound(err) {
			removeErrs = append(removeErrs, fmt.Errorf("remove previous container %s: %w", oldID, err))
		}
	}
	if err := m.removeManagedExcept(ctx, newID); err != nil {
		removeErrs = append(removeErrs, err)
	}
	if err := m.resetRuntimeState(ctx); err != nil {
		removeErrs = append(removeErrs, err)
		return errors.Join(removeErrs...)
	}
	if err := m.resetTransfers(ctx); err != nil {
		removeErrs = append(removeErrs, err)
		return errors.Join(removeErrs...)
	}
	if wipe {
		if err := m.ensureWorkspaceDir(); err != nil {
			removeErrs = append(removeErrs, err)
			return errors.Join(removeErrs...)
		}
		if err := wipeWorkspace(ctx, m.cfg.SandboxWorkspace); err != nil {
			removeErrs = append(removeErrs, err)
			return errors.Join(removeErrs...)
		}
		if err := m.wipeRuntime(ctx); err != nil {
			removeErrs = append(removeErrs, err)
			return errors.Join(removeErrs...)
		}
		m.invalidateWorkspaceUsage()
	}
	if len(removeErrs) > 0 {
		slog.Warn("sandbox reset completed with cleanup errors", "err", errors.Join(removeErrs...))
		return errors.Join(removeErrs...)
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
	m.invalidateSessionQuota()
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
	if err := m.prepareRuntimeSubdir(root, "transfers", m.runtimeSubdirPerm("transfers")); err != nil {
		return err
	}
	// The transfer directory also holds generated archives. Reset their
	// accounting to match the now-empty directory.
	m.archiveMu.Lock()
	if m.archiveActive == 0 {
		m.archiveReserved = 0
	}
	m.archiveMu.Unlock()
	return nil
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
		// Reset may have replaced the container before a later step failed.
		// Inspect the actual state instead of blindly restoring the old mode.
		matched, inspectErr := m.networkMatches(ctx, mode)
		m.mu.Lock()
		if inspectErr != nil || !matched {
			m.networkMode = previous
		}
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
		rollbackCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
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
	mounts, err := mountPointsFresh()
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
	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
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
	if err := m.lifecycle.LockContext(ctx); err != nil {
		return
	}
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
	if err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// A canceled request says nothing about whether the image exists.
		return false
	}
	if err != nil && !errdefs.IsNotFound(err) {
		return false
	}
	ok := err == nil
	m.imageMu.Lock()
	m.imageOK = ok
	m.imageChecked = time.Now()
	m.imageMu.Unlock()
	return ok
}

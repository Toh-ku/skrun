package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/tohku/skrun/internal/runtime/egress"
	"github.com/tohku/skrun/internal/spec"
)

// dockerClient narrows the official Docker Go SDK client surface needed by DockerBackend,
// enabling deterministic offline unit tests without shelling out to the `docker` CLI.
type dockerClient interface {
	Ping(ctx context.Context) (types.Ping, error)
	ServerVersion(ctx context.Context) (types.Version, error)
	ImageInspectWithRaw(ctx context.Context, imageID string) (types.ImageInspect, []byte, error)
	ImagePull(ctx context.Context, refStr string, options image.PullOptions) (io.ReadCloser, error)
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerInspect(ctx context.Context, containerID string) (types.ContainerJSON, error)
	ContainerExecCreate(ctx context.Context, containerID string, options container.ExecOptions) (types.IDResponse, error)
	ContainerExecAttach(ctx context.Context, execID string, config container.ExecAttachOptions) (types.HijackedResponse, error)
	ContainerExecInspect(ctx context.Context, execID string) (container.ExecInspect, error)
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error
	ContainerList(ctx context.Context, options container.ListOptions) ([]types.Container, error)
	NetworkList(ctx context.Context, options network.ListOptions) ([]network.Summary, error)
	NetworkCreate(ctx context.Context, name string, options network.CreateOptions) (network.CreateResponse, error)
	NetworkRemove(ctx context.Context, networkID string) error
	Close() error
}

// DockerOption configures a DockerBackend instance.
type DockerOption func(*DockerBackend)

// WithIdleTTL sets the warm-pool container idle expiration duration (default: 5m).
func WithIdleTTL(ttl time.Duration) DockerOption {
	return func(b *DockerBackend) {
		if ttl > 0 {
			b.idleTTL = ttl
		}
	}
}

// WithAutoPull controls whether missing skill OCI images are pulled automatically (default: true).
func WithAutoPull(enabled bool) DockerOption {
	return func(b *DockerBackend) {
		b.autoPull = enabled
	}
}

// WithOrphanCleanupOnStart controls whether exited `managed-by=skrun` zombie containers
// are automatically garbage-collected on first backend use (default: true).
func WithOrphanCleanupOnStart(enabled bool) DockerOption {
	return func(b *DockerBackend) {
		b.cleanupOnStart = enabled
	}
}

// poolEntry tracks a live warm-pool container for a single skill.
type poolEntry struct {
	skillName   string
	containerID string
	fingerprint string
	workingDir  string
	proxyUser   string
	proxyEnv    []string

	ready   chan struct{} // closed once initial creation completes
	initErr error

	inUse   int
	evicted bool
	timer   *time.Timer
}

// DockerBackend implements RuntimeBackend using the official Docker Go SDK
// (compatible with Docker Desktop, Docker Engine, Podman, OrbStack, and Colima).
type DockerBackend struct {
	cli            dockerClient
	idleTTL        time.Duration
	autoPull       bool
	cleanupOnStart bool

	egressEnabled     bool
	egressListenAddr  string
	egressGatewayHost string
	egressOnBlock     func(egress.BlockEvent)
	egressStarter     egressProxyStarter
	egressMu          sync.Mutex
	egressProxy       *egress.Proxy

	cleanupOnce sync.Once

	mu     sync.Mutex
	closed bool
	pool   map[string]*poolEntry
}

// NewDockerBackend creates a DockerBackend connected to the local container engine socket
// with Docker CLI context discovery and automatic API version negotiation enabled.
func NewDockerBackend(opts ...DockerOption) (*DockerBackend, error) {
	sdkOpts := []client.Opt{
		client.FromEnv,
		client.WithAPIVersionNegotiation(),
	}
	if host := resolveDockerHost(); host != "" {
		sdkOpts = append(sdkOpts, client.WithHost(host))
	}
	cli, err := client.NewClientWithOpts(sdkOpts...)
	if err != nil {
		return nil, fmt.Errorf("init docker SDK client: %w", err)
	}
	return newDockerBackendWithClient(cli, opts...), nil
}

func newDockerBackendWithClient(cli dockerClient, opts ...DockerOption) *DockerBackend {
	b := &DockerBackend{
		cli:               cli,
		idleTTL:           DefaultWarmPoolTTL,
		autoPull:          true,
		cleanupOnStart:    true,
		egressEnabled:     true,
		egressListenAddr:  DefaultProxyListenAddr,
		egressGatewayHost: DefaultProxyGatewayHost,
		pool:              make(map[string]*poolEntry),
	}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// HealthCheck verifies connectivity to the local OCI container engine daemon.
func (b *DockerBackend) HealthCheck(ctx context.Context) error {
	if err := b.checkOpen(); err != nil {
		return err
	}
	checkCtx, cancel := withDefaultTimeout(ctx, 5*time.Second)
	defer cancel()

	if _, err := b.cli.Ping(checkCtx); err != nil {
		return fmt.Errorf("container engine unreachable (ensure Docker Desktop / Podman / OrbStack is running): %w", err)
	}
	return nil
}

// InspectEngine queries version and platform details from the connected container engine.
func (b *DockerBackend) InspectEngine(ctx context.Context) (*EngineInfo, error) {
	if err := b.checkOpen(); err != nil {
		return nil, err
	}
	checkCtx, cancel := withDefaultTimeout(ctx, 5*time.Second)
	defer cancel()

	ver, err := b.cli.ServerVersion(checkCtx)
	if err != nil {
		return nil, fmt.Errorf("query container engine version: %w", err)
	}
	return &EngineInfo{
		ServerVersion: ver.Version,
		APIVersion:    ver.APIVersion,
		OSType:        ver.Os,
		Architecture:  ver.Arch,
	}, nil
}

// ListManagedContainers returns all containers carrying the `managed-by=skrun` label.
func (b *DockerBackend) ListManagedContainers(ctx context.Context) ([]ManagedContainer, error) {
	if err := b.checkOpen(); err != nil {
		return nil, err
	}
	checkCtx, cancel := withDefaultTimeout(ctx, 5*time.Second)
	defer cancel()

	f := filters.NewArgs(filters.Arg("label", LabelManagedBy+"="+ManagedByValue))
	containers, err := b.cli.ContainerList(checkCtx, container.ListOptions{
		All:     true,
		Filters: f,
	})
	if err != nil {
		return nil, fmt.Errorf("list managed containers: %w", err)
	}

	out := make([]ManagedContainer, 0, len(containers))
	for _, c := range containers {
		shortID := c.ID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		var created time.Time
		if c.Created > 0 {
			created = time.Unix(c.Created, 0).UTC()
		}
		out = append(out, ManagedContainer{
			ID:        shortID,
			SkillName: c.Labels[LabelSkillName],
			Image:     c.Image,
			State:     c.State,
			Status:    c.Status,
			Created:   created,
		})
	}
	return out, nil
}

// PurgeManagedContainers removes containers carrying the `managed-by=skrun` label.
// When includeRunning is false, only non-running (exited/dead/created) zombie containers
// are removed so concurrent `skrun serve` sessions are not disrupted.
func (b *DockerBackend) PurgeManagedContainers(ctx context.Context, includeRunning bool) (int, error) {
	if err := b.checkOpen(); err != nil {
		return 0, err
	}
	f := filters.NewArgs(filters.Arg("label", LabelManagedBy+"="+ManagedByValue))
	containers, err := b.cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: f,
	})
	if err != nil {
		return 0, fmt.Errorf("list managed containers: %w", err)
	}

	removed := 0
	var firstErr error
	for _, c := range containers {
		if !includeRunning && strings.EqualFold(c.State, "running") {
			continue
		}
		if err := b.cli.ContainerRemove(ctx, c.ID, container.RemoveOptions{
			Force:         true,
			RemoveVolumes: true,
		}); err != nil && !client.IsErrNotFound(err) {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}

// Exec executes a whitelisted skill entrypoint with raw argv inside a least-privilege
// sandboxed container, reusing warm-pool instances across consecutive calls (ADR-0016, ADR-0018).
func (b *DockerBackend) Exec(ctx context.Context, skill *spec.SkillSpec, req ExecRequest) (*ExecResult, error) {
	if err := b.checkOpen(); err != nil {
		return nil, err
	}
	if skill == nil {
		return nil, errors.New("skill spec is nil")
	}
	if err := skill.Validate(); err != nil {
		return nil, fmt.Errorf("invalid skill spec: %w", err)
	}

	argv, err := skill.BuildExecArgv(req.Entrypoint, req.Args)
	if err != nil {
		return nil, err
	}

	var absWorkspace string
	if skill.Permissions.Workspace != spec.WorkspaceNone {
		absWorkspace, err = ValidateWorkspaceDir(req.WorkspaceDir)
		if err != nil {
			return nil, err
		}
	}

	sanitizedArgs, err := sanitizeExecArgs(argv[1:], absWorkspace, skill.Permissions.Workspace)
	if err != nil {
		return nil, fmt.Errorf("entrypoint %q argument: %w", req.Entrypoint, err)
	}
	cmd := make([]string, 0, 1+len(sanitizedArgs))
	cmd = append(cmd, argv[0])
	cmd = append(cmd, sanitizedArgs...)

	execCtx := ctx
	var cancel context.CancelFunc
	timeout := effectiveExecTimeout(skill, req.Timeout)
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if b.cleanupOnStart {
		b.cleanupOnce.Do(func() {
			cleanCtx, cleanCancel := withDefaultTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			_, _ = b.PurgeManagedContainers(cleanCtx, false)
		})
	}

	start := time.Now()

	entry, err := b.acquireWarmContainer(execCtx, skill, absWorkspace)
	if err != nil {
		return nil, err
	}
	defer b.releaseWarmContainer(entry)

	execEnv := filterAllowedSecrets(skill, req.Secrets)
	if len(entry.proxyEnv) > 0 {
		merged := make([]string, 0, len(entry.proxyEnv)+len(execEnv))
		merged = append(merged, entry.proxyEnv...)
		merged = append(merged, execEnv...)
		execEnv = merged
	}

	stdout, stderr, exitCode, err := b.execInContainer(
		execCtx,
		entry.containerID,
		entry.workingDir,
		cmd,
		execEnv,
	)
	if err != nil {
		// Evict the warm-pool container when execution times out or is cancelled so
		// orphaned in-container child processes (e.g. Chromium/FFmpeg) are terminated
		// immediately on release (ADR-0018).
		if execCtx.Err() != nil {
			b.evictBrokenEntry(entry)
		}
		return nil, err
	}

	return &ExecResult{
		Stdout:   stdout,
		Stderr:   stderr,
		ExitCode: exitCode,
		Duration: time.Since(start),
	}, nil
}

// effectiveExecTimeout resolves the per-call execution timeout per ADR-0018:
// skill.Permissions.TimeoutSec acts as the upper bound; callers may tighten it
// with a shorter positive requested timeout, but cannot exceed it.
func effectiveExecTimeout(skill *spec.SkillSpec, requested time.Duration) time.Duration {
	if skill != nil && skill.Permissions.TimeoutSec > 0 {
		skillTimeout := time.Duration(skill.Permissions.TimeoutSec) * time.Second
		if requested > 0 && requested < skillTimeout {
			return requested
		}
		return skillTimeout
	}
	return requested
}

// sanitizeExecArgs validates host absolute path arguments per ADR-0016:
//   - Relative paths and container POSIX paths (e.g. /workspace/..., /dev/stdout) pass through.
//   - Host paths under absWorkspace (both standalone and `--flag=<path>` forms) are validated via
//     ResolveWorkspacePath (including symlink checks) and rewritten to POSIX /workspace/... paths.
//   - Host Windows drive/UNC paths outside absWorkspace (or when workspace is none) are rejected.
func sanitizeExecArgs(args []string, absWorkspace string, wsAccess spec.WorkspaceAccess) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]string, len(args))
	for i, arg := range args {
		if strings.ContainsRune(arg, '\x00') {
			return nil, fmt.Errorf("args[%d] must not contain NUL byte", i)
		}

		if strings.HasPrefix(arg, "-") {
			if flag, val, hasEq := strings.Cut(arg, "="); hasEq && val != "" {
				sanitizedVal, err := sanitizeSinglePathValue(val, absWorkspace, wsAccess)
				if err != nil {
					return nil, err
				}
				out[i] = flag + "=" + sanitizedVal
				continue
			}
		}

		sanitized, err := sanitizeSinglePathValue(arg, absWorkspace, wsAccess)
		if err != nil {
			return nil, err
		}
		out[i] = sanitized
	}
	return out, nil
}

func sanitizeSinglePathValue(val, absWorkspace string, wsAccess spec.WorkspaceAccess) (string, error) {
	// Map host paths residing within absWorkspace into /workspace/... after symlink checks.
	if wsAccess != spec.WorkspaceNone && absWorkspace != "" {
		if rel, ok := matchHostWorkspacePrefix(absWorkspace, val); ok {
			if rel == "" {
				return ContainerWorkspaceDir, nil
			}
			_, containerPath, err := ResolveWorkspacePath(absWorkspace, rel)
			if err != nil {
				return "", err
			}
			return containerPath, nil
		}
	}

	// Block explicit Windows drive-letter or UNC paths that did not match the authorized workspace.
	if isWindowsHostPath(val) {
		if wsAccess == spec.WorkspaceNone {
			return "", fmt.Errorf("host absolute path %q is not allowed when workspace access is %q", val, spec.WorkspaceNone)
		}
		return "", fmt.Errorf("host absolute path escapes workspace boundary: %q", val)
	}

	return val, nil
}

func matchHostWorkspacePrefix(absWorkspace, arg string) (string, bool) {
	if !filepath.IsAbs(arg) && !isWindowsHostPath(arg) {
		return "", false
	}
	cleanWS := filepath.Clean(absWorkspace)
	cleanArg := filepath.Clean(arg)
	rel, err := relativePathPlatform(cleanWS, cleanArg)
	if err != nil || escapesBoundary(rel) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return rel, true
}

func isWindowsHostPath(arg string) bool {
	if strings.HasPrefix(arg, `\\`) {
		return true
	}
	if len(arg) >= 2 && ((arg[0] >= 'a' && arg[0] <= 'z') || (arg[0] >= 'A' && arg[0] <= 'Z')) && arg[1] == ':' {
		return len(arg) == 2 || arg[2] == '\\' || arg[2] == '/'
	}
	return false
}

// Close stops and removes all active warm-pool containers managed by this backend
// instance and closes the underlying Docker SDK client.
func (b *DockerBackend) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true

	entries := make([]*poolEntry, 0, len(b.pool))
	for name, entry := range b.pool {
		entry.evicted = true
		if entry.timer != nil {
			entry.timer.Stop()
		}
		entries = append(entries, entry)
		delete(b.pool, name)
	}
	b.mu.Unlock()

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var firstErr error
	for _, entry := range entries {
		<-entry.ready
		b.unregisterProxyUser(entry.proxyUser)
		if entry.containerID != "" {
			if err := b.stopAndRemoveContainer(cleanupCtx, entry.containerID); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}

	if err := b.closeEgressProxy(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := b.cli.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// WarmPoolSize returns the current number of cached containers in the warm pool.
func (b *DockerBackend) WarmPoolSize() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pool)
}

func (b *DockerBackend) acquireWarmContainer(ctx context.Context, skill *spec.SkillSpec, absWorkspace string) (*poolEntry, error) {
	imageRef, err := resolveImageReference(skill.Image, skill.Digest)
	if err != nil {
		return nil, err
	}
	fp := computeSandboxFingerprint(skill, imageRef, absWorkspace)

	// Allow one transparent retry if a cached warm-pool container unexpectedly died.
	for attempt := 0; attempt < 2; attempt++ {
		var staleToDestroy *poolEntry

		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return nil, errors.New("docker runtime backend is closed")
		}

		existing, ok := b.pool[skill.Name]
		if ok && existing.fingerprint != fp {
			// Workspace or sandbox configuration changed: evict the old container if idle,
			// or mark it evicted so it cleans up as soon as in-flight calls finish.
			existing.evicted = true
			if existing.timer != nil {
				existing.timer.Stop()
			}
			delete(b.pool, skill.Name)
			if existing.inUse == 0 {
				staleToDestroy = existing
			}
			ok = false
		}

		if ok {
			existing.inUse++
			if existing.timer != nil {
				existing.timer.Stop()
			}
			b.mu.Unlock()

			select {
			case <-existing.ready:
			case <-ctx.Done():
				b.releaseWarmContainer(existing)
				return nil, ctx.Err()
			}

			if existing.initErr != nil {
				b.releaseWarmContainer(existing)
				return nil, existing.initErr
			}

			if attempt == 0 && !b.isContainerRunning(ctx, existing.containerID) {
				b.evictBrokenEntry(existing)
				b.releaseWarmContainer(existing)
				continue
			}
			return existing, nil
		}

		// Cold start: register placeholder entry so concurrent calls to the same skill coalesce,
		// without holding the global pool lock while pulling images or starting containers.
		created := &poolEntry{
			skillName:   skill.Name,
			fingerprint: fp,
			ready:       make(chan struct{}),
			inUse:       1,
		}
		b.pool[skill.Name] = created
		b.mu.Unlock()

		if staleToDestroy != nil {
			<-staleToDestroy.ready
			b.unregisterProxyUser(staleToDestroy.proxyUser)
			if staleToDestroy.containerID != "" {
				_ = b.stopAndRemoveContainer(ctx, staleToDestroy.containerID)
			}
		}

		cid, workDir, allowlist, createErr := b.startSandboxContainer(ctx, skill, imageRef, absWorkspace)

		b.mu.Lock()
		created.containerID = cid
		created.workingDir = workDir
		if allowlist != nil {
			created.proxyUser = allowlist.proxyUser
			created.proxyEnv = allowlist.proxyEnv
		}
		created.initErr = createErr
		if createErr != nil {
			created.evicted = true
			if b.pool[skill.Name] == created {
				delete(b.pool, skill.Name)
			}
		}
		close(created.ready)
		isClosed := b.closed
		b.mu.Unlock()

		if createErr != nil {
			b.releaseWarmContainer(created)
			return nil, createErr
		}
		if isClosed {
			b.unregisterProxyUser(created.proxyUser)
			_ = b.stopAndRemoveContainer(context.Background(), cid)
			b.releaseWarmContainer(created)
			return nil, errors.New("docker runtime backend closed during container startup")
		}
		return created, nil
	}

	return nil, fmt.Errorf("failed to acquire healthy warm-pool container for skill %q", skill.Name)
}

func (b *DockerBackend) releaseWarmContainer(entry *poolEntry) {
	var (
		destroyID string
		proxyUser string
	)

	b.mu.Lock()
	entry.inUse--
	if entry.inUse == 0 {
		if entry.evicted || b.closed {
			destroyID = entry.containerID
			proxyUser = entry.proxyUser
		} else {
			ttl := b.idleTTL
			if entry.timer != nil {
				entry.timer.Stop()
			}
			entry.timer = time.AfterFunc(ttl, func() {
				b.onIdleTimeout(entry)
			})
		}
	}
	b.mu.Unlock()

	if proxyUser != "" {
		b.unregisterProxyUser(proxyUser)
	}
	if destroyID != "" {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = b.stopAndRemoveContainer(cleanCtx, destroyID)
	}
}

func (b *DockerBackend) onIdleTimeout(entry *poolEntry) {
	b.mu.Lock()
	if entry.inUse > 0 || entry.evicted || b.closed {
		b.mu.Unlock()
		return
	}
	entry.evicted = true
	if b.pool[entry.skillName] == entry {
		delete(b.pool, entry.skillName)
	}
	cid := entry.containerID
	proxyUser := entry.proxyUser
	b.mu.Unlock()

	b.unregisterProxyUser(proxyUser)
	if cid != "" {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = b.stopAndRemoveContainer(cleanCtx, cid)
	}
}

func (b *DockerBackend) evictBrokenEntry(entry *poolEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entry.evicted = true
	if entry.timer != nil {
		entry.timer.Stop()
	}
	if b.pool[entry.skillName] == entry {
		delete(b.pool, entry.skillName)
	}
}

func (b *DockerBackend) isContainerRunning(ctx context.Context, containerID string) bool {
	info, err := b.cli.ContainerInspect(ctx, containerID)
	if err != nil || info.State == nil {
		return false
	}
	return info.State.Running
}

func (b *DockerBackend) startSandboxContainer(ctx context.Context, skill *spec.SkillSpec, imageRef, absWorkspace string) (string, string, *allowlistBinding, error) {
	allowlist, err := b.prepareAllowlistBinding(ctx, skill)
	if err != nil {
		return "", "", nil, err
	}

	cfg, hostCfg, err := buildSandboxConfigs(skill, imageRef, absWorkspace, allowlist)
	if err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		return "", "", nil, err
	}

	if err := b.ensureImage(ctx, imageRef, skill.Digest); err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		return "", "", nil, err
	}

	created, err := b.cli.ContainerCreate(ctx, cfg, hostCfg, nil, nil, "")
	if err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		return "", "", nil, fmt.Errorf("create sandbox container for skill %q: %w", skill.Name, err)
	}

	if err := b.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		_ = b.cli.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return "", "", nil, fmt.Errorf("start sandbox container for skill %q: %w", skill.Name, err)
	}

	return created.ID, cfg.WorkingDir, allowlist, nil
}

func (b *DockerBackend) ensureImage(ctx context.Context, imageRef, expectedDigest string) error {
	inspected, _, err := b.cli.ImageInspectWithRaw(ctx, imageRef)
	if err != nil {
		if !client.IsErrNotFound(err) {
			return fmt.Errorf("inspect image %q: %w", imageRef, err)
		}
		if !b.autoPull {
			return fmt.Errorf("image %q is not present locally and auto-pull is disabled", imageRef)
		}
		rc, pullErr := b.cli.ImagePull(ctx, imageRef, image.PullOptions{})
		if pullErr != nil {
			return fmt.Errorf("pull image %q: %w", imageRef, pullErr)
		}
		defer rc.Close()
		if _, copyErr := io.Copy(io.Discard, rc); copyErr != nil {
			return fmt.Errorf("consume image pull stream for %q: %w", imageRef, copyErr)
		}
		inspected, _, err = b.cli.ImageInspectWithRaw(ctx, imageRef)
		if err != nil {
			return fmt.Errorf("verify pulled image %q: %w", imageRef, err)
		}
	}

	if expectedDigest != "" && !matchesExpectedDigest(inspected, expectedDigest) {
		return fmt.Errorf("image %q digest verification failed: local image does not match %q", imageRef, expectedDigest)
	}
	return nil
}

func matchesExpectedDigest(inspected types.ImageInspect, expectedDigest string) bool {
	if inspected.ID == expectedDigest {
		return true
	}
	for _, rd := range inspected.RepoDigests {
		if strings.HasSuffix(rd, "@"+expectedDigest) || rd == expectedDigest {
			return true
		}
	}
	return false
}

func (b *DockerBackend) execInContainer(
	ctx context.Context,
	containerID string,
	workingDir string,
	cmd []string,
	env []string,
) (stdout string, stderr string, exitCode int, err error) {
	execResp, err := b.cli.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
		WorkingDir:   workingDir,
		Env:          env,
		Cmd:          cmd,
	})
	if err != nil {
		return "", "", -1, fmt.Errorf("create container exec: %w", err)
	}

	hijacked, err := b.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{
		Tty: false,
	})
	if err != nil {
		return "", "", -1, fmt.Errorf("attach container exec: %w", err)
	}
	defer hijacked.Close()

	// Unblock StdCopy immediately if ctx times out or is cancelled.
	stopClose := context.AfterFunc(ctx, func() {
		hijacked.Close()
	})
	defer stopClose()

	var stdoutBuf, stderrBuf bytes.Buffer
	if _, copyErr := stdcopy.StdCopy(&stdoutBuf, &stderrBuf, hijacked.Reader); copyErr != nil {
		if ctx.Err() != nil {
			return stdoutBuf.String(), stderrBuf.String(), -1, fmt.Errorf("tool execution timed out or cancelled: %w", ctx.Err())
		}
		return stdoutBuf.String(), stderrBuf.String(), -1, fmt.Errorf("demultiplex container output stream: %w", copyErr)
	}

	if ctx.Err() != nil {
		return stdoutBuf.String(), stderrBuf.String(), -1, fmt.Errorf("tool execution timed out or cancelled: %w", ctx.Err())
	}

	inspectResp, err := b.cli.ContainerExecInspect(ctx, execResp.ID)
	if err != nil {
		return stdoutBuf.String(), stderrBuf.String(), -1, fmt.Errorf("inspect container exec result: %w", err)
	}

	return stdoutBuf.String(), stderrBuf.String(), inspectResp.ExitCode, nil
}

func (b *DockerBackend) stopAndRemoveContainer(ctx context.Context, containerID string) error {
	timeoutSec := DefaultStopTimeout
	_ = b.cli.ContainerStop(ctx, containerID, container.StopOptions{Timeout: &timeoutSec})
	err := b.cli.ContainerRemove(ctx, containerID, container.RemoveOptions{
		Force:         true,
		RemoveVolumes: true,
	})
	if client.IsErrNotFound(err) {
		return nil
	}
	return err
}

func (b *DockerBackend) checkOpen() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errors.New("docker runtime backend is closed")
	}
	return nil
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

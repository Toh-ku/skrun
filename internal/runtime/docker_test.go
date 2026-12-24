package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/stdcopy"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/tohku/skrun/internal/spec"
)

type fakeExecRecord struct {
	containerID string
	opts        container.ExecOptions
}

type fakeContainerState struct {
	id      string
	running bool
	cfg     *container.Config
	hostCfg *container.HostConfig
}

type fakeDockerClient struct {
	mu sync.Mutex

	pingErr    error
	version    types.Version
	images     map[string]types.ImageInspect
	pulledRefs []string
	pullDelay  time.Duration

	containers    map[string]*fakeContainerState
	networks      map[string]network.Summary
	listedOrphans []types.Container
	removedIDs    []string
	stoppedIDs    []string

	createSeq        int64
	execSeq          int64
	execs            map[string]fakeExecRecord
	networkCreateErr error

	execHandler func(rec fakeExecRecord) (stdout, stderr string, exitCode int, delay time.Duration)
	startErr    error
	closed      bool
}

func newFakeDockerClient() *fakeDockerClient {
	return &fakeDockerClient{
		version: types.Version{
			Version:    "29.10.2",
			APIVersion: "1.57",
			Os:         "linux",
			Arch:       "amd64",
		},
		images:     make(map[string]types.ImageInspect),
		containers: make(map[string]*fakeContainerState),
		networks:   make(map[string]network.Summary),
		execs:      make(map[string]fakeExecRecord),
	}
}

func (f *fakeDockerClient) Ping(ctx context.Context) (types.Ping, error) {
	if f.pingErr != nil {
		return types.Ping{}, f.pingErr
	}
	return types.Ping{APIVersion: f.version.APIVersion}, nil
}

func (f *fakeDockerClient) ServerVersion(ctx context.Context) (types.Version, error) {
	if f.pingErr != nil {
		return types.Version{}, f.pingErr
	}
	return f.version, nil
}

func (f *fakeDockerClient) ImageInspectWithRaw(ctx context.Context, imageID string) (types.ImageInspect, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.images[imageID]
	if !ok {
		return types.ImageInspect{}, nil, errdefs.NotFound(fmt.Errorf("no such image: %s", imageID))
	}
	return img, nil, nil
}

func (f *fakeDockerClient) ImagePull(ctx context.Context, refStr string, options image.PullOptions) (io.ReadCloser, error) {
	if f.pullDelay > 0 {
		select {
		case <-time.After(f.pullDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulledRefs = append(f.pulledRefs, refStr)
	if _, exists := f.images[refStr]; !exists {
		digest := ""
		if idx := strings.Index(refStr, "@"); idx != -1 {
			digest = refStr
		}
		var repoDigests []string
		if digest != "" {
			repoDigests = []string{digest}
		}
		f.images[refStr] = types.ImageInspect{
			ID:          "sha256:pulled",
			RepoDigests: repoDigests,
		}
	}
	return io.NopCloser(strings.NewReader(`{"status":"Pull complete"}`)), nil
}

func (f *fakeDockerClient) ContainerCreate(
	ctx context.Context,
	cfg *container.Config,
	hostCfg *container.HostConfig,
	netCfg *network.NetworkingConfig,
	platform *ocispec.Platform,
	name string,
) (container.CreateResponse, error) {
	id := fmt.Sprintf("ctr-%d", atomic.AddInt64(&f.createSeq, 1))
	f.mu.Lock()
	f.containers[id] = &fakeContainerState{
		id:      id,
		running: false,
		cfg:     cfg,
		hostCfg: hostCfg,
	}
	f.mu.Unlock()
	return container.CreateResponse{ID: id}, nil
}

func (f *fakeDockerClient) ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.containers[containerID]
	if !ok {
		return errdefs.NotFound(fmt.Errorf("no such container: %s", containerID))
	}
	if f.startErr != nil {
		return f.startErr
	}
	st.running = true
	return nil
}

func (f *fakeDockerClient) ContainerInspect(ctx context.Context, containerID string) (types.ContainerJSON, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.containers[containerID]
	if !ok {
		return types.ContainerJSON{}, errdefs.NotFound(fmt.Errorf("no such container: %s", containerID))
	}
	return types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{
			ID:    containerID,
			State: &types.ContainerState{Running: st.running},
		},
	}, nil
}

func (f *fakeDockerClient) ContainerExecCreate(ctx context.Context, containerID string, options container.ExecOptions) (types.IDResponse, error) {
	execID := fmt.Sprintf("exec-%d", atomic.AddInt64(&f.execSeq, 1))
	f.mu.Lock()
	f.execs[execID] = fakeExecRecord{
		containerID: containerID,
		opts:        options,
	}
	f.mu.Unlock()
	return types.IDResponse{ID: execID}, nil
}

func (f *fakeDockerClient) ContainerExecAttach(ctx context.Context, execID string, config container.ExecAttachOptions) (types.HijackedResponse, error) {
	f.mu.Lock()
	rec, ok := f.execs[execID]
	handler := f.execHandler
	f.mu.Unlock()
	if !ok {
		return types.HijackedResponse{}, fmt.Errorf("unknown exec %s", execID)
	}

	stdoutText := "ok-out"
	stderrText := ""
	var delay time.Duration
	if handler != nil {
		stdoutText, stderrText, _, delay = handler(rec)
	}

	serverConn, clientConn := net.Pipe()
	go func() {
		defer serverConn.Close()
		if delay > 0 {
			time.Sleep(delay)
		}
		var muxBuf bytes.Buffer
		if stdoutText != "" {
			outW := stdcopy.NewStdWriter(&muxBuf, stdcopy.Stdout)
			_, _ = outW.Write([]byte(stdoutText))
		}
		if stderrText != "" {
			errW := stdcopy.NewStdWriter(&muxBuf, stdcopy.Stderr)
			_, _ = errW.Write([]byte(stderrText))
		}
		_, _ = serverConn.Write(muxBuf.Bytes())
	}()

	return types.NewHijackedResponse(clientConn, "application/vnd.docker.multiplexed-stream"), nil
}

func (f *fakeDockerClient) ContainerExecInspect(ctx context.Context, execID string) (container.ExecInspect, error) {
	f.mu.Lock()
	rec := f.execs[execID]
	handler := f.execHandler
	f.mu.Unlock()

	code := 0
	if handler != nil {
		_, _, code, _ = handler(rec)
	}
	return container.ExecInspect{
		ExecID:      execID,
		ContainerID: rec.containerID,
		Running:     false,
		ExitCode:    code,
	}, nil
}

func (f *fakeDockerClient) ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stoppedIDs = append(f.stoppedIDs, containerID)
	if st, ok := f.containers[containerID]; ok {
		st.running = false
	}
	return nil
}

func (f *fakeDockerClient) ContainerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedIDs = append(f.removedIDs, containerID)
	delete(f.containers, containerID)
	return nil
}

func (f *fakeDockerClient) ContainerList(ctx context.Context, options container.ListOptions) ([]types.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]types.Container, len(f.listedOrphans))
	copy(out, f.listedOrphans)
	return out, nil
}

func (f *fakeDockerClient) NetworkList(ctx context.Context, options network.ListOptions) ([]network.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]network.Summary, 0, len(f.networks))
	for _, n := range f.networks {
		out = append(out, n)
	}
	return out, nil
}

func (f *fakeDockerClient) NetworkCreate(ctx context.Context, name string, options network.CreateOptions) (network.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.networkCreateErr != nil {
		return network.CreateResponse{}, f.networkCreateErr
	}
	id := "net-" + name
	f.networks[name] = network.Summary{
		ID:       id,
		Name:     name,
		Driver:   options.Driver,
		Internal: options.Internal,
		Labels:   options.Labels,
	}
	return network.CreateResponse{ID: id}, nil
}

func (f *fakeDockerClient) NetworkRemove(ctx context.Context, networkID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, n := range f.networks {
		if n.ID == networkID || name == networkID {
			delete(f.networks, name)
		}
	}
	return nil
}

func (f *fakeDockerClient) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func sampleMediaSkill() *spec.SkillSpec {
	s, err := spec.Parse([]byte(`
name: media-kit
version: 1.0.0
image: jrottenberg/ffmpeg:6-alpine
entrypoints:
  - ffprobe
  - ffmpeg
permissions:
  network: none
  workspace: ro
  secrets:
    - MEDIA_API_KEY
  memory_mb: 256
  cpus: 1.5
`))
	if err != nil {
		panic(err)
	}
	return s
}

func TestDockerBackend_SandboxSecurityAndStdCopy(t *testing.T) {
	fake := newFakeDockerClient()
	fake.listedOrphans = []types.Container{
		{ID: "zombie-exited", State: "exited"},
		{ID: "peer-running", State: "running"},
	}

	var capturedExec fakeExecRecord
	fake.execHandler = func(rec fakeExecRecord) (string, string, int, time.Duration) {
		capturedExec = rec
		return `{"streams":[]}` + "\n", "ffprobe warning: sample\n", 2, 0
	}

	backend := newDockerBackendWithClient(fake)
	defer backend.Close()

	ctx := context.Background()
	if err := backend.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
	info, err := backend.InspectEngine(ctx)
	if err != nil {
		t.Fatalf("InspectEngine failed: %v", err)
	}
	if info.OSType != "linux" || info.APIVersion != "1.57" {
		t.Errorf("unexpected EngineInfo: %+v", info)
	}

	ws := t.TempDir()
	skill := sampleMediaSkill()

	res, err := backend.Exec(ctx, skill, ExecRequest{
		Entrypoint:   "ffprobe",
		Args:         []string{"-i", filepath.Join(ws, "clips", "demo.mp4")},
		WorkspaceDir: ws,
		Secrets: map[string]string{
			"MEDIA_API_KEY":      "allowed-token",
			"UNDECLARED_SSH_KEY": "must-never-leak",
		},
	})
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}

	// 1. Verify stdcopy demultiplexing of stdout, stderr, and non-zero exit code.
	if res.Stdout != "{\"streams\":[]}\n" {
		t.Errorf("Stdout = %q, want JSON stream output", res.Stdout)
	}
	if res.Stderr != "ffprobe warning: sample\n" {
		t.Errorf("Stderr = %q, want stderr warning", res.Stderr)
	}
	if res.ExitCode != 2 {
		t.Errorf("ExitCode = %d, want 2", res.ExitCode)
	}

	// 2. Verify auto-pull and zombie cleanup (only exited orphan removed, running peer untouched).
	if len(fake.pulledRefs) != 1 || fake.pulledRefs[0] != "jrottenberg/ffmpeg:6-alpine" {
		t.Errorf("pulledRefs = %v, want [jrottenberg/ffmpeg:6-alpine]", fake.pulledRefs)
	}
	if !reflect.DeepEqual(fake.removedIDs, []string{"zombie-exited"}) {
		t.Errorf("removedIDs after startup cleanup = %v, want [zombie-exited]", fake.removedIDs)
	}

	// 3. Verify least-privilege container creation parameters.
	st := fake.containers["ctr-1"]
	if st == nil {
		t.Fatal("expected ctr-1 in fake containers")
	}
	if st.cfg.Labels[LabelManagedBy] != ManagedByValue {
		t.Errorf("missing managed-by=skrun label: %v", st.cfg.Labels)
	}
	if !st.cfg.NetworkDisabled || st.hostCfg.NetworkMode != "none" {
		t.Errorf("expected network isolation (none), got disabled=%v mode=%q", st.cfg.NetworkDisabled, st.hostCfg.NetworkMode)
	}
	if !reflect.DeepEqual([]string(st.hostCfg.CapDrop), []string{"ALL"}) {
		t.Errorf("CapDrop = %v, want [ALL]", st.hostCfg.CapDrop)
	}
	if !st.hostCfg.ReadonlyRootfs {
		t.Error("expected ReadonlyRootfs = true")
	}
	if st.hostCfg.Resources.Memory != 256*1024*1024 {
		t.Errorf("Memory = %d, want %d", st.hostCfg.Resources.Memory, 256*1024*1024)
	}
	if st.hostCfg.Resources.NanoCPUs != 1_500_000_000 {
		t.Errorf("NanoCPUs = %d, want 1500000000", st.hostCfg.Resources.NanoCPUs)
	}
	if len(st.hostCfg.Mounts) != 1 || st.hostCfg.Mounts[0].Type != mount.TypeBind || !st.hostCfg.Mounts[0].ReadOnly || st.hostCfg.Mounts[0].Target != "/workspace" {
		t.Errorf("unexpected workspace mount config: %+v", st.hostCfg.Mounts)
	}

	// 4. Verify secret whitelist filtering and argv execution.
	wantCmd := []string{"ffprobe", "-i", "/workspace/clips/demo.mp4"}
	if !reflect.DeepEqual(capturedExec.opts.Cmd, wantCmd) {
		t.Errorf("Exec Cmd = %v, want %v", capturedExec.opts.Cmd, wantCmd)
	}
	wantEnv := []string{"MEDIA_API_KEY=allowed-token"}
	if !reflect.DeepEqual(capturedExec.opts.Env, wantEnv) {
		t.Errorf("Exec Env = %v, want strictly whitelisted %v", capturedExec.opts.Env, wantEnv)
	}
}

func TestDockerBackend_WarmPoolReuseConcurrencyAndTTL(t *testing.T) {
	fake := newFakeDockerClient()
	fake.pullDelay = 15 * time.Millisecond
	backend := newDockerBackendWithClient(fake, WithIdleTTL(60*time.Millisecond), WithOrphanCleanupOnStart(false))
	defer backend.Close()

	skill, err := spec.Parse([]byte(`
name: echo-skill
image: alpine:3.20
entrypoints:
  - echo
`))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent cold-start burst should coalesce into a single container creation.
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := backend.Exec(context.Background(), skill, ExecRequest{
				Entrypoint: "echo",
				Args:       []string{fmt.Sprintf("hi-%d", idx)},
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Exec failed: %v", err)
	}

	if got := atomic.LoadInt64(&fake.createSeq); got != 1 {
		t.Errorf("ContainerCreate count = %d, want 1 (warm pool coalescing)", got)
	}
	if got := atomic.LoadInt64(&fake.execSeq); got != workers {
		t.Errorf("ContainerExecCreate count = %d, want %d", got, workers)
	}
	if backend.WarmPoolSize() != 1 {
		t.Errorf("WarmPoolSize = %d, want 1", backend.WarmPoolSize())
	}

	// 2. Wait for idle TTL expiration and verify automatic container destruction.
	// onIdleTimeout deletes the pool entry before calling stopAndRemoveContainer,
	// so wait until both pool eviction and Docker ContainerRemove have completed.
	deadline := time.Now().Add(2 * time.Second)
	var removedCount int
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		removedCount = len(fake.removedIDs)
		fake.mu.Unlock()
		if backend.WarmPoolSize() == 0 && removedCount == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if backend.WarmPoolSize() != 0 {
		t.Fatalf("expected warm pool to evict idle container after TTL, size = %d", backend.WarmPoolSize())
	}
	if removedCount != 1 {
		t.Errorf("removed container count after TTL = %d, want 1", removedCount)
	}
}

func TestDockerBackend_WorkspaceSwitchAndCrashRecovery(t *testing.T) {
	fake := newFakeDockerClient()
	backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
	defer backend.Close()

	skill := sampleMediaSkill()
	ws1 := t.TempDir()
	ws2 := t.TempDir()

	// Call in ws1 -> creates ctr-1.
	if _, err := backend.Exec(context.Background(), skill, ExecRequest{
		Entrypoint:   "ffprobe",
		Args:         []string{"-i", "a.mp4"},
		WorkspaceDir: ws1,
	}); err != nil {
		t.Fatalf("Exec ws1 failed: %v", err)
	}

	// Simulate ctr-1 crashing unexpectedly -> next call in ws1 must transparently recreate ctr-2.
	fake.mu.Lock()
	fake.containers["ctr-1"].running = false
	fake.mu.Unlock()

	if _, err := backend.Exec(context.Background(), skill, ExecRequest{
		Entrypoint:   "ffprobe",
		Args:         []string{"-i", "a.mp4"},
		WorkspaceDir: ws1,
	}); err != nil {
		t.Fatalf("Exec after crash failed: %v", err)
	}
	if got := atomic.LoadInt64(&fake.createSeq); got != 2 {
		t.Errorf("createSeq after crash recovery = %d, want 2", got)
	}

	// Switch to ws2 -> fingerprint changes, must evict ctr-2 and create ctr-3 mounted to ws2.
	if _, err := backend.Exec(context.Background(), skill, ExecRequest{
		Entrypoint:   "ffprobe",
		Args:         []string{"-i", "b.mp4"},
		WorkspaceDir: ws2,
	}); err != nil {
		t.Fatalf("Exec ws2 failed: %v", err)
	}
	if got := atomic.LoadInt64(&fake.createSeq); got != 3 {
		t.Errorf("createSeq after workspace switch = %d, want 3", got)
	}
}

func TestDockerBackend_FailClosedAndTimeouts(t *testing.T) {
	t.Run("network allowlist fails closed when proxy is disabled", func(t *testing.T) {
		fake := newFakeDockerClient()
		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false), WithEgressProxy(false))
		defer backend.Close()

		allowlistSkill, err := spec.Parse([]byte(`
name: api-client
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  network: allowlist
  allowed_domains: ["api.example.com"]
`))
		if err != nil {
			t.Fatal(err)
		}

		_, err = backend.Exec(context.Background(), allowlistSkill, ExecRequest{Entrypoint: "echo", Args: []string{"hi"}})
		if err == nil || !strings.Contains(err.Error(), "refusing to fall back to unrestricted network") {
			t.Fatalf("expected fail-closed allowlist error, got: %v", err)
		}
	})

	t.Run("digest mismatch rejected", func(t *testing.T) {
		fake := newFakeDockerClient()
		const wantDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		pinnedRef := "alpine:3.20@" + wantDigest
		fake.images[pinnedRef] = types.ImageInspect{
			ID:          "sha256:tampered",
			RepoDigests: []string{"alpine@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"},
		}

		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
		defer backend.Close()

		pinnedSkill, err := spec.Parse([]byte(fmt.Sprintf(`
name: pinned
image: alpine:3.20
digest: %s
entrypoints: ["echo"]
`, wantDigest)))
		if err != nil {
			t.Fatal(err)
		}

		_, err = backend.Exec(context.Background(), pinnedSkill, ExecRequest{Entrypoint: "echo", Args: []string{"ok"}})
		if err == nil || !strings.Contains(err.Error(), "digest verification failed") {
			t.Fatalf("expected digest verification error, got: %v", err)
		}
	})

	t.Run("rejects undeclared entrypoint and out-of-workspace Windows host path", func(t *testing.T) {
		fake := newFakeDockerClient()
		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
		defer backend.Close()

		skill := sampleMediaSkill()
		ws := t.TempDir()

		if _, err := backend.Exec(context.Background(), skill, ExecRequest{
			Entrypoint:   "sh",
			Args:         []string{"-c", "id"},
			WorkspaceDir: ws,
		}); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Fatalf("expected entrypoint rejection, got: %v", err)
		}

		if _, err := backend.Exec(context.Background(), skill, ExecRequest{
			Entrypoint:   "ffprobe",
			Args:         []string{`Z:\outside\secret.mp4`},
			WorkspaceDir: ws,
		}); err == nil || !strings.Contains(err.Error(), "escapes workspace boundary") {
			t.Fatalf("expected host path escape rejection, got: %v", err)
		}

		if _, err := backend.Exec(context.Background(), skill, ExecRequest{
			Entrypoint:   "ffprobe",
			Args:         []string{`--input=Z:\outside\secret.mp4`},
			WorkspaceDir: ws,
		}); err == nil || !strings.Contains(err.Error(), "escapes workspace boundary") {
			t.Fatalf("expected --flag=host-path escape rejection, got: %v", err)
		}

		if _, err := backend.Exec(context.Background(), skill, ExecRequest{
			Entrypoint:   "ffprobe",
			Args:         []string{`--input=\\server\share\secret.mp4`},
			WorkspaceDir: ws,
		}); err == nil || !strings.Contains(err.Error(), "escapes workspace boundary") {
			t.Fatalf("expected --flag=UNC escape rejection, got: %v", err)
		}

		// Rewrites --flag=<workspace-path> into /workspace/... while allowing benign colon flags like --codec=v:0.
		var captured fakeExecRecord
		fake.execHandler = func(rec fakeExecRecord) (string, string, int, time.Duration) {
			captured = rec
			return "ok", "", 0, 0
		}
		if _, err := backend.Exec(context.Background(), skill, ExecRequest{
			Entrypoint:   "ffprobe",
			Args:         []string{"--input=" + filepath.Join(ws, "clips", "demo.mp4"), "--codec=v:0", "a:0"},
			WorkspaceDir: ws,
		}); err != nil {
			t.Fatalf("Exec with --flag=<ws-path> and colon specifiers failed: %v", err)
		}
		wantCmd := []string{"ffprobe", "--input=/workspace/clips/demo.mp4", "--codec=v:0", "a:0"}
		if !reflect.DeepEqual(captured.opts.Cmd, wantCmd) {
			t.Errorf("Exec Cmd = %v, want %v", captured.opts.Cmd, wantCmd)
		}
	})

	t.Run("requested timeout cannot exceed skill permissions.timeout_sec", func(t *testing.T) {
		skill, err := spec.Parse([]byte(`
name: bounded-skill
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  timeout_sec: 45
`))
		if err != nil {
			t.Fatal(err)
		}
		if got := effectiveExecTimeout(skill, 0); got != 45*time.Second {
			t.Errorf("effectiveExecTimeout(0) = %v, want 45s", got)
		}
		if got := effectiveExecTimeout(skill, 15*time.Second); got != 15*time.Second {
			t.Errorf("effectiveExecTimeout(15s) = %v, want 15s (tightened)", got)
		}
		if got := effectiveExecTimeout(skill, 2*time.Hour); got != 45*time.Second {
			t.Errorf("effectiveExecTimeout(2h) = %v, want 45s (clamped to timeout_sec)", got)
		}
	})

	t.Run("execution timeout interrupts blocked stream and evicts warm container", func(t *testing.T) {
		fake := newFakeDockerClient()
		calls := 0
		fake.execHandler = func(rec fakeExecRecord) (string, string, int, time.Duration) {
			calls++
			if calls == 1 {
				return "slow", "", 0, 500 * time.Millisecond
			}
			return "fast-ok", "", 0, 0
		}
		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
		defer backend.Close()

		skill, _ := spec.Parse([]byte(`
name: slow-skill
image: alpine:3.20
entrypoints: ["sleep"]
`))
		_, err := backend.Exec(context.Background(), skill, ExecRequest{
			Entrypoint: "sleep",
			Args:       []string{"10"},
			Timeout:    40 * time.Millisecond,
		})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
		}
		if backend.WarmPoolSize() != 0 {
			t.Fatalf("expected timed-out warm container to be evicted, WarmPoolSize = %d", backend.WarmPoolSize())
		}
		fake.mu.Lock()
		removedCount := len(fake.removedIDs)
		fake.mu.Unlock()
		if removedCount != 1 {
			t.Fatalf("expected timed-out container to be stopped and removed, removedCount = %d", removedCount)
		}

		// Subsequent call creates a clean replacement container.
		res, err := backend.Exec(context.Background(), skill, ExecRequest{Entrypoint: "sleep", Args: []string{"1"}})
		if err != nil || res.Stdout != "fast-ok" {
			t.Fatalf("expected clean recovery after timeout eviction: res=%+v err=%v", res, err)
		}
		if fake.createSeq != 2 {
			t.Errorf("expected fresh container after timeout eviction, createSeq = %d, want 2", fake.createSeq)
		}
	})

	t.Run("configurable tmpfs_mb, shm_mb, and pids_limit apply to HostConfig and fingerprint", func(t *testing.T) {
		fake := newFakeDockerClient()
		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
		defer backend.Close()

		skill, err := spec.Parse([]byte(`
name: heavy-skill
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  memory_mb: 2048
  cpus: 2.0
  tmpfs_mb: 1024
  shm_mb: 512
  pids_limit: 512
  timeout_sec: 600
`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Exec(context.Background(), skill, ExecRequest{Entrypoint: "echo", Args: []string{"ok"}}); err != nil {
			t.Fatalf("Exec failed: %v", err)
		}

		fake.mu.Lock()
		ctr := fake.containers["ctr-1"]
		fake.mu.Unlock()
		if ctr == nil {
			t.Fatal("expected ctr-1")
		}
		if ctr.hostCfg.Tmpfs["/tmp"] != "rw,noexec,nosuid,size=1024m" {
			t.Errorf("Tmpfs[/tmp] = %q, want rw,noexec,nosuid,size=1024m", ctr.hostCfg.Tmpfs["/tmp"])
		}
		if ctr.hostCfg.ShmSize != 512*1024*1024 {
			t.Errorf("ShmSize = %d, want %d", ctr.hostCfg.ShmSize, 512*1024*1024)
		}
		if ctr.hostCfg.Resources.PidsLimit == nil || *ctr.hostCfg.Resources.PidsLimit != 512 {
			t.Errorf("PidsLimit = %v, want 512", ctr.hostCfg.Resources.PidsLimit)
		}

		// Changing ShmMB invalidates the warm-pool fingerprint and recreates the container.
		skill.Permissions.ShmMB = 1024
		if _, err := backend.Exec(context.Background(), skill, ExecRequest{Entrypoint: "echo", Args: []string{"ok"}}); err != nil {
			t.Fatalf("Exec after ShmMB change failed: %v", err)
		}
		if fake.createSeq != 2 {
			t.Errorf("expected container recreation on ShmMB change, createSeq = %d, want 2", fake.createSeq)
		}
	})
}

func TestDockerBackend_ListManagedContainers(t *testing.T) {
	fake := newFakeDockerClient()
	fake.listedOrphans = []types.Container{
		{
			ID:      "abcdef1234567890",
			Image:   "jrottenberg/ffmpeg:6-alpine",
			State:   "running",
			Status:  "Up 2 minutes",
			Created: 1700000000,
			Labels: map[string]string{
				LabelManagedBy: ManagedByValue,
				LabelSkillName: "media-kit",
			},
		},
	}

	backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
	defer backend.Close()

	list, err := backend.ListManagedContainers(context.Background())
	if err != nil {
		t.Fatalf("ListManagedContainers: %v", err)
	}
	if len(list) != 1 || list[0].ID != "abcdef123456" || list[0].SkillName != "media-kit" {
		t.Errorf("unexpected managed containers: %+v", list)
	}
}

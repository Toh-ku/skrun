package runtime

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"

	"github.com/tohku/skrun/internal/runtime/egress"
	"github.com/tohku/skrun/internal/spec"
)

type stubProxyListener struct {
	closed chan struct{}
	once   sync.Once
}

func newStubProxyListener() *stubProxyListener {
	return &stubProxyListener{closed: make(chan struct{})}
}

func (l *stubProxyListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *stubProxyListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *stubProxyListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 19443}
}

func offlineEgressStarter() egressProxyStarter {
	return func(cfg egress.Config, _ string) (*egress.Proxy, error) {
		p := egress.NewProxy(cfg)
		if err := p.StartListener(newStubProxyListener()); err != nil {
			return nil, err
		}
		return p, nil
	}
}

func TestDockerBackend_EgressAllowlistIsolatedNetworkAndProxyEnv(t *testing.T) {
	fake := newFakeDockerClient()
	fake.images["alpine:3.20"] = types.ImageInspect{ID: "sha256:alpine"}
	fake.images["mcp/github:1.0"] = types.ImageInspect{ID: "sha256:github"}

	backend := newDockerBackendWithClient(
		fake,
		WithOrphanCleanupOnStart(false),
		withEgressProxyStarter(offlineEgressStarter()),
	)
	defer backend.Close()

	// 1. Command-mode skill with network: allowlist creates Internal=true network and injects HTTP_PROXY/HTTPS_PROXY.
	cmdSkill, err := spec.Parse([]byte(`
name: api-tool
image: alpine:3.20
permissions:
  network: allowlist
  allowed_domains:
    - api.github.com
    - "*.githubusercontent.com"
tools:
  - name: fetch
    command: ["echo", "ok"]
`))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := backend.Invoke(context.Background(), cmdSkill, InvokeRequest{ToolName: "fetch"}); err != nil {
		t.Fatalf("Invoke allowlist command skill failed: %v", err)
	}

	fake.mu.Lock()
	netSummary, ok := fake.networks[AllowlistNetworkName]
	var cmdCtr *fakeContainerState
	for _, c := range fake.containers {
		cmdCtr = c
	}
	var lastExec fakeExecRecord
	for _, e := range fake.execs {
		lastExec = e
	}
	fake.mu.Unlock()

	if !ok {
		t.Fatalf("expected isolated network %q to be created", AllowlistNetworkName)
	}
	if !netSummary.Internal {
		t.Error("allowlist Docker network must have Internal=true to prevent direct internet bypass")
	}
	if netSummary.Labels[LabelManagedBy] != ManagedByValue {
		t.Errorf("allowlist network missing managed-by=skrun label: %#v", netSummary.Labels)
	}
	if cmdCtr.hostCfg.NetworkMode != container.NetworkMode(AllowlistNetworkName) {
		t.Errorf("container NetworkMode = %q, want %q", cmdCtr.hostCfg.NetworkMode, AllowlistNetworkName)
	}
	if cmdCtr.cfg.NetworkDisabled {
		t.Error("expected NetworkDisabled=false for allowlist container attached to internal network")
	}
	if len(cmdCtr.hostCfg.ExtraHosts) != 1 || cmdCtr.hostCfg.ExtraHosts[0] != "host.docker.internal:host-gateway" {
		t.Errorf("unexpected ExtraHosts: %#v", cmdCtr.hostCfg.ExtraHosts)
	}
	if !hasEnvPrefix(cmdCtr.cfg.Env, "HTTPS_PROXY=http://") || !hasEnvPrefix(lastExec.opts.Env, "HTTP_PROXY=http://") {
		t.Errorf("expected HTTP_PROXY/HTTPS_PROXY injected into container & exec env; ctr=%v exec=%v", cmdCtr.cfg.Env, lastExec.opts.Env)
	}

	// 2. Updating allowed_domains changes sandbox fingerprint and recreates the warm-pool container.
	cmdSkill.Permissions.AllowedDomains = []string{"api.github.com"}
	if _, err := backend.Invoke(context.Background(), cmdSkill, InvokeRequest{ToolName: "fetch"}); err != nil {
		t.Fatalf("Invoke after allowed_domains update failed: %v", err)
	}
	if fake.createSeq != 2 {
		t.Errorf("expected container recreation on allowed_domains change, createSeq = %d, want 2", fake.createSeq)
	}

	// 3. mode: mcp-stdio skill with network: allowlist also attaches to internal network + proxy env.
	mcpSkill, err := spec.Parse([]byte(`
name: github-mcp
image: mcp/github:1.0
mode: mcp-stdio
permissions:
  network: allowlist
  allowed_domains:
    - api.github.com
`))
	if err != nil {
		t.Fatal(err)
	}
	sess, err := backend.OpenStdioSession(context.Background(), mcpSkill, StdioSessionRequest{})
	if err != nil {
		t.Fatalf("OpenStdioSession allowlist failed: %v", err)
	}
	defer sess.Close()

	fake.mu.Lock()
	var mcpCtr *fakeContainerState
	for _, c := range fake.containers {
		if c.cfg.Labels[LabelSkillName] == "github-mcp" {
			mcpCtr = c
		}
	}
	fake.mu.Unlock()
	if mcpCtr == nil {
		t.Fatal("expected github-mcp container")
	}
	if mcpCtr.hostCfg.NetworkMode != container.NetworkMode(AllowlistNetworkName) {
		t.Errorf("mcp-stdio NetworkMode = %q, want %q", mcpCtr.hostCfg.NetworkMode, AllowlistNetworkName)
	}
	if !hasEnvPrefix(mcpCtr.cfg.Env, "HTTPS_PROXY=http://") {
		t.Errorf("mcp-stdio missing HTTPS_PROXY env: %v", mcpCtr.cfg.Env)
	}
}

func TestDockerBackend_EgressAllowlistFailClosedOnNetworkErrors(t *testing.T) {
	skill, err := spec.Parse([]byte(`
name: api-tool
image: alpine:3.20
permissions:
  network: allowlist
  allowed_domains: ["api.github.com"]
tools:
  - name: fetch
    command: ["echo", "ok"]
`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("fails closed when NetworkCreate fails", func(t *testing.T) {
		fake := newFakeDockerClient()
		fake.networkCreateErr = errors.New("network quota exceeded")
		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false), withEgressProxyStarter(offlineEgressStarter()))
		defer backend.Close()

		_, err := backend.Invoke(context.Background(), skill, InvokeRequest{ToolName: "fetch"})
		if err == nil || !strings.Contains(err.Error(), "refusing to fall back to unrestricted network") {
			t.Fatalf("expected fail-closed error, got: %v", err)
		}
	})

	t.Run("fails closed if pre-existing allowlist network is non-internal", func(t *testing.T) {
		fake := newFakeDockerClient()
		fake.networks[AllowlistNetworkName] = network.Summary{
			ID:       "net-bad",
			Name:     AllowlistNetworkName,
			Internal: false,
		}
		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false), withEgressProxyStarter(offlineEgressStarter()))
		defer backend.Close()

		_, err := backend.Invoke(context.Background(), skill, InvokeRequest{ToolName: "fetch"})
		if err == nil || !strings.Contains(err.Error(), "not internal-only") {
			t.Fatalf("expected non-internal network rejection, got: %v", err)
		}
	})
}

func hasEnvPrefix(env []string, prefix string) bool {
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

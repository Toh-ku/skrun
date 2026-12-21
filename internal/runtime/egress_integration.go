package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"

	"github.com/tohku/skrun/internal/runtime/egress"
	"github.com/tohku/skrun/internal/spec"
)

const (
	// AllowlistNetworkName is the isolated Docker internal network used for network: allowlist skills.
	// Internal=true prevents containers from routing directly to the public internet (ADR-0011).
	AllowlistNetworkName = "skrun-allowlist-internal"
	// DefaultProxyGatewayHost is the container-side hostname pointing to the host egress proxy.
	DefaultProxyGatewayHost = "host.docker.internal"
	// DefaultProxyListenAddr binds the host-side egress proxy on an ephemeral port (auth enforced per session).
	DefaultProxyListenAddr = "0.0.0.0:0"
)

type allowlistBinding struct {
	networkName string
	proxyEnv    []string
	proxyUser   string
}

type egressProxyStarter func(cfg egress.Config, listenAddr string) (*egress.Proxy, error)

// WithEgressProxy enables or disables the built-in domain-allowlist egress proxy (default: true).
// When disabled, skills requesting network: allowlist fail closed.
func WithEgressProxy(enabled bool) DockerOption {
	return func(b *DockerBackend) {
		b.egressEnabled = enabled
	}
}

// WithEgressBlockHandler registers a callback invoked whenever the allowlist egress proxy
// blocks a disallowed domain, port, or SSRF private/metadata IP (suitable for audit logging).
func WithEgressBlockHandler(fn func(egress.BlockEvent)) DockerOption {
	return func(b *DockerBackend) {
		b.egressOnBlock = fn
	}
}

// WithEgressProxyListenAddr overrides the host listen address for the egress proxy.
func WithEgressProxyListenAddr(addr string) DockerOption {
	return func(b *DockerBackend) {
		if strings.TrimSpace(addr) != "" {
			b.egressListenAddr = strings.TrimSpace(addr)
		}
	}
}

// WithEgressProxyGatewayHost overrides the hostname injected into container HTTP_PROXY/HTTPS_PROXY URLs.
func WithEgressProxyGatewayHost(host string) DockerOption {
	return func(b *DockerBackend) {
		if strings.TrimSpace(host) != "" {
			b.egressGatewayHost = strings.TrimSpace(host)
		}
	}
}

func withEgressProxyStarter(starter egressProxyStarter) DockerOption {
	return func(b *DockerBackend) {
		b.egressStarter = starter
	}
}

func defaultEgressProxyStarter(cfg egress.Config, listenAddr string) (*egress.Proxy, error) {
	p := egress.NewProxy(cfg)
	if err := p.Start(listenAddr); err != nil {
		return nil, err
	}
	return p, nil
}

func (b *DockerBackend) prepareAllowlistBinding(ctx context.Context, skill *spec.SkillSpec) (*allowlistBinding, error) {
	if skill.Permissions.Network != spec.NetworkAllowlist {
		return nil, nil
	}
	if !b.egressEnabled {
		return nil, fmt.Errorf("skill %q requests network mode %q, which requires the outbound domain-filtering proxy (disabled); refusing to fall back to unrestricted network", skill.Name, spec.NetworkAllowlist)
	}
	if len(skill.Permissions.AllowedDomains) == 0 {
		return nil, fmt.Errorf("skill %q requests network mode %q without allowed_domains; refusing to fall back to unrestricted network", skill.Name, spec.NetworkAllowlist)
	}

	proxy, err := b.ensureEgressProxy()
	if err != nil {
		return nil, fmt.Errorf("start egress allowlist proxy for skill %q (refusing to fall back to unrestricted network): %w", skill.Name, err)
	}

	if err := b.ensureAllowlistNetwork(ctx); err != nil {
		return nil, fmt.Errorf("prepare isolated allowlist network for skill %q (refusing to fall back to unrestricted network): %w", skill.Name, err)
	}

	user, pass, err := proxy.RegisterSkill(skill.Name, skill.Permissions.AllowedDomains)
	if err != nil {
		return nil, fmt.Errorf("register skill %q on egress proxy: %w", skill.Name, err)
	}

	port := proxy.Port()
	if port <= 0 {
		proxy.Unregister(user)
		return nil, errors.New("egress proxy did not expose a valid TCP port")
	}

	gwHost := b.egressGatewayHost
	if gwHost == "" {
		gwHost = DefaultProxyGatewayHost
	}
	proxyURL := (&url.URL{
		Scheme: "http",
		User:   url.UserPassword(user, pass),
		Host:   fmt.Sprintf("%s:%d", gwHost, port),
	}).String()

	return &allowlistBinding{
		networkName: AllowlistNetworkName,
		proxyUser:   user,
		proxyEnv: []string{
			"HTTP_PROXY=" + proxyURL,
			"HTTPS_PROXY=" + proxyURL,
			"http_proxy=" + proxyURL,
			"https_proxy=" + proxyURL,
			"NO_PROXY=localhost,127.0.0.1",
			"no_proxy=localhost,127.0.0.1",
		},
	}, nil
}

func (b *DockerBackend) ensureEgressProxy() (*egress.Proxy, error) {
	b.egressMu.Lock()
	defer b.egressMu.Unlock()

	if b.egressProxy != nil {
		return b.egressProxy, nil
	}

	starter := b.egressStarter
	if starter == nil {
		starter = defaultEgressProxyStarter
	}
	listenAddr := b.egressListenAddr
	if listenAddr == "" {
		listenAddr = DefaultProxyListenAddr
	}
	proxy, err := starter(egress.Config{
		ListenAddr: listenAddr,
		OnBlock:    b.egressOnBlock,
	}, listenAddr)
	if err != nil {
		return nil, err
	}
	b.egressProxy = proxy
	return proxy, nil
}

func (b *DockerBackend) ensureAllowlistNetwork(ctx context.Context) error {
	f := filters.NewArgs(filters.Arg("name", AllowlistNetworkName))
	existing, err := b.cli.NetworkList(ctx, network.ListOptions{Filters: f})
	if err != nil {
		return fmt.Errorf("list docker networks: %w", err)
	}
	for _, netSummary := range existing {
		if netSummary.Name == AllowlistNetworkName {
			if !netSummary.Internal {
				return fmt.Errorf("existing network %q is not internal-only (refusing to bypass allowlist isolation)", AllowlistNetworkName)
			}
			return nil
		}
	}

	_, err = b.cli.NetworkCreate(ctx, AllowlistNetworkName, network.CreateOptions{
		Driver:   "bridge",
		Internal: true,
		Labels: map[string]string{
			LabelManagedBy: ManagedByValue,
		},
	})
	if err != nil {
		return fmt.Errorf("create internal network %q: %w", AllowlistNetworkName, err)
	}
	return nil
}

func (b *DockerBackend) unregisterProxyUser(user string) {
	if user == "" {
		return
	}
	b.egressMu.Lock()
	p := b.egressProxy
	b.egressMu.Unlock()
	if p != nil {
		p.Unregister(user)
	}
}

func (b *DockerBackend) closeEgressProxy() error {
	b.egressMu.Lock()
	p := b.egressProxy
	b.egressProxy = nil
	b.egressMu.Unlock()
	if p != nil {
		return p.Close()
	}
	return nil
}

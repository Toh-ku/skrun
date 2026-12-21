package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/spec"
)

type upstreamEntry struct {
	skillName   string
	fingerprint string

	stdioSess  runtime.StdioSession
	clientSess *mcp.ClientSession

	ready   chan struct{}
	initErr error

	inUse   int
	evicted bool
	timer   *time.Timer
}

// stdioClientPool manages warm upstream MCP ClientSessions backed by mode: "mcp-stdio"
// containers (ADR-0008), enforcing idle TTL eviction, crash recovery, and clean shutdown.
type stdioClientPool struct {
	backend runtime.MCPStdioBackend
	idleTTL time.Duration
	version string

	mu      sync.Mutex
	closed  bool
	entries map[string]*upstreamEntry
}

func newStdioClientPool(backend runtime.MCPStdioBackend, idleTTL time.Duration, version string) *stdioClientPool {
	if idleTTL <= 0 {
		idleTTL = DefaultIdleTTL
	}
	if version == "" {
		version = DefaultVersion
	}
	return &stdioClientPool{
		backend: backend,
		idleTTL: idleTTL,
		version: version,
		entries: make(map[string]*upstreamEntry),
	}
}

func (p *stdioClientPool) acquire(ctx context.Context, skill *spec.SkillSpec, workspaceDir string, secrets map[string]string) (*upstreamEntry, error) {
	if p == nil || p.backend == nil {
		return nil, fmt.Errorf("runtime backend does not support %q mode skills", spec.ModeMCPStdio)
	}
	fp := computeUpstreamFingerprint(skill, workspaceDir, secrets)

	for attempt := 0; attempt < 2; attempt++ {
		var staleToClose *upstreamEntry

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errors.New("gateway upstream mcp-stdio pool is closed")
		}

		existing, ok := p.entries[skill.Name]
		if ok && existing.fingerprint != fp {
			existing.evicted = true
			if existing.timer != nil {
				existing.timer.Stop()
			}
			delete(p.entries, skill.Name)
			if existing.inUse == 0 {
				staleToClose = existing
			}
			ok = false
		}

		if ok {
			existing.inUse++
			if existing.timer != nil {
				existing.timer.Stop()
			}
			p.mu.Unlock()

			select {
			case <-existing.ready:
			case <-ctx.Done():
				p.release(existing)
				return nil, ctx.Err()
			}

			if existing.initErr != nil {
				p.release(existing)
				return nil, existing.initErr
			}

			if attempt == 0 && !isSessionAlive(existing.stdioSess) {
				p.evictEntry(existing)
				p.release(existing)
				continue
			}
			return existing, nil
		}

		created := &upstreamEntry{
			skillName:   skill.Name,
			fingerprint: fp,
			ready:       make(chan struct{}),
			inUse:       1,
		}
		p.entries[skill.Name] = created
		p.mu.Unlock()

		if staleToClose != nil {
			<-staleToClose.ready
			closeUpstreamResources(staleToClose)
		}

		stdioSess, clientSess, startErr := p.startUpstream(ctx, skill, workspaceDir, secrets)

		p.mu.Lock()
		created.stdioSess = stdioSess
		created.clientSess = clientSess
		created.initErr = startErr
		if startErr != nil {
			created.evicted = true
			if p.entries[skill.Name] == created {
				delete(p.entries, skill.Name)
			}
		}
		close(created.ready)
		isClosed := p.closed
		p.mu.Unlock()

		if startErr != nil {
			p.release(created)
			return nil, startErr
		}
		if isClosed {
			closeUpstreamResources(created)
			p.release(created)
			return nil, errors.New("gateway upstream mcp-stdio pool closed during startup")
		}
		return created, nil
	}

	return nil, fmt.Errorf("failed to acquire healthy mcp-stdio session for skill %q", skill.Name)
}

func (p *stdioClientPool) startUpstream(
	ctx context.Context,
	skill *spec.SkillSpec,
	workspaceDir string,
	secrets map[string]string,
) (runtime.StdioSession, *mcp.ClientSession, error) {
	stdioSess, err := p.backend.OpenStdioSession(ctx, skill, runtime.StdioSessionRequest{
		WorkspaceDir: workspaceDir,
		Secrets:      secrets,
	})
	if err != nil {
		return nil, nil, err
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "skrun-gateway",
		Version: p.version,
	}, nil)
	transport := &mcp.IOTransport{
		Reader: stdioSess.Stdout(),
		Writer: stdioSess.Stdin(),
	}

	clientSess, err := client.Connect(ctx, transport, nil)
	if err != nil {
		stderrDetail := strings.TrimSpace(stdioSess.Stderr())
		_ = stdioSess.Close()
		if stderrDetail != "" {
			return nil, nil, fmt.Errorf("connect upstream mcp-stdio skill %q: %w (stderr: %s)", skill.Name, err, stderrDetail)
		}
		return nil, nil, fmt.Errorf("connect upstream mcp-stdio skill %q: %w", skill.Name, err)
	}
	return stdioSess, clientSess, nil
}

func (p *stdioClientPool) release(entry *upstreamEntry) {
	var shouldClose bool

	p.mu.Lock()
	entry.inUse--
	if entry.inUse == 0 {
		if entry.evicted || p.closed {
			shouldClose = true
		} else {
			if entry.timer != nil {
				entry.timer.Stop()
			}
			entry.timer = time.AfterFunc(p.idleTTL, func() {
				p.onIdleTimeout(entry)
			})
		}
	}
	p.mu.Unlock()

	if shouldClose {
		closeUpstreamResources(entry)
	}
}

func (p *stdioClientPool) onIdleTimeout(entry *upstreamEntry) {
	p.mu.Lock()
	if entry.inUse > 0 || entry.evicted || p.closed {
		p.mu.Unlock()
		return
	}
	entry.evicted = true
	if p.entries[entry.skillName] == entry {
		delete(p.entries, entry.skillName)
	}
	p.mu.Unlock()

	closeUpstreamResources(entry)
}

func (p *stdioClientPool) evictEntry(entry *upstreamEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry.evicted = true
	if entry.timer != nil {
		entry.timer.Stop()
	}
	if p.entries[entry.skillName] == entry {
		delete(p.entries, entry.skillName)
	}
}

// evictUninstalled removes cached upstream sessions for skills that have been uninstalled.
func (p *stdioClientPool) evictUninstalled(activeSkills map[string]struct{}) {
	if p == nil {
		return
	}
	var toClose []*upstreamEntry

	p.mu.Lock()
	for name, entry := range p.entries {
		if _, exists := activeSkills[name]; !exists {
			entry.evicted = true
			if entry.timer != nil {
				entry.timer.Stop()
			}
			delete(p.entries, name)
			if entry.inUse == 0 {
				toClose = append(toClose, entry)
			}
		}
	}
	p.mu.Unlock()

	for _, entry := range toClose {
		<-entry.ready
		closeUpstreamResources(entry)
	}
}

// Close terminates all cached upstream MCP sessions and underlying containers.
func (p *stdioClientPool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	entries := make([]*upstreamEntry, 0, len(p.entries))
	for name, entry := range p.entries {
		entry.evicted = true
		if entry.timer != nil {
			entry.timer.Stop()
		}
		entries = append(entries, entry)
		delete(p.entries, name)
	}
	p.mu.Unlock()

	var firstErr error
	for _, entry := range entries {
		<-entry.ready
		if err := closeUpstreamResources(entry); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (p *stdioClientPool) size() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

func isSessionAlive(sess runtime.StdioSession) bool {
	if sess == nil {
		return false
	}
	select {
	case <-sess.Done():
		return false
	default:
		return true
	}
}

func closeUpstreamResources(entry *upstreamEntry) error {
	var firstErr error
	if entry.clientSess != nil {
		if err := entry.clientSess.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if entry.stdioSess != nil {
		if err := entry.stdioSess.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// computeUpstreamFingerprint hashes sandbox config and whitelisted secrets (without ever
// embedding raw secret values in the key string) to detect when container recreation is needed.
func computeUpstreamFingerprint(skill *spec.SkillSpec, workspaceDir string, secrets map[string]string) string {
	h := sha256.New()
	fmt.Fprintf(h, "img=%s|dig=%s|cmd=%q|net=%s|ws=%s|dir=%s|mem=%d|cpu=%.4f",
		skill.Image,
		skill.Digest,
		skill.Command,
		skill.Permissions.Network,
		skill.Permissions.Workspace,
		workspaceDir,
		skill.Permissions.MemoryMB,
		skill.Permissions.CPUs,
	)
	if len(secrets) > 0 {
		keys := make([]string, 0, len(secrets))
		for k := range secrets {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "|sec=%s=%s", k, secrets[k])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

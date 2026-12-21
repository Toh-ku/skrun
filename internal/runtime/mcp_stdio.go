package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/tohku/skrun/internal/spec"
)

const maxStdioStderrBytes = 64 * 1024

var _ MCPStdioBackend = (*DockerBackend)(nil)

// ActiveStdioSessions returns the number of currently open mode: "mcp-stdio" sessions.
func (b *DockerBackend) ActiveStdioSessions() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.stdioSessions)
}

// OpenStdioSession launches a least-privilege sandboxed container for a mode: "mcp-stdio"
// skill, attaches to its non-TTY streams, and demultiplexes stdout/stderr via stdcopy.
func (b *DockerBackend) OpenStdioSession(ctx context.Context, skill *spec.SkillSpec, req StdioSessionRequest) (StdioSession, error) {
	if err := b.checkOpen(); err != nil {
		return nil, err
	}
	if skill == nil {
		return nil, errors.New("skill spec is nil")
	}
	if err := skill.Validate(); err != nil {
		return nil, fmt.Errorf("invalid skill spec: %w", err)
	}
	if skill.Mode != spec.ModeMCPStdio {
		return nil, fmt.Errorf("DockerBackend.OpenStdioSession supports %q mode skills (got %q)", spec.ModeMCPStdio, skill.Mode)
	}

	var absWorkspace string
	if skill.Permissions.Workspace != spec.WorkspaceNone {
		var err error
		absWorkspace, err = ValidateWorkspaceDir(req.WorkspaceDir)
		if err != nil {
			return nil, err
		}
	}

	if b.cleanupOnStart {
		b.cleanupOnce.Do(func() {
			cleanCtx, cleanCancel := withDefaultTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			_, _ = b.PurgeManagedContainers(cleanCtx, false)
		})
	}

	imageRef, err := resolveImageReference(skill.Image, skill.Digest)
	if err != nil {
		return nil, err
	}

	allowlist, err := b.prepareAllowlistBinding(ctx, skill)
	if err != nil {
		return nil, err
	}

	env := filterAllowedSecrets(skill, req.Secrets)
	cfg, hostCfg, err := buildMCPStdioSandboxConfigs(skill, imageRef, absWorkspace, env, allowlist)
	if err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		return nil, err
	}

	if err := b.ensureImage(ctx, imageRef, skill.Digest); err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		return nil, err
	}

	created, err := b.cli.ContainerCreate(ctx, cfg, hostCfg, nil, nil, "")
	if err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		return nil, fmt.Errorf("create mcp-stdio container for skill %q: %w", skill.Name, err)
	}

	hijacked, err := b.cli.ContainerAttach(ctx, created.ID, container.AttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		_ = b.cli.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return nil, fmt.Errorf("attach mcp-stdio container for skill %q: %w", skill.Name, err)
	}

	if err := b.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		if allowlist != nil {
			b.unregisterProxyUser(allowlist.proxyUser)
		}
		hijacked.Close()
		_ = b.cli.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return nil, fmt.Errorf("start mcp-stdio container for skill %q: %w", skill.Name, err)
	}

	var proxyUser string
	if allowlist != nil {
		proxyUser = allowlist.proxyUser
	}

	stdoutReader, stdoutWriter := io.Pipe()
	sess := &dockerStdioSession{
		backend:     b,
		containerID: created.ID,
		proxyUser:   proxyUser,
		hijacked:    hijacked,
		stdin:       &hijackedStdinWriter{hijacked: hijacked},
		stdoutR:     stdoutReader,
		stdoutW:     stdoutWriter,
		stderrBuf:   newBoundedBuffer(maxStdioStderrBytes),
		done:        make(chan struct{}),
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = sess.closeWithContext(context.Background())
		return nil, errors.New("docker runtime backend closed during mcp-stdio startup")
	}
	b.stdioSessions[sess] = struct{}{}
	b.mu.Unlock()

	go sess.demuxLoop()
	return sess, nil
}

type dockerStdioSession struct {
	backend     *DockerBackend
	containerID string
	proxyUser   string
	hijacked    types.HijackedResponse

	stdin     io.WriteCloser
	stdoutR   *io.PipeReader
	stdoutW   *io.PipeWriter
	stderrBuf *boundedBuffer

	closing atomic.Bool
	done    chan struct{}

	closeOnce sync.Once
	closeErr  error
}

func (s *dockerStdioSession) Stdin() io.WriteCloser {
	return s.stdin
}

func (s *dockerStdioSession) Stdout() io.ReadCloser {
	return s.stdoutR
}

func (s *dockerStdioSession) Stderr() string {
	return s.stderrBuf.String()
}

func (s *dockerStdioSession) Done() <-chan struct{} {
	return s.done
}

func (s *dockerStdioSession) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.closeWithContext(ctx)
}

func (s *dockerStdioSession) closeWithContext(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.closing.Store(true)

		s.backend.mu.Lock()
		delete(s.backend.stdioSessions, s)
		s.backend.mu.Unlock()

		s.backend.unregisterProxyUser(s.proxyUser)
		_ = s.hijacked.CloseWrite()
		s.hijacked.Close()
		_ = s.stdoutR.Close()
		_ = s.stdoutW.Close()

		s.closeErr = s.backend.stopAndRemoveContainer(ctx, s.containerID)

		// Wait briefly for the demux goroutine to observe closure and close s.done.
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})
	return s.closeErr
}

func (s *dockerStdioSession) demuxLoop() {
	defer close(s.done)
	_, err := stdcopy.StdCopy(s.stdoutW, s.stderrBuf, s.hijacked.Reader)
	if err != nil && !errors.Is(err, io.EOF) && !s.closing.Load() {
		_ = s.stdoutW.CloseWithError(err)
		return
	}
	_ = s.stdoutW.Close()
}

// hijackedStdinWriter exposes container stdin as an io.WriteCloser that half-closes
// the write direction on Close() without forcefully killing the container connection.
type hijackedStdinWriter struct {
	mu       sync.Mutex
	hijacked types.HijackedResponse
	closed   bool
}

func (w *hijackedStdinWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	if w.hijacked.Conn == nil {
		return 0, errors.New("container stdin connection is unavailable")
	}
	return w.hijacked.Conn.Write(p)
}

func (w *hijackedStdinWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	return w.hijacked.CloseWrite()
}

// boundedBuffer retains up to maxBytes of trailing container stderr diagnostics safely.
type boundedBuffer struct {
	mu       sync.Mutex
	maxBytes int
	buf      bytes.Buffer
}

func newBoundedBuffer(maxBytes int) *boundedBuffer {
	return &boundedBuffer{maxBytes: maxBytes}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.maxBytes <= 0 {
		return len(p), nil
	}
	if len(p) >= b.maxBytes {
		b.buf.Reset()
		_, _ = b.buf.Write(p[len(p)-b.maxBytes:])
		return len(p), nil
	}
	overflow := b.buf.Len() + len(p) - b.maxBytes
	if overflow > 0 {
		b.buf.Next(overflow)
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

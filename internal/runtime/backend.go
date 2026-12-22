package runtime

import (
	"context"
	"io"
	"time"

	"github.com/tohku/skrun/internal/spec"
)

// InvokeRequest encapsulates a single tool execution request.
type InvokeRequest struct {
	ToolName     string
	Args         map[string]any
	WorkspaceDir string
	Secrets      map[string]string
	Timeout      time.Duration
}

// InvokeResult captures structured output from a sandboxed tool execution.
type InvokeResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Duration time.Duration
}

// StdioSessionRequest encapsulates parameters for launching a long-lived
// sandboxed MCP stdio container session (mode: "mcp-stdio").
type StdioSessionRequest struct {
	WorkspaceDir string
	Secrets      map[string]string
}

// StdioSession represents an active sandboxed container attached over non-TTY
// stdin/stdout streams (demultiplexed via stdcopy) for MCP stdio passthrough.
type StdioSession interface {
	// Stdin writes JSON-RPC frames to the container's standard input.
	Stdin() io.WriteCloser
	// Stdout reads pure JSON-RPC frames demultiplexed from the container's stdout.
	Stdout() io.ReadCloser
	// Stderr returns bounded diagnostic text captured from the container's stderr.
	Stderr() string
	// Done is closed once the container output stream exits or the session closes.
	Done() <-chan struct{}
	// Close stops and removes the underlying container and releases all stream handles.
	Close() error
}

// EngineInfo summarizes the connected container engine metadata for diagnostics (e.g. `skrun doctor`).
type EngineInfo struct {
	ServerVersion string
	APIVersion    string
	OSType        string
	Architecture  string
}

// ManagedContainer summarizes a container carrying the `managed-by=skrun` label for observability.
type ManagedContainer struct {
	ID        string
	SkillName string
	Mode      string
	Image     string
	State     string
	Status    string
	Created   time.Time
}

// RuntimeBackend abstracts the underlying isolated execution engine
// (e.g., Docker/Podman local daemon, Remote daemon, or embedded Wasm/wazero).
type RuntimeBackend interface {
	HealthCheck(ctx context.Context) error
	Invoke(ctx context.Context, skill *spec.SkillSpec, req InvokeRequest) (*InvokeResult, error)
	Close() error
}

// MCPStdioBackend is an optional RuntimeBackend capability for running
// mode: "mcp-stdio" OCI images over attached non-TTY stdio streams per ADR-0008.
type MCPStdioBackend interface {
	OpenStdioSession(ctx context.Context, skill *spec.SkillSpec, req StdioSessionRequest) (StdioSession, error)
}

package runtime

import (
	"context"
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

// EngineInfo summarizes the connected container engine metadata for diagnostics (e.g. `skrun doctor`).
type EngineInfo struct {
	ServerVersion string
	APIVersion    string
	OSType        string
	Architecture  string
}

// RuntimeBackend abstracts the underlying isolated execution engine
// (e.g., Docker/Podman local daemon, Remote daemon, or embedded Wasm/wazero).
type RuntimeBackend interface {
	HealthCheck(ctx context.Context) error
	Invoke(ctx context.Context, skill *spec.SkillSpec, req InvokeRequest) (*InvokeResult, error)
	Close() error
}

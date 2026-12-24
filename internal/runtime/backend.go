package runtime

import (
	"context"
	"time"

	"github.com/tohku/skrun/internal/spec"
)

// ExecRequest encapsulates a single whitelisted entrypoint execution request (ADR-0016).
type ExecRequest struct {
	Entrypoint   string
	Args         []string
	WorkspaceDir string
	Secrets      map[string]string
	Timeout      time.Duration
}

// ExecResult captures structured output from a sandboxed container execution.
type ExecResult struct {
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

// ManagedContainer summarizes a container carrying the `managed-by=skrun` label for observability.
type ManagedContainer struct {
	ID        string
	SkillName string
	Image     string
	State     string
	Status    string
	Created   time.Time
}

// RuntimeBackend abstracts the underlying isolated execution engine
// (e.g., Docker/Podman local daemon, Remote daemon, or embedded Wasm/wazero).
type RuntimeBackend interface {
	HealthCheck(ctx context.Context) error
	Exec(ctx context.Context, skill *spec.SkillSpec, req ExecRequest) (*ExecResult, error)
	Close() error
}

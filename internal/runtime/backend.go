package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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

// RuntimeBackend abstracts the underlying isolated execution engine
// (e.g., Docker/Podman local daemon, Remote daemon, or embedded Wasm/wazero).
type RuntimeBackend interface {
	HealthCheck(ctx context.Context) error
	Invoke(ctx context.Context, skill *spec.SkillSpec, req InvokeRequest) (*InvokeResult, error)
	Close() error
}

// ResolveWorkspacePath validates that a user-supplied relative file path stays strictly
// inside workspaceDir (blocking path traversal like "../") and returns the corresponding
// Linux container path under /workspace.
func ResolveWorkspacePath(workspaceDir, relPath string) (hostPath string, containerPath string, err error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", "", errors.New("workspace directory is required")
	}
	if strings.TrimSpace(relPath) == "" {
		return "", "", errors.New("file path is required")
	}
	if filepath.IsAbs(relPath) {
		return "", "", fmt.Errorf("absolute paths are not allowed: %q", relPath)
	}

	absWorkspace, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve workspace dir: %w", err)
	}

	joined := filepath.Clean(filepath.Join(absWorkspace, relPath))
	rel, err := filepath.Rel(absWorkspace, joined)
	if err != nil {
		return "", "", fmt.Errorf("compute relative path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path escapes workspace boundary: %q", relPath)
	}

	containerRel := filepath.ToSlash(rel)
	if containerRel == "." {
		return joined, "/workspace", nil
	}
	return joined, "/workspace/" + containerRel, nil
}

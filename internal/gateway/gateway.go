package gateway

import (
	"context"
	"io"
	"time"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/secret"
)

const (
	// DefaultHTTPAddr binds Streamable HTTP strictly to loopback by default (ADR-0006).
	DefaultHTTPAddr = "127.0.0.1:8765"
	// DefaultIdleTTL controls upstream mcp-stdio session idle eviction (ADR-0008).
	DefaultIdleTTL = 5 * time.Minute
	// DefaultCallTimeout bounds individual tool executions when no tighter deadline exists.
	DefaultCallTimeout = 5 * time.Minute
	// DefaultVersion is reported in MCP Server Implementation metadata.
	DefaultVersion = "0.2.0"
)

// Server exposes a unified Model Context Protocol (MCP) endpoint aggregating
// Tools, Resources (SKILL.md workflows), and Prompts from all installed skills.
type Server interface {
	ServeStdio(ctx context.Context) error
	ServeHTTP(ctx context.Context, addr string) error
}

// SkillStore dynamically loads installed skills from local state ($SKRUN_HOME/skills).
type SkillStore interface {
	ListInstalled(ctx context.Context) ([]*registry.InstalledSkill, error)
	GetInstalled(ctx context.Context, name string) (*registry.InstalledSkill, error)
}

// Config configures a UnifiedServer MCP gateway instance.
type Config struct {
	Store             SkillStore
	Backend           runtime.RuntimeBackend
	Audit             audit.Logger
	Secrets           secret.Store
	WorkspaceDir      string
	WorkspaceExplicit bool
	IdleTTL           time.Duration
	CallTimeout       time.Duration
	AuthToken         string
	Version           string
	ErrOut            io.Writer
	Getenv            func(string) (string, bool)
}

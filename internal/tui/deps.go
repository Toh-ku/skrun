package tui

import (
	"context"
	"io"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/secret"
)

// SkillManager narrows registry.Manager for the Skills dashboard tab.
type SkillManager interface {
	ListInstalled(ctx context.Context) ([]*registry.InstalledSkill, error)
	Uninstall(ctx context.Context, name string) error
}

// AuditReader narrows audit.Logger for the Audit dashboard tab.
type AuditReader interface {
	Query(ctx context.Context, filter audit.QueryFilter) ([]audit.Record, error)
}

// SecretManager narrows secret.Store for the Secrets dashboard tab.
// Notice GetForSkill is intentionally omitted so plaintext secret values can never enter internal/tui (ADR-0013).
type SecretManager interface {
	List(ctx context.Context) ([]secret.EntryMeta, error)
	Grant(ctx context.Context, skillName, key string) error
	Revoke(ctx context.Context, skillName, key string) error
	Delete(ctx context.Context, key string) error
	DeleteForSkill(ctx context.Context, skillName, key string) error
}

// RuntimeInspector narrows runtime.DockerBackend for the Runtime dashboard tab.
type RuntimeInspector interface {
	HealthCheck(ctx context.Context) error
	InspectEngine(ctx context.Context) (*runtime.EngineInfo, error)
	ListManagedContainers(ctx context.Context) ([]runtime.ManagedContainer, error)
	PurgeManagedContainers(ctx context.Context, includeRunning bool) (int, error)
}

// Config injects all core module interfaces into the Bubble Tea TUI without direct I/O coupling.
type Config struct {
	Skills  SkillManager
	Audit   AuditReader
	Secrets SecretManager
	Runtime RuntimeInspector
	Version string
	Input   io.Reader
	Output  io.Writer
}

// Run launches the interactive Bubble Tea dashboard using alternate screen mode.
func Run(ctx context.Context, cfg Config) error {
	m := NewModel(cfg)
	opts := []tea.ProgramOption{
		tea.WithAltScreen(),
		tea.WithContext(ctx),
	}
	if cfg.Input != nil {
		opts = append(opts, tea.WithInput(cfg.Input))
	}
	if cfg.Output != nil {
		opts = append(opts, tea.WithOutput(cfg.Output))
	}
	p := tea.NewProgram(m, opts...)
	_, err := p.Run()
	return err
}

package audit

import (
	"context"
	"time"
)

// Record represents a single auditable skill invocation event.
type Record struct {
	ID         int64
	Timestamp  time.Time
	Caller     string // "mcp" or "cli"
	SkillName  string
	ToolName   string
	ArgsJSON   string
	Status     string // "ok", "error", "blocked"
	ExitCode   int
	DurationMS int64
	ErrorMsg   string
}

// Logger persists and queries local skill invocation audit logs.
type Logger interface {
	Log(ctx context.Context, rec Record) error
	List(ctx context.Context, limit int) ([]Record, error)
	Close() error
}

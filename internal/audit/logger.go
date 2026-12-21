package audit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Standard caller identifiers persisted in audit_logs.caller.
	CallerCLI      = "cli"
	CallerMCPStdio = "mcp-stdio"
	CallerMCPHTTP  = "mcp-http"

	// Standard invocation outcome statuses persisted in audit_logs.status.
	StatusOK      = "ok"
	StatusError   = "error"
	StatusBlocked = "blocked"

	// DefaultFilename is the SQLite database file stored under $SKRUN_HOME.
	DefaultFilename = "audit.db"

	// DefaultLimit is used when QueryFilter.Limit or List(limit) is <= 0.
	DefaultLimit = 50

	// MaxArgsBytes and MaxErrorBytes bound persisted field sizes per ADR-0009.
	MaxArgsBytes  = 8 * 1024
	MaxErrorBytes = 4 * 1024

	// RedactedValue replaces sensitive fields and secret values before persistence.
	RedactedValue = "[REDACTED]"
	// TruncatedSuffix marks values truncated to enforce storage bounds.
	TruncatedSuffix = "...[truncated]"
)

// Record represents a single auditable skill invocation event.
type Record struct {
	ID         int64     `json:"id"`
	Timestamp  time.Time `json:"timestamp"`
	Caller     string    `json:"caller"` // "cli", "mcp-stdio", or "mcp-http"
	SkillName  string    `json:"skill_name"`
	ToolName   string    `json:"tool_name"`
	ArgsJSON   string    `json:"args_json"`
	Status     string    `json:"status"` // "ok", "error", or "blocked"
	ExitCode   int       `json:"exit_code"`
	DurationMS int64     `json:"duration_ms"`
	ErrorMsg   string    `json:"error_msg,omitempty"`
}

// QueryFilter specifies optional criteria for querying audit logs.
type QueryFilter struct {
	SkillName string
	Caller    string
	Status    string
	Limit     int
}

// Logger persists and queries local skill invocation audit logs.
type Logger interface {
	Log(ctx context.Context, rec Record) error
	List(ctx context.Context, limit int) ([]Record, error)
	Query(ctx context.Context, filter QueryFilter) ([]Record, error)
	Close() error
}

// DefaultDBPath returns `<homeDir>/audit.db`, falling back to $SKRUN_HOME or ~/.skrun
// when homeDir is empty.
func DefaultDBPath(homeDir string) (string, error) {
	dir := strings.TrimSpace(homeDir)
	if dir == "" {
		if custom := strings.TrimSpace(os.Getenv("SKRUN_HOME")); custom != "" {
			abs, err := filepath.Abs(custom)
			if err != nil {
				return "", fmt.Errorf("resolve SKRUN_HOME %q: %w", custom, err)
			}
			dir = abs
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("resolve user home directory: %w", err)
			}
			dir = filepath.Join(home, ".skrun")
		}
	} else {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("resolve audit home dir %q: %w", dir, err)
		}
		dir = filepath.Clean(abs)
	}
	return filepath.Join(dir, DefaultFilename), nil
}

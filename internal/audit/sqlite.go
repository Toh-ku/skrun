package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const currentSchemaVersion = 1

// SQLiteOption configures a SQLiteLogger instance.
type SQLiteOption func(*sqliteConfig)

type sqliteConfig struct {
	dbPath  string
	homeDir string
}

// WithDBPath explicitly sets the SQLite database file path.
func WithDBPath(path string) SQLiteOption {
	return func(c *sqliteConfig) {
		c.dbPath = strings.TrimSpace(path)
	}
}

// WithHomeDir overrides the skrun home directory used to locate audit.db.
func WithHomeDir(dir string) SQLiteOption {
	return func(c *sqliteConfig) {
		c.homeDir = strings.TrimSpace(dir)
	}
}

// SQLiteLogger implements Logger backed by a pure-Go SQLite database (no CGO).
type SQLiteLogger struct {
	path string
	db   *sql.DB

	closeOnce sync.Once
	closeErr  error
}

// NewSQLiteLogger opens (or initializes) the local SQLite audit database with WAL mode
// and busy_timeout configured for safe concurrent CLI + MCP gateway access.
func NewSQLiteLogger(opts ...SQLiteOption) (*SQLiteLogger, error) {
	var cfg sqliteConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	dbPath := cfg.dbPath
	if dbPath == "" {
		var err error
		dbPath, err = DefaultDBPath(cfg.homeDir)
		if err != nil {
			return nil, err
		}
	} else {
		abs, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("resolve audit db path %q: %w", dbPath, err)
		}
		dbPath = filepath.Clean(abs)
	}

	parentDir := filepath.Dir(dbPath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return nil, fmt.Errorf("create audit directory %q: %w", parentDir, err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open audit sqlite db %q: %w", dbPath, err)
	}
	// Serialize access within a single process to prevent SQLITE_BUSY contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	initCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := configureAndMigrate(initCtx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize audit sqlite db %q: %w", dbPath, err)
	}

	// Best-effort tighten permissions on Unix; Windows ACLs are unaffected.
	_ = os.Chmod(dbPath, 0o600)

	return &SQLiteLogger{
		path: dbPath,
		db:   db,
	}, nil
}

// Path returns the resolved SQLite database file path.
func (l *SQLiteLogger) Path() string {
	return l.path
}

// Ping verifies database connectivity.
func (l *SQLiteLogger) Ping(ctx context.Context) error {
	if l == nil || l.db == nil {
		return errors.New("audit logger is not initialized")
	}
	return l.db.PingContext(ctx)
}

// Count returns the total number of persisted audit log entries.
func (l *SQLiteLogger) Count(ctx context.Context) (int64, error) {
	if l == nil || l.db == nil {
		return 0, errors.New("audit logger is not initialized")
	}
	var count int64
	if err := l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count audit logs: %w", err)
	}
	return count, nil
}

// Log defensively redacts and persists a single invocation audit record.
func (l *SQLiteLogger) Log(ctx context.Context, rec Record) error {
	if l == nil || l.db == nil {
		return errors.New("audit logger is not initialized")
	}
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	} else {
		rec.Timestamp = rec.Timestamp.UTC()
	}

	caller := strings.TrimSpace(rec.Caller)
	if caller == "" {
		caller = "unknown"
	}

	status := strings.TrimSpace(rec.Status)
	if status == "" {
		if rec.ErrorMsg != "" || rec.ExitCode != 0 {
			status = StatusError
		} else {
			status = StatusOK
		}
	}

	argsJSON := SanitizeArgsJSON(rec.ArgsJSON, nil)
	errorMsg := SanitizeText(rec.ErrorMsg, nil, MaxErrorBytes)

	_, err := l.db.ExecContext(ctx, `
		INSERT INTO audit_logs (
			timestamp, caller, skill_name, tool_name, args_json,
			status, exit_code, duration_ms, error_msg
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		rec.Timestamp.Format(time.RFC3339Nano),
		caller,
		rec.SkillName,
		rec.ToolName,
		argsJSON,
		status,
		rec.ExitCode,
		rec.DurationMS,
		errorMsg,
	)
	if err != nil {
		return fmt.Errorf("insert audit record: %w", err)
	}
	return nil
}

// List returns the most recent audit records up to limit (defaulting to DefaultLimit).
func (l *SQLiteLogger) List(ctx context.Context, limit int) ([]Record, error) {
	return l.Query(ctx, QueryFilter{Limit: limit})
}

// Query returns audit records matching filter ordered from newest to oldest.
func (l *SQLiteLogger) Query(ctx context.Context, filter QueryFilter) ([]Record, error) {
	if l == nil || l.db == nil {
		return nil, errors.New("audit logger is not initialized")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}

	var (
		clauses []string
		args    []any
	)
	if skill := strings.TrimSpace(filter.SkillName); skill != "" {
		clauses = append(clauses, "skill_name = ?")
		args = append(args, skill)
	}
	if caller := strings.TrimSpace(filter.Caller); caller != "" {
		clauses = append(clauses, "caller = ?")
		args = append(args, caller)
	}
	if status := strings.TrimSpace(filter.Status); status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}

	var b strings.Builder
	b.WriteString(`SELECT id, timestamp, caller, skill_name, tool_name, args_json, status, exit_code, duration_ms, error_msg FROM audit_logs`)
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY id DESC LIMIT ?")
	args = append(args, limit)

	rows, err := l.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("query audit logs: %w", err)
	}
	defer rows.Close()

	var records []Record
	for rows.Next() {
		var (
			rec   Record
			rawTS string
		)
		if err := rows.Scan(
			&rec.ID,
			&rawTS,
			&rec.Caller,
			&rec.SkillName,
			&rec.ToolName,
			&rec.ArgsJSON,
			&rec.Status,
			&rec.ExitCode,
			&rec.DurationMS,
			&rec.ErrorMsg,
		); err != nil {
			return nil, fmt.Errorf("scan audit log row: %w", err)
		}
		if parsed, perr := time.Parse(time.RFC3339Nano, rawTS); perr == nil {
			rec.Timestamp = parsed
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audit log rows: %w", err)
	}
	return records, nil
}

// Close releases the underlying SQLite connection cleanly.
func (l *SQLiteLogger) Close() error {
	if l == nil || l.db == nil {
		return nil
	}
	l.closeOnce.Do(func() {
		l.closeErr = l.db.Close()
	})
	return l.closeErr
}

func configureAndMigrate(ctx context.Context, db *sql.DB) error {
	pragmas := []string{
		`PRAGMA busy_timeout = 5000;`,
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA synchronous = NORMAL;`,
	}
	for _, stmt := range pragmas {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply %s: %w", stmt, err)
		}
	}

	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version;`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version >= currentSchemaVersion {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if version < 1 {
		ddl := []string{
			`CREATE TABLE IF NOT EXISTS audit_logs (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				timestamp TEXT NOT NULL,
				caller TEXT NOT NULL,
				skill_name TEXT NOT NULL,
				tool_name TEXT NOT NULL,
				args_json TEXT NOT NULL,
				status TEXT NOT NULL,
				exit_code INTEGER NOT NULL,
				duration_ms INTEGER NOT NULL,
				error_msg TEXT NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_audit_logs_timestamp ON audit_logs (timestamp DESC, id DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_audit_logs_skill ON audit_logs (skill_name, id DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_audit_logs_status ON audit_logs (status, id DESC);`,
			fmt.Sprintf(`PRAGMA user_version = %d;`, currentSchemaVersion),
		}
		for _, stmt := range ddl {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("apply migration v1: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration tx: %w", err)
	}
	return nil
}

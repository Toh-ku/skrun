package audit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSQLiteLogger_LogListAndQueryFilters(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), ".skrun", "audit.db")
	logger, err := NewSQLiteLogger(WithDBPath(dbPath))
	if err != nil {
		t.Fatalf("NewSQLiteLogger: %v", err)
	}
	defer logger.Close()

	ctx := context.Background()
	if err := logger.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	entries := []Record{
		{
			Timestamp:  base,
			Caller:     CallerCLI,
			SkillName:  "media-kit",
			ToolName:   "probe_video",
			ArgsJSON:   `{"input":"demo.mp4"}`,
			Status:     StatusOK,
			ExitCode:   0,
			DurationMS: 120,
		},
		{
			Timestamp:  base.Add(time.Second),
			Caller:     CallerMCPStdio,
			SkillName:  "media-kit",
			ToolName:   "to_gif",
			ArgsJSON:   `{"input":"../secret.mp4"}`,
			Status:     StatusBlocked,
			ExitCode:   1,
			DurationMS: 2,
			ErrorMsg:   "file path escapes workspace boundary",
		},
		{
			Timestamp:  base.Add(2 * time.Second),
			Caller:     CallerMCPHTTP,
			SkillName:  "sec-scan",
			ToolName:   "audit_repo",
			ArgsJSON:   `{"target":"src"}`,
			Status:     StatusError,
			ExitCode:   2,
			DurationMS: 450,
			ErrorMsg:   "scanner exited with status 2",
		},
	}

	for _, rec := range entries {
		if err := logger.Log(ctx, rec); err != nil {
			t.Fatalf("Log(%+v): %v", rec, err)
		}
	}

	count, err := logger.Count(ctx)
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != 3 {
		t.Fatalf("Count = %d, want 3", count)
	}

	// List returns newest first.
	all, err := logger.List(ctx, 10)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("len(all) = %d, want 3", len(all))
	}
	if all[0].SkillName != "sec-scan" || all[2].ToolName != "probe_video" {
		t.Errorf("unexpected list ordering: %+v", all)
	}
	if !all[2].Timestamp.Equal(base) {
		t.Errorf("timestamp roundtrip mismatch: got %v, want %v", all[2].Timestamp, base)
	}

	// Filter by skill + status.
	blocked, err := logger.Query(ctx, QueryFilter{
		SkillName: "media-kit",
		Status:    StatusBlocked,
	})
	if err != nil {
		t.Fatalf("Query blocked: %v", err)
	}
	if len(blocked) != 1 || blocked[0].ToolName != "to_gif" || blocked[0].Caller != CallerMCPStdio {
		t.Errorf("unexpected blocked query result: %+v", blocked)
	}

	// Filter by caller with limit.
	cliOnly, err := logger.Query(ctx, QueryFilter{
		Caller: CallerCLI,
		Limit:  1,
	})
	if err != nil {
		t.Fatalf("Query cli: %v", err)
	}
	if len(cliOnly) != 1 || cliOnly[0].ToolName != "probe_video" {
		t.Errorf("unexpected cli query result: %+v", cliOnly)
	}
}

func TestRedactionAndTruncation(t *testing.T) {
	secrets := map[string]string{
		"GITHUB_TOKEN": "ghp_superSecretTokenValue987654321",
		"SHORT_SECRET": "sec_12345",
	}
	secretVals := SecretValues(secrets)

	args := map[string]any{
		"repo":          "tohku/skrun",
		"api_key":       "plain-api-key-value",
		"Authorization": "Bearer something",
		"nested": map[string]any{
			"user_password": "p@ssword!",
			"note":          "contains ghp_superSecretTokenValue987654321 and sec_12345",
		},
		"items": []any{"ok", "leak=ghp_superSecretTokenValue987654321"},
	}

	sanitizedArgs := SanitizeArgs(args, secretVals)
	for _, forbidden := range []string{
		"plain-api-key-value",
		"Bearer something",
		"p@ssword!",
		"ghp_superSecretTokenValue987654321",
		"sec_12345",
	} {
		if strings.Contains(sanitizedArgs, forbidden) {
			t.Errorf("sanitized args leaked %q: %s", forbidden, sanitizedArgs)
		}
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(sanitizedArgs), &parsed); err != nil {
		t.Fatalf("sanitized args must be valid JSON: %v (%s)", err, sanitizedArgs)
	}
	if parsed["api_key"] != RedactedValue || parsed["Authorization"] != RedactedValue {
		t.Errorf("expected sensitive keys redacted, got: %#v", parsed)
	}
	if parsed["repo"] != "tohku/skrun" {
		t.Errorf("non-sensitive field modified: %#v", parsed["repo"])
	}

	errText := SanitizeText("request failed with ghp_superSecretTokenValue987654321", secretVals, MaxErrorBytes)
	if strings.Contains(errText, "ghp_superSecretTokenValue987654321") || !strings.Contains(errText, RedactedValue) {
		t.Errorf("error text did not scrub secret: %q", errText)
	}

	// Verify defensive redaction inside SQLiteLogger.Log even when raw JSON is passed.
	dbPath := filepath.Join(t.TempDir(), "audit.db")
	logger, err := NewSQLiteLogger(WithDBPath(dbPath))
	if err != nil {
		t.Fatalf("NewSQLiteLogger: %v", err)
	}
	defer logger.Close()

	oversizeErr := strings.Repeat("错误A", 3000)
	if err := logger.Log(context.Background(), Record{
		Caller:    CallerCLI,
		SkillName: "auth-skill",
		ToolName:  "login",
		ArgsJSON:  `{"token":"should-not-persist","host":"example.com"}`,
		Status:    StatusError,
		ExitCode:  1,
		ErrorMsg:  oversizeErr,
	}); err != nil {
		t.Fatalf("Log: %v", err)
	}

	recs, err := logger.List(context.Background(), 1)
	if err != nil || len(recs) != 1 {
		t.Fatalf("List: err=%v, len=%d", err, len(recs))
	}
	if strings.Contains(recs[0].ArgsJSON, "should-not-persist") {
		t.Errorf("SQLiteLogger failed defensive redaction: %s", recs[0].ArgsJSON)
	}
	if len(recs[0].ErrorMsg) > MaxErrorBytes || !strings.HasSuffix(recs[0].ErrorMsg, TruncatedSuffix) {
		t.Errorf("expected truncated error message <= %d bytes, got len=%d", MaxErrorBytes, len(recs[0].ErrorMsg))
	}

	// Verify raw DB file bytes never contain the sensitive token string.
	if err := logger.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile db: %v", err)
	}
	if strings.Contains(string(rawDB), "should-not-persist") {
		t.Errorf("raw audit.db bytes leaked redacted token value")
	}
}

func TestSQLiteLogger_ConcurrentAccess(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	loggerA, err := NewSQLiteLogger(WithDBPath(dbPath))
	if err != nil {
		t.Fatalf("NewSQLiteLogger A: %v", err)
	}
	defer loggerA.Close()

	loggerB, err := NewSQLiteLogger(WithDBPath(dbPath))
	if err != nil {
		t.Fatalf("NewSQLiteLogger B: %v", err)
	}
	defer loggerB.Close()

	const workers = 6
	const perWorker = 8

	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		target := loggerA
		caller := CallerMCPStdio
		if w%2 == 1 {
			target = loggerB
			caller = CallerCLI
		}
		go func(l *SQLiteLogger, c string) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if err := l.Log(context.Background(), Record{
					Caller:     c,
					SkillName:  "media-kit",
					ToolName:   "probe_video",
					ArgsJSON:   `{"input":"demo.mp4"}`,
					Status:     StatusOK,
					ExitCode:   0,
					DurationMS: 5,
				}); err != nil {
					errCh <- err
				}
			}
		}(target, caller)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Log failed: %v", err)
	}

	count, err := loggerA.Count(context.Background())
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if count != workers*perWorker {
		t.Fatalf("Count = %d, want %d", count, workers*perWorker)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/gateway"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/runtime/egress"
	"github.com/tohku/skrun/internal/secret"
	"github.com/tohku/skrun/internal/spec"
	"github.com/tohku/skrun/internal/tui"
)

type stubBackend struct {
	healthErr error
	info      *runtime.EngineInfo

	lastSkill *spec.SkillSpec
	lastReq   runtime.InvokeRequest
	invokeRes *runtime.InvokeResult
	invokeErr error
	closed    bool
}

func (s *stubBackend) HealthCheck(ctx context.Context) error {
	return s.healthErr
}

func (s *stubBackend) InspectEngine(ctx context.Context) (*runtime.EngineInfo, error) {
	if s.healthErr != nil {
		return nil, s.healthErr
	}
	return s.info, nil
}

func (s *stubBackend) Invoke(ctx context.Context, skill *spec.SkillSpec, req runtime.InvokeRequest) (*runtime.InvokeResult, error) {
	s.lastSkill = skill
	s.lastReq = req
	if s.invokeErr != nil {
		return nil, s.invokeErr
	}
	if s.invokeRes != nil {
		return s.invokeRes, nil
	}
	return &runtime.InvokeResult{ExitCode: 0}, nil
}

func (s *stubBackend) Close() error {
	s.closed = true
	return nil
}

func newTestApp(t *testing.T, stdin string, backend cliBackend, env map[string]string) (*app, *bytes.Buffer, *bytes.Buffer, string, string) {
	t.Helper()
	skrunHome := filepath.Join(t.TempDir(), ".skrun")
	agentsDir := filepath.Join(t.TempDir(), ".agents", "skills")
	clientHome := t.TempDir()
	workDir := t.TempDir()

	var stdout, stderr bytes.Buffer
	a := &app{
		stdin:  strings.NewReader(stdin),
		stdout: &stdout,
		stderr: &stderr,
		newManager: func() (*registry.Manager, error) {
			return registry.NewManager(
				registry.WithHomeDir(skrunHome),
				registry.WithAgentsSkillsDir(agentsDir),
			)
		},
		newBackend: func() (cliBackend, error) {
			return backend, nil
		},
		newAuditLogger: func() (cliAuditLogger, error) {
			return audit.NewSQLiteLogger(audit.WithHomeDir(skrunHome))
		},
		newSecretStore: func() (cliSecretStore, error) {
			return secret.NewFileVault(secret.WithHomeDir(skrunHome), secret.WithGetenv(func(k string) (string, bool) {
				v, ok := env[k]
				return v, ok
			}))
		},
		newConnectors: func() ([]registry.ClientConnector, error) {
			return registry.DefaultClientConnectors(clientHome)
		},
		executablePath: func() (string, error) {
			return "/usr/local/bin/skrun", nil
		},
		getwd: func() (string, error) {
			return workDir, nil
		},
		getenv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	}
	return a, &stdout, &stderr, skrunHome, agentsDir
}

func TestCLI_Doctor(t *testing.T) {
	t.Run("healthy engine and agent sync target", func(t *testing.T) {
		backend := &stubBackend{
			info: &runtime.EngineInfo{
				ServerVersion: "29.10.2",
				APIVersion:    "1.57",
				OSType:        "linux",
				Architecture:  "amd64",
			},
		}
		a, stdout, _, _, _ := newTestApp(t, "", backend, nil)

		code := a.run(context.Background(), []string{"doctor"})
		if code != 0 {
			t.Fatalf("doctor exit code = %d, want 0; out=%s", code, stdout.String())
		}
		if !backend.closed {
			t.Error("expected backend.Close() to be called")
		}
		if !strings.Contains(stdout.String(), "29.10.2 (API 1.57, linux/amd64)") {
			t.Errorf("unexpected doctor output: %s", stdout.String())
		}
		if !strings.Contains(stdout.String(), "[OK]   Audit log:") {
			t.Errorf("expected audit log status in doctor output: %s", stdout.String())
		}
		if !strings.Contains(stdout.String(), "Secret vault:") {
			t.Errorf("expected secret vault status in doctor output: %s", stdout.String())
		}
	})

	t.Run("unreachable engine returns non-zero", func(t *testing.T) {
		backend := &stubBackend{healthErr: errors.New("daemon not running")}
		a, stdout, _, _, _ := newTestApp(t, "", backend, nil)

		code := a.run(context.Background(), []string{"doctor"})
		if code != 1 {
			t.Fatalf("doctor exit code = %d, want 1", code)
		}
		if !strings.Contains(stdout.String(), "[FAIL] Container engine") {
			t.Errorf("expected FAIL indicator in output: %s", stdout.String())
		}
	})
}

func TestCLI_InstallListRunRemoveWorkflow(t *testing.T) {
	mediaKitDir := filepath.Join("..", "..", "examples", "media-kit")
	backend := &stubBackend{
		invokeRes: &runtime.InvokeResult{
			Stdout:   `{"format":{"duration":"12.5"}}` + "\n",
			Stderr:   "info: probed\n",
			ExitCode: 0,
		},
	}

	// 1. Declining interactive confirmation cancels installation cleanly.
	aCancel, outCancel, _, skrunHome, agentsDir := newTestApp(t, "n\n", backend, nil)
	if code := aCancel.run(context.Background(), []string{"install", mediaKitDir}); code != 1 {
		t.Fatalf("cancelled install code = %d, want 1", code)
	}
	if !strings.Contains(outCancel.String(), "Installation cancelled.") {
		t.Errorf("expected cancellation notice, got: %s", outCancel.String())
	}
	if _, err := os.Stat(filepath.Join(agentsDir, "media-kit")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cancelled install must not write synced files, err = %v", err)
	}

	// 2. Confirming with --yes installs and syncs SKILL.md into ~/.agents/skills.
	var stdout, stderr bytes.Buffer
	workDir := t.TempDir()
	a := &app{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &stderr,
		newManager: func() (*registry.Manager, error) {
			return registry.NewManager(
				registry.WithHomeDir(skrunHome),
				registry.WithAgentsSkillsDir(agentsDir),
			)
		},
		newBackend: func() (cliBackend, error) {
			return backend, nil
		},
		newAuditLogger: func() (cliAuditLogger, error) {
			return audit.NewSQLiteLogger(audit.WithHomeDir(skrunHome))
		},
		newSecretStore: func() (cliSecretStore, error) {
			return secret.NewFileVault(secret.WithHomeDir(skrunHome), secret.WithGetenv(func(string) (string, bool) {
				return "", false
			}))
		},
		getwd: func() (string, error) {
			return workDir, nil
		},
		getenv: func(k string) (string, bool) { return "", false },
	}

	if code := a.run(context.Background(), []string{"install", mediaKitDir, "--yes"}); code != 0 {
		t.Fatalf("install --yes failed (code=%d): stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Installed skill \"media-kit\"") {
		t.Errorf("unexpected install output: %s", stdout.String())
	}

	// 3. `skrun list` shows the installed skill.
	stdout.Reset()
	if code := a.run(context.Background(), []string{"list"}); code != 0 {
		t.Fatalf("list failed (code=%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "media-kit") || !strings.Contains(stdout.String(), "rw") {
		t.Errorf("unexpected list output: %s", stdout.String())
	}

	// 4. `skrun run` coerces dynamic flags, passes workspace & timeout, and forwards stdout/stderr.
	stdout.Reset()
	stderr.Reset()
	customWS := t.TempDir()
	code := a.run(context.Background(), []string{
		"run", "media-kit", "to_gif",
		"--input", "clips/demo.mp4",
		"--output=out/demo.gif",
		"--duration", "5",
		"--workspace", customWS,
		"--timeout", "45s",
	})
	if code != 0 {
		t.Fatalf("run failed (code=%d): stderr=%s", code, stderr.String())
	}
	if !backend.closed {
		t.Error("expected backend.Close() after run")
	}
	if stdout.String() != "{\"format\":{\"duration\":\"12.5\"}}\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
	if stderr.String() != "info: probed\n" {
		t.Errorf("stderr = %q", stderr.String())
	}
	if backend.lastReq.WorkspaceDir != customWS || backend.lastReq.Timeout != 45*time.Second {
		t.Errorf("unexpected InvokeRequest workspace/timeout: %+v", backend.lastReq)
	}
	wantArgs := map[string]any{
		"input":    "clips/demo.mp4",
		"output":   "out/demo.gif",
		"duration": int64(5),
	}
	if !reflect.DeepEqual(backend.lastReq.Args, wantArgs) {
		t.Errorf("Args = %#v, want %#v", backend.lastReq.Args, wantArgs)
	}

	// 5. Non-zero container exit code propagates faithfully.
	backend.invokeRes = &runtime.InvokeResult{Stderr: "bad video\n", ExitCode: 42}
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"run", "media-kit", "probe_video", "--input", "bad.mp4"}); code != 42 {
		t.Fatalf("expected propagated exit code 42, got %d", code)
	}

	// 6. `skrun remove` cleans up local state and synced SKILL.md.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"remove", "media-kit"}); code != 0 {
		t.Fatalf("remove failed (code=%d): %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(agentsDir, "media-kit")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected synced media-kit directory to be cleaned up, err = %v", err)
	}
}

func TestCLI_RunSecretWhitelistAndBooleanFlags(t *testing.T) {
	skillDir := t.TempDir()
	manifest := `
name: flag-skill
version: 0.1.0
image: alpine:3.20
permissions:
  network: none
  workspace: none
  secrets:
    - ALLOWED_API_KEY
tools:
  - name: check
    inputs:
      verbose:
        type: boolean
        default: false
      msg:
        type: string
        required: true
    command: ["echo", "{{.msg}}"]
`
	if err := os.WriteFile(filepath.Join(skillDir, registry.ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, registry.WorkflowFilename), []byte("# Flag Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	backend := &stubBackend{}
	env := map[string]string{
		"ALLOWED_API_KEY": "secret-123",
		"HOST_SSH_SECRET": "must-not-be-read",
	}
	a, _, stderr, _, _ := newTestApp(t, "", backend, env)

	if code := a.run(context.Background(), []string{"install", "-y", skillDir}); code != 0 {
		t.Fatalf("install failed: %s", stderr.String())
	}

	code := a.run(context.Background(), []string{"run", "flag-skill", "check", "--verbose", "--msg", "hello"})
	if code != 0 {
		t.Fatalf("run failed (code=%d): %s", code, stderr.String())
	}
	if backend.lastReq.Args["verbose"] != true || backend.lastReq.Args["msg"] != "hello" {
		t.Errorf("unexpected parsed args: %#v", backend.lastReq.Args)
	}
	wantSecrets := map[string]string{"ALLOWED_API_KEY": "secret-123"}
	if !reflect.DeepEqual(backend.lastReq.Secrets, wantSecrets) {
		t.Errorf("Secrets = %#v, want strictly whitelisted %#v", backend.lastReq.Secrets, wantSecrets)
	}
}

func TestCLI_AuditRecordingQueryAndRedaction(t *testing.T) {
	skillDir := t.TempDir()
	manifest := `
name: audit-skill
version: 0.1.0
image: alpine:3.20
permissions:
  network: none
  workspace: ro
  secrets:
    - API_SECRET
tools:
  - name: inspect
    inputs:
      input:
        type: file
        access: ro
        required: true
      token:
        type: string
    command: ["cat", "/workspace/{{.input}}"]
`
	if err := os.WriteFile(filepath.Join(skillDir, registry.ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, registry.WorkflowFilename), []byte("# Audit Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	backend := &stubBackend{
		invokeRes: &runtime.InvokeResult{
			Stdout:   "ok\n",
			ExitCode: 0,
			Duration: 15 * time.Millisecond,
		},
	}
	env := map[string]string{"API_SECRET": "super-secret-xyz"}
	a, stdout, stderr, _, _ := newTestApp(t, "", backend, env)

	if code := a.run(context.Background(), []string{"install", "-y", skillDir}); code != 0 {
		t.Fatalf("install failed: %s", stderr.String())
	}

	// 1. Successful invocation with a sensitive input parameter.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{
		"run", "audit-skill", "inspect",
		"--input", "doc.txt",
		"--token", "my-raw-token",
	}); code != 0 {
		t.Fatalf("run ok failed: %s", stderr.String())
	}

	// 2. Invocation blocked by workspace boundary error (leaking secret value in error).
	backend.invokeErr = errors.New("tool \"inspect\" file argument \"input\": file path escapes workspace boundary (super-secret-xyz)")
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{
		"run", "audit-skill", "inspect",
		"--input", "../etc/passwd",
	}); code != 1 {
		t.Fatalf("expected exit code 1 on blocked error, got %d", code)
	}

	// 3. Query via `skrun audit --json` and verify redaction + statuses.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"audit", "--skill", "audit-skill", "--json"}); code != 0 {
		t.Fatalf("audit --json failed: %s", stderr.String())
	}

	var recs []audit.Record
	if err := json.Unmarshal(stdout.Bytes(), &recs); err != nil {
		t.Fatalf("unmarshal audit json: %v\n%s", err, stdout.String())
	}
	if len(recs) != 2 {
		t.Fatalf("expected 2 audit records, got %d: %+v", len(recs), recs)
	}

	// Newest first: blocked record then ok record.
	blockedRec := recs[0]
	okRec := recs[1]
	if blockedRec.Status != audit.StatusBlocked {
		t.Errorf("blockedRec.Status = %q, want %q", blockedRec.Status, audit.StatusBlocked)
	}
	if strings.Contains(blockedRec.ErrorMsg, "super-secret-xyz") {
		t.Errorf("audit error leaked secret: %s", blockedRec.ErrorMsg)
	}
	if !strings.Contains(blockedRec.ErrorMsg, audit.RedactedValue) {
		t.Errorf("expected redacted marker in error_msg: %s", blockedRec.ErrorMsg)
	}
	if okRec.Status != audit.StatusOK || okRec.Caller != audit.CallerCLI {
		t.Errorf("unexpected okRec: %+v", okRec)
	}
	if strings.Contains(okRec.ArgsJSON, "my-raw-token") {
		t.Errorf("audit args_json leaked token parameter: %s", okRec.ArgsJSON)
	}

	// 4. Table output with --status filter.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"audit", "--status", "blocked", "--limit", "5"}); code != 0 {
		t.Fatalf("audit table failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "audit-skill") || !strings.Contains(stdout.String(), "blocked") {
		t.Errorf("unexpected audit table output:\n%s", stdout.String())
	}

	// 5. Invalid --status fails cleanly.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"audit", "--status", "invalid"}); code != 1 {
		t.Fatalf("expected exit code 1 for invalid --status, got %d", code)
	}

	// 6. Audit logger failure is fail-open and does not break `skrun run`.
	backend.invokeErr = nil
	a.newAuditLogger = func() (cliAuditLogger, error) {
		return nil, errors.New("disk read-only")
	}
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"run", "audit-skill", "inspect", "--input", "doc.txt"}); code != 0 {
		t.Fatalf("expected fail-open run exit code 0, got %d; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning: failed to open audit log") {
		t.Errorf("expected fail-open warning on stderr, got: %s", stderr.String())
	}
}

type stubGatewayServer struct {
	stdioCalled bool
	httpCalled  bool
	httpAddr    string
	err         error
}

func (s *stubGatewayServer) ServeStdio(ctx context.Context) error {
	s.stdioCalled = true
	return s.err
}

func (s *stubGatewayServer) ServeHTTP(ctx context.Context, addr string) error {
	s.httpCalled = true
	s.httpAddr = addr
	return s.err
}

func TestCLI_ServeOptionsTransportsAndFailOpenAudit(t *testing.T) {
	t.Run("default stdio transport passes config, keeps stdout clean, and closes backend", func(t *testing.T) {
		backend := &stubBackend{}
		gwStub := &stubGatewayServer{}
		var capturedCfg gateway.Config
		var capturedIdleTTL time.Duration

		a, stdout, stderr, _, _ := newTestApp(t, "", backend, nil)
		a.newServeBackend = func(idleTTL time.Duration) (cliBackend, error) {
			capturedIdleTTL = idleTTL
			return backend, nil
		}
		a.newGateway = func(cfg gateway.Config) (gateway.Server, error) {
			capturedCfg = cfg
			return gwStub, nil
		}

		if code := a.run(context.Background(), []string{"serve"}); code != 0 {
			t.Fatalf("serve exit code = %d, stderr=%s", code, stderr.String())
		}
		if !gwStub.stdioCalled || gwStub.httpCalled {
			t.Errorf("expected ServeStdio only, got stdio=%v http=%v", gwStub.stdioCalled, gwStub.httpCalled)
		}
		if stdout.Len() != 0 {
			t.Errorf("stdio mode must never write diagnostics to stdout, got: %q", stdout.String())
		}
		if !backend.closed {
			t.Error("expected backend.Close() on serve shutdown")
		}
		if capturedCfg.WorkspaceExplicit {
			t.Error("expected WorkspaceExplicit=false when --workspace omitted")
		}
		if capturedCfg.IdleTTL != gateway.DefaultIdleTTL || capturedIdleTTL != gateway.DefaultIdleTTL {
			t.Errorf("unexpected IdleTTL: cfg=%v backend=%v", capturedCfg.IdleTTL, capturedIdleTTL)
		}
		if capturedCfg.Audit == nil {
			t.Error("expected Audit logger wired into gateway.Config")
		}
	})

	t.Run("http transport wires explicit workspace, token from env, and never logs token", func(t *testing.T) {
		backend := &stubBackend{}
		gwStub := &stubGatewayServer{}
		var capturedCfg gateway.Config

		wsDir := t.TempDir()
		canonicalWS, err := runtime.ValidateWorkspaceDir(wsDir)
		if err != nil {
			t.Fatal(err)
		}

		const secretTok = "skrun-super-secret-http-token"
		a, stdout, stderr, _, _ := newTestApp(t, "", backend, map[string]string{
			"SKRUN_GATEWAY_TOKEN": secretTok,
		})
		a.newGateway = func(cfg gateway.Config) (gateway.Server, error) {
			capturedCfg = cfg
			return gwStub, nil
		}

		code := a.run(context.Background(), []string{
			"serve",
			"--transport", "http",
			"--addr", "127.0.0.1:9123",
			"--workspace", wsDir,
			"--idle-ttl", "2m",
			"--timeout", "90s",
		})
		if code != 0 {
			t.Fatalf("serve http failed (code=%d): stderr=%s", code, stderr.String())
		}
		if !gwStub.httpCalled || gwStub.httpAddr != "127.0.0.1:9123" {
			t.Errorf("expected ServeHTTP on 127.0.0.1:9123, got called=%v addr=%q", gwStub.httpCalled, gwStub.httpAddr)
		}
		if !capturedCfg.WorkspaceExplicit || capturedCfg.WorkspaceDir != canonicalWS {
			t.Errorf("unexpected explicit workspace: explicit=%v dir=%q want=%q", capturedCfg.WorkspaceExplicit, capturedCfg.WorkspaceDir, canonicalWS)
		}
		if capturedCfg.IdleTTL != 2*time.Minute || capturedCfg.CallTimeout != 90*time.Second {
			t.Errorf("unexpected durations: idle=%v timeout=%v", capturedCfg.IdleTTL, capturedCfg.CallTimeout)
		}
		if capturedCfg.AuthToken != secretTok {
			t.Errorf("AuthToken = %q, want env fallback", capturedCfg.AuthToken)
		}
		if strings.Contains(stdout.String(), secretTok) || strings.Contains(stderr.String(), secretTok) {
			t.Error("serve output leaked AuthToken value")
		}
	})

	t.Run("rejects invalid serve flags and fails open when audit db fails", func(t *testing.T) {
		backend := &stubBackend{}
		gwStub := &stubGatewayServer{}
		a, stdout, stderr, _, _ := newTestApp(t, "", backend, nil)
		a.newGateway = func(cfg gateway.Config) (gateway.Server, error) {
			return gwStub, nil
		}

		if code := a.run(context.Background(), []string{"serve", "--transport", "ws"}); code != 1 {
			t.Errorf("expected exit 1 for unsupported transport, got %d", code)
		}
		if code := a.run(context.Background(), []string{"serve", "--addr", "127.0.0.1:8765"}); code != 1 {
			t.Errorf("expected exit 1 for --addr in stdio mode, got %d", code)
		}
		if code := a.run(context.Background(), []string{"serve", "--workspace", filepath.Join(t.TempDir(), "missing")}); code != 1 {
			t.Errorf("expected exit 1 for missing explicit --workspace, got %d", code)
		}

		// Fail-open audit failure writes warning to stderr only, leaving stdio stdout untouched.
		stdout.Reset()
		stderr.Reset()
		a.newAuditLogger = func() (cliAuditLogger, error) {
			return nil, errors.New("audit db unavailable")
		}
		if code := a.run(context.Background(), []string{"serve"}); code != 0 {
			t.Fatalf("expected fail-open serve exit 0, got %d: %s", code, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout in stdio mode, got %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "warning: failed to open audit log") {
			t.Errorf("expected fail-open warning on stderr, got %q", stderr.String())
		}
	})

	t.Run("install and list mcp-stdio example skill shows dynamic tools", func(t *testing.T) {
		fsMCPDir := filepath.Join("..", "..", "examples", "filesystem-mcp")
		a, stdout, stderr, _, _ := newTestApp(t, "", &stubBackend{}, nil)

		if code := a.run(context.Background(), []string{"install", "-y", fsMCPDir}); code != 0 {
			t.Fatalf("install filesystem-mcp failed: %s", stderr.String())
		}
		if !strings.Contains(stdout.String(), "Mode:        mcp-stdio") || !strings.Contains(stdout.String(), "Command:     node /app/dist/index.js /workspace") {
			t.Errorf("expected mcp-stdio mode & command summary, got:\n%s", stdout.String())
		}

		stdout.Reset()
		if code := a.run(context.Background(), []string{"list"}); code != 0 {
			t.Fatalf("list failed: %s", stderr.String())
		}
		if !strings.Contains(stdout.String(), "filesystem-mcp") || !strings.Contains(stdout.String(), "dynamic") {
			t.Errorf("expected dynamic tools label in list output:\n%s", stdout.String())
		}
	})
}

func TestCLI_SecretBrokerLifecycleAndIsolation(t *testing.T) {
	skillDir := t.TempDir()
	manifest := `
name: sec-demo
version: 1.0.0
image: alpine:3.20
permissions:
  network: none
  workspace: none
  secrets:
    - GITHUB_TOKEN
    - EXTRA_KEY
tools:
  - name: check
    command: ["echo", "ok"]
`
	if err := os.WriteFile(filepath.Join(skillDir, registry.ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, registry.WorkflowFilename), []byte("# Sec Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	backend := &stubBackend{}
	a, stdout, stderr, _, _ := newTestApp(t, "", backend, nil)

	if code := a.run(context.Background(), []string{"install", "-y", skillDir}); code != 0 {
		t.Fatalf("install failed: %s", stderr.String())
	}

	// 1. Set global secret via stdin (never echoed).
	const rawTok = "ghp_brokerSecretValue_777"
	a.stdin = strings.NewReader(rawTok + "\n")
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"secret", "set", "GITHUB_TOKEN", "--stdin"}); code != 0 {
		t.Fatalf("secret set failed: %s", stderr.String())
	}
	if strings.Contains(stdout.String(), rawTok) || strings.Contains(stderr.String(), rawTok) {
		t.Fatal("secret set leaked plaintext value")
	}

	// 2. Before grant, `skrun run` must NOT receive ungranted global secret.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"run", "sec-demo", "check"}); code != 0 {
		t.Fatalf("run before grant failed: %s", stderr.String())
	}
	if len(backend.lastReq.Secrets) != 0 {
		t.Fatalf("ungranted skill must not receive global secret, got %#v", backend.lastReq.Secrets)
	}

	// 3. Grant global secret + set skill-scoped EXTRA_KEY -> both injected cleanly.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"secret", "grant", "GITHUB_TOKEN", "--skill", "sec-demo"}); code != 0 {
		t.Fatalf("secret grant failed: %s", stderr.String())
	}
	a.stdin = strings.NewReader("scoped-extra-val\n")
	if code := a.run(context.Background(), []string{"secret", "set", "EXTRA_KEY", "--skill", "sec-demo", "--stdin"}); code != 0 {
		t.Fatalf("secret set --skill failed: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"run", "sec-demo", "check"}); code != 0 {
		t.Fatalf("run after grant failed: %s", stderr.String())
	}
	want := map[string]string{
		"GITHUB_TOKEN": rawTok,
		"EXTRA_KEY":    "scoped-extra-val",
	}
	if !reflect.DeepEqual(backend.lastReq.Secrets, want) {
		t.Errorf("Secrets = %#v, want %#v", backend.lastReq.Secrets, want)
	}

	// 4. `skrun secret list --json` shows metadata only and NEVER leaks values.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"secret", "list", "--skill", "sec-demo", "--json"}); code != 0 {
		t.Fatalf("secret list --json failed: %s", stderr.String())
	}
	if strings.Contains(stdout.String(), rawTok) || strings.Contains(stdout.String(), "scoped-extra-val") {
		t.Fatalf("secret list leaked plaintext values:\n%s", stdout.String())
	}
	var metas []secret.EntryMeta
	if err := json.Unmarshal(stdout.Bytes(), &metas); err != nil || len(metas) != 2 {
		t.Fatalf("expected 2 secret entries for sec-demo, err=%v metas=%+v", err, metas)
	}

	// 5. Revoke & delete remove access cleanly.
	if code := a.run(context.Background(), []string{"secret", "revoke", "GITHUB_TOKEN", "--skill", "sec-demo"}); code != 0 {
		t.Fatalf("secret revoke failed: %s", stderr.String())
	}
	if code := a.run(context.Background(), []string{"secret", "delete", "EXTRA_KEY", "--skill", "sec-demo"}); code != 0 {
		t.Fatalf("secret delete --skill failed: %s", stderr.String())
	}
	if code := a.run(context.Background(), []string{"run", "sec-demo", "check"}); code != 0 {
		t.Fatalf("run after revoke failed: %s", stderr.String())
	}
	if len(backend.lastReq.Secrets) != 0 {
		t.Errorf("expected zero secrets after revoke+delete, got %#v", backend.lastReq.Secrets)
	}
}

func TestCLI_EgressBlockEventAuditing(t *testing.T) {
	a, stdout, stderr, _, _ := newTestApp(t, "", &stubBackend{}, nil)
	handler := a.egressBlockAuditHandler(audit.CallerMCPStdio)

	handler(egress.BlockEvent{
		Timestamp:  time.Now().UTC(),
		SkillName:  "github-mcp",
		TargetHost: "evil.example.com",
		TargetPort: 443,
		Reason:     "outbound domain denied by allowlist: evil.example.com",
	})

	if code := a.run(context.Background(), []string{"audit", "--skill", "github-mcp", "--status", "blocked", "--json"}); code != 0 {
		t.Fatalf("audit query failed: %s", stderr.String())
	}
	var recs []audit.Record
	if err := json.Unmarshal(stdout.Bytes(), &recs); err != nil || len(recs) != 1 {
		t.Fatalf("expected 1 blocked egress audit record, err=%v recs=%+v", err, recs)
	}
	if recs[0].ToolName != "egress_proxy" || recs[0].ExitCode != 403 || !strings.Contains(recs[0].ArgsJSON, "evil.example.com") {
		t.Errorf("unexpected egress audit record: %+v", recs[0])
	}
}

func TestCLI_ClientConnectListAndDisconnectWorkflow(t *testing.T) {
	a, stdout, stderr, _, _ := newTestApp(t, "", &stubBackend{}, nil)

	// Install media-kit so --sync-skills has an installed skill to mirror.
	mediaKitDir := filepath.Join("..", "..", "examples", "media-kit")
	if code := a.run(context.Background(), []string{"install", "-y", mediaKitDir}); code != 0 {
		t.Fatalf("install media-kit failed: %s", stderr.String())
	}

	// 1. Dry-run preview does not mutate client config.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"client", "connect", "cursor", "--dry-run", "--sync-skills"}); code != 0 {
		t.Fatalf("client connect dry-run failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "[dry-run]") || !strings.Contains(stdout.String(), "/usr/local/bin/skrun") {
		t.Errorf("unexpected dry-run output:\n%s", stdout.String())
	}

	// 2. Connect cursor with --sync-skills and codex over HTTP (verifying token is redacted in output).
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"client", "connect", "cursor", "--sync-skills"}); code != 0 {
		t.Fatalf("client connect cursor failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Connected Cursor MCP config") || !strings.Contains(stdout.String(), "1 skill(s) synced") {
		t.Errorf("unexpected connect cursor output:\n%s", stdout.String())
	}

	const httpTok = "super-secret-client-token"
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"client", "connect", "codex", "--transport", "http", "--token", httpTok}); code != 0 {
		t.Fatalf("client connect codex failed: %s", stderr.String())
	}
	if strings.Contains(stdout.String(), httpTok) || strings.Contains(stderr.String(), httpTok) {
		t.Fatal("client connect leaked Bearer token to terminal output")
	}

	// 3. `skrun client list --json` reports cursor & codex connected cleanly.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"client", "list", "--json"}); code != 0 {
		t.Fatalf("client list --json failed: %s", stderr.String())
	}
	var entries []clientListEntry
	if err := json.Unmarshal(stdout.Bytes(), &entries); err != nil || len(entries) != 4 {
		t.Fatalf("expected 4 client entries, err=%v entries=%+v", err, entries)
	}
	byID := make(map[registry.ClientID]clientListEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	if !byID[registry.ClientCursor].Connected || !byID[registry.ClientCursor].SkillsSyncEnabled {
		t.Errorf("expected cursor connected + sync enabled: %+v", byID[registry.ClientCursor])
	}
	if !byID[registry.ClientCodex].Connected || byID[registry.ClientCodex].Transport != "http" {
		t.Errorf("expected codex connected over http: %+v", byID[registry.ClientCodex])
	}

	// 4. Disconnect cursor removes MCP entry and cleans up cursor synced SKILL.md.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"client", "disconnect", "cursor"}); code != 0 {
		t.Fatalf("client disconnect cursor failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Disabled cursor SKILL.md sync") {
		t.Errorf("expected cursor sync cleanup notice:\n%s", stdout.String())
	}

	// Verify cursor is now disconnected.
	stdout.Reset()
	if code := a.run(context.Background(), []string{"client", "list", "--json"}); code != 0 {
		t.Fatalf("client list after disconnect failed: %s", stderr.String())
	}
	var after []clientListEntry
	_ = json.Unmarshal(stdout.Bytes(), &after)
	for _, e := range after {
		if e.ID == registry.ClientCursor && (e.Connected || e.SkillsSyncEnabled) {
			t.Errorf("expected cursor fully disconnected, got %+v", e)
		}
	}
}

type fakeCLIGitClient struct {
	cloneFn  func(repoURL, destDir, branch string) (string, string, error)
	updateFn func(repoDir, branch string) (string, error)
}

func (f *fakeCLIGitClient) CheckInstalled(ctx context.Context) (string, error) {
	return "git version 2.47.0", nil
}

func (f *fakeCLIGitClient) Clone(ctx context.Context, repoURL, destDir, branch string) (string, string, error) {
	return f.cloneFn(repoURL, destDir, branch)
}

func (f *fakeCLIGitClient) Update(ctx context.Context, repoDir, branch string) (string, error) {
	return f.updateFn(repoDir, branch)
}

func writeCLITapSkill(t *testing.T, skillsDir, name, desc string) {
	t.Helper()
	dir := filepath.Join(skillsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "name: " + name + "\nversion: 1.0.0\ndescription: " + desc + "\nimage: alpine:3.20\ntools:\n  - name: ping\n    command: [\"echo\", \"ok\"]\n"
	if err := os.WriteFile(filepath.Join(dir, registry.ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, registry.WorkflowFilename), []byte("# "+name+" workflow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCLI_RemoteTapWorkflowAndInstallResolution(t *testing.T) {
	a, stdout, stderr, skrunHome, _ := newTestApp(t, "", &stubBackend{}, nil)

	gitStub := &fakeCLIGitClient{
		cloneFn: func(repoURL, destDir, branch string) (string, string, error) {
			if strings.Contains(repoURL, "official") {
				writeCLITapSkill(t, filepath.Join(destDir, "skills"), "remote-kit", "Official remote toolkit")
				writeCLITapSkill(t, filepath.Join(destDir, "skills"), "dup-kit", "Official dup")
				return "aa11bb2", "main", nil
			}
			writeCLITapSkill(t, filepath.Join(destDir, "skills"), "dup-kit", "Community dup")
			return "cc33dd4", "main", nil
		},
		updateFn: func(repoDir, branch string) (string, error) {
			return "ee55ff6", nil
		},
	}
	a.newTapManager = func() (*registry.TapManager, error) {
		return registry.NewTapManager(
			registry.WithTapHomeDir(skrunHome),
			registry.WithGitClient(gitStub),
		)
	}

	// 1. Add two remote taps.
	if code := a.run(context.Background(), []string{"tap", "add", "official", "https://github.com/Toh-ku/skrun-official.git"}); code != 0 {
		t.Fatalf("tap add official failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), `Added tap "official"`) || !strings.Contains(stdout.String(), "2 skill(s)") {
		t.Errorf("unexpected tap add output: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"tap", "add", "community", "git@github.com:org/community.git"}); code != 0 {
		t.Fatalf("tap add community failed: %s", stderr.String())
	}

	// 2. `skrun tap search` finds remote-kit cleanly.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"tap", "search", "remote", "--json"}); code != 0 {
		t.Fatalf("tap search failed: %s", stderr.String())
	}
	var entries []registry.TapSkillEntry
	if err := json.Unmarshal(stdout.Bytes(), &entries); err != nil || len(entries) != 1 || entries[0].Name != "remote-kit" {
		t.Fatalf("unexpected tap search json: err=%v entries=%+v", err, entries)
	}

	// 3. `skrun install dup-kit` fails closed due to ambiguity across official & community.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"install", "-y", "dup-kit"}); code != 1 {
		t.Fatalf("expected exit 1 on ambiguous bare skill install, got %d", code)
	}
	if !strings.Contains(stderr.String(), "ambiguous") {
		t.Errorf("expected ambiguity error, got: %s", stderr.String())
	}

	// 4. `skrun install official/remote-kit` installs cleanly and records tap provenance.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"install", "-y", "official/remote-kit"}); code != 0 {
		t.Fatalf("install official/remote-kit failed: %s", stderr.String())
	}
	mgr, _ := a.newManager()
	inst, err := mgr.GetInstalled(context.Background(), "remote-kit")
	if err != nil {
		t.Fatalf("GetInstalled remote-kit: %v", err)
	}
	if inst.Meta.Source != "tap:official/remote-kit@aa11bb2" {
		t.Errorf("install source = %q, want tap:official/remote-kit@aa11bb2", inst.Meta.Source)
	}

	// 5. `skrun tap update official`, `skrun tap list --json`, and `skrun tap remove community`.
	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"tap", "update", "official"}); code != 0 {
		t.Fatalf("tap update failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "aa11bb2 -> ee55ff6") {
		t.Errorf("unexpected tap update output: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"tap", "remove", "community"}); code != 0 {
		t.Fatalf("tap remove failed: %s", stderr.String())
	}

	stdout.Reset()
	if code := a.run(context.Background(), []string{"tap", "list", "--json"}); code != 0 {
		t.Fatalf("tap list --json failed: %s", stderr.String())
	}
	var taps []registry.TapInfo
	if err := json.Unmarshal(stdout.Bytes(), &taps); err != nil || len(taps) != 1 || taps[0].Name != "official" {
		t.Fatalf("unexpected taps list after remove: err=%v taps=%+v", err, taps)
	}
}

func TestCLI_UI_NonTTYGuardAndDependencyWiring(t *testing.T) {
	t.Run("exits cleanly with error when stdout/stdin is not a TTY", func(t *testing.T) {
		a, _, stderr, _, _ := newTestApp(t, "", &stubBackend{}, nil)
		if code := a.run(context.Background(), []string{"ui"}); code != 1 {
			t.Fatalf("non-TTY ui exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "requires an interactive terminal (TTY)") {
			t.Errorf("unexpected non-TTY error: %s", stderr.String())
		}
	})

	t.Run("wires manager, audit, and secret vault into tui.Run when TTY is available", func(t *testing.T) {
		backend := &stubBackend{}
		a, _, stderr, _, _ := newTestApp(t, "", backend, nil)
		a.isTTY = func() bool { return true }

		var captured tui.Config
		called := false
		a.runTUI = func(ctx context.Context, cfg tui.Config) error {
			called = true
			captured = cfg
			return nil
		}

		if code := a.run(context.Background(), []string{"ui"}); code != 0 {
			t.Fatalf("ui exit code = %d, stderr=%s", code, stderr.String())
		}
		if !called {
			t.Fatal("expected runTUI to be called")
		}
		if captured.Skills == nil || captured.Audit == nil || captured.Secrets == nil {
			t.Errorf("expected Skills/Audit/Secrets wired into tui.Config, got %+v", captured)
		}
		if !backend.closed {
			t.Error("expected backend.Close() after ui exits")
		}
	})
}

func TestCLI_RunMCPStdioGuidance(t *testing.T) {
	a, stdout, stderr, _, _ := newTestApp(t, "", &stubBackend{}, nil)

	skillDir := filepath.Join(t.TempDir(), "github-mcp")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `name: github-mcp
version: 1.0.0
description: Official GitHub MCP server
image: ghcr.io/github/github-mcp-server:latest
mode: mcp-stdio
permissions:
  network: allowlist
  allowed_domains:
    - api.github.com
  workspace: none
  secrets:
    - GITHUB_PERSONAL_ACCESS_TOKEN
`
	if err := os.WriteFile(filepath.Join(skillDir, "skill.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# GitHub MCP\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if code := a.run(context.Background(), []string{"install", "-y", skillDir}); code != 0 {
		t.Fatalf("install github-mcp failed: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"run", "github-mcp"}); code != 0 {
		t.Fatalf("skrun run github-mcp exit code = %d, want 0 (stderr=%s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `uses mode "mcp-stdio"`) || !strings.Contains(stdout.String(), "skrun serve") {
		t.Errorf("unexpected stdout for mcp-stdio inspect: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := a.run(context.Background(), []string{"run", "github-mcp", "list_issues"}); code != 1 {
		t.Fatalf("skrun run github-mcp list_issues exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), `cannot invoke github-mcp/list_issues directly`) || !strings.Contains(stderr.String(), "skrun serve") {
		t.Errorf("unexpected stderr for mcp-stdio direct tool call: %s", stderr.String())
	}
}

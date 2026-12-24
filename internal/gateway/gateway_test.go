package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/secret"
	"github.com/tohku/skrun/internal/spec"
)

type fakeGatewayBackend struct {
	mu sync.Mutex

	execFn    func(ctx context.Context, skill *spec.SkillSpec, req runtime.ExecRequest) (*runtime.ExecResult, error)
	lastSkill *spec.SkillSpec
	lastReq   runtime.ExecRequest
}

func (f *fakeGatewayBackend) HealthCheck(ctx context.Context) error { return nil }

func (f *fakeGatewayBackend) Exec(ctx context.Context, skill *spec.SkillSpec, req runtime.ExecRequest) (*runtime.ExecResult, error) {
	f.mu.Lock()
	f.lastSkill = skill
	f.lastReq = req
	fn := f.execFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, skill, req)
	}
	return &runtime.ExecResult{Stdout: "ok", ExitCode: 0, Duration: 5 * time.Millisecond}, nil
}

func (f *fakeGatewayBackend) Close() error { return nil }

func newTestManager(t *testing.T) *registry.Manager {
	t.Helper()
	home := filepath.Join(t.TempDir(), ".skrun")
	agents := filepath.Join(t.TempDir(), ".agents", "skills")
	mgr, err := registry.NewManager(
		registry.WithHomeDir(home),
		registry.WithAgentsSkillsDir(agents),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return mgr
}

func installTestSkill(t *testing.T, mgr *registry.Manager, manifestYAML, workflowMD string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, registry.ManifestFilename), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, registry.WorkflowFilename), []byte(workflowMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.InstallFromPath(context.Background(), dir, registry.InstallOptions{}); err != nil {
		t.Fatalf("InstallFromPath: %v", err)
	}
}

func pathToFileURI(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + (&url.URL{Path: slashed}).EscapedPath()
}

func TestGateway_CommandSkillToolsResourcesPromptsDynamicAndAudit(t *testing.T) {
	mgr := newTestManager(t)
	mediaKitDir := filepath.Join("..", "..", "examples", "media-kit")
	if _, err := mgr.InstallFromPath(context.Background(), mediaKitDir, registry.InstallOptions{}); err != nil {
		t.Fatalf("install media-kit: %v", err)
	}

	auditLogger, err := audit.NewSQLiteLogger(audit.WithHomeDir(mgr.HomeDir()))
	if err != nil {
		t.Fatalf("NewSQLiteLogger: %v", err)
	}
	defer auditLogger.Close()

	wsDir := t.TempDir()
	backend := &fakeGatewayBackend{
		execFn: func(ctx context.Context, skill *spec.SkillSpec, req runtime.ExecRequest) (*runtime.ExecResult, error) {
			if req.Entrypoint == "ffprobe" && len(req.Args) > 0 && req.Args[0] == "../escape.mp4" {
				return nil, errors.New("entrypoint \"ffprobe\" argument: host absolute path escapes workspace boundary (secret-val-999)")
			}
			if req.Entrypoint == "ffmpeg" && len(req.Args) > 0 && req.Args[0] == "bad.mp4" {
				return &runtime.ExecResult{Stderr: "ffmpeg failed", ExitCode: 2, Duration: 8 * time.Millisecond}, nil
			}
			return &runtime.ExecResult{Stdout: `{"duration":"10.0"}`, ExitCode: 0, Duration: 12 * time.Millisecond}, nil
		},
	}

	var errOut bytes.Buffer
	gw, err := NewUnifiedServer(Config{
		Store:        mgr,
		Backend:      backend,
		Audit:        auditLogger,
		WorkspaceDir: wsDir,
		ErrOut:       &errOut,
	})
	if err != nil {
		t.Fatalf("NewUnifiedServer: %v", err)
	}
	defer gw.Close()

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	defer cancelSrv()

	srvDone := make(chan error, 1)
	go func() {
		srvDone <- gw.ServeTransport(srvCtx, srvTransport, audit.CallerMCPStdio)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(context.Background(), cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cs.Close()

	// 1. ListTools verifies single `<skill>__exec` tool with entrypoint enum JSON Schema.
	toolsRes, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) != 1 {
		t.Fatalf("len(Tools) = %d, want 1", len(toolsRes.Tools))
	}
	if toolsRes.Tools[0].Name != "media-kit__exec" {
		t.Errorf("unexpected tool name: %q, want media-kit__exec", toolsRes.Tools[0].Name)
	}
	schemaBytes, _ := json.Marshal(toolsRes.Tools[0].InputSchema)
	if !strings.Contains(string(schemaBytes), `"enum":["ffprobe","ffmpeg"]`) || !strings.Contains(string(schemaBytes), `"required":["entrypoint"]`) {
		t.Errorf("unexpected JSON schema for media-kit__exec: %s", string(schemaBytes))
	}

	// 2. Resources & Prompts expose SKILL.md without workflow loss.
	resList, err := cs.ListResources(context.Background(), &mcp.ListResourcesParams{})
	if err != nil || len(resList.Resources) != 1 || resList.Resources[0].URI != "skill://media-kit/SKILL.md" {
		t.Fatalf("unexpected resources: err=%v list=%+v", err, resList)
	}
	readRes, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "skill://media-kit/SKILL.md"})
	if err != nil || len(readRes.Contents) != 1 || !strings.Contains(readRes.Contents[0].Text, "media-kit__exec") {
		t.Fatalf("unexpected ReadResource: err=%v res=%+v", err, readRes)
	}

	promptList, err := cs.ListPrompts(context.Background(), &mcp.ListPromptsParams{})
	if err != nil || len(promptList.Prompts) != 1 || promptList.Prompts[0].Name != "media-kit" {
		t.Fatalf("unexpected prompts: err=%v list=%+v", err, promptList)
	}
	promptRes, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "media-kit"})
	if err != nil || len(promptRes.Messages) != 1 {
		t.Fatalf("unexpected GetPrompt: err=%v res=%+v", err, promptRes)
	}

	// 3. CallTool ok / non-zero error / blocked error.
	callOK, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "media-kit__exec",
		Arguments: map[string]any{"entrypoint": "ffprobe", "args": []string{"demo.mp4"}},
	})
	if err != nil || callOK.IsError {
		t.Fatalf("CallTool ok failed: err=%v res=%+v", err, callOK)
	}
	if got := extractTextSummary(callOK.Content); got != `{"duration":"10.0"}` {
		t.Errorf("CallTool ok text = %q", got)
	}

	callNonZero, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "media-kit__exec",
		Arguments: map[string]any{"entrypoint": "ffmpeg", "args": []string{"bad.mp4"}},
	})
	if err != nil || !callNonZero.IsError {
		t.Fatalf("expected IsError=true on non-zero exit, err=%v res=%+v", err, callNonZero)
	}

	callBlocked, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "media-kit__exec",
		Arguments: map[string]any{"entrypoint": "ffprobe", "args": []string{"../escape.mp4"}},
	})
	if err != nil || !callBlocked.IsError {
		t.Fatalf("expected IsError=true on blocked path, err=%v res=%+v", err, callBlocked)
	}

	// 4. Verify audit records persisted with accurate statuses and entrypoint tool names.
	recs, err := auditLogger.List(context.Background(), 10)
	if err != nil || len(recs) != 3 {
		t.Fatalf("expected 3 audit records, err=%v len=%d", err, len(recs))
	}
	if recs[0].Status != audit.StatusBlocked || recs[1].Status != audit.StatusError || recs[2].Status != audit.StatusOK {
		t.Errorf("unexpected audit statuses (newest first): %s, %s, %s", recs[0].Status, recs[1].Status, recs[2].Status)
	}
	if recs[2].Caller != audit.CallerMCPStdio || recs[2].ToolName != "ffprobe" {
		t.Errorf("Caller/ToolName = %q/%q, want %q/ffprobe", recs[2].Caller, recs[2].ToolName, audit.CallerMCPStdio)
	}

	// 5. Dynamic skill discovery without restarting the gateway session.
	installTestSkill(t, mgr, `
name: echo-kit
version: 1.0.0
image: alpine:3.20
entrypoints:
  - echo
permissions:
  network: none
  workspace: none
`, "# Echo Kit Workflow\n")

	toolsAfterInstall, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil || len(toolsAfterInstall.Tools) != 2 {
		t.Fatalf("expected 2 tools after hot install, err=%v len=%d", err, len(toolsAfterInstall.Tools))
	}

	if err := mgr.Uninstall(context.Background(), "media-kit"); err != nil {
		t.Fatalf("Uninstall media-kit: %v", err)
	}
	toolsAfterRemove, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil || len(toolsAfterRemove.Tools) != 1 || toolsAfterRemove.Tools[0].Name != "echo-kit__exec" {
		t.Fatalf("expected only echo-kit__exec after uninstall, err=%v tools=%+v", err, toolsAfterRemove.Tools)
	}

	cancelSrv()
	if err := <-srvDone; err != nil {
		t.Errorf("ServeTransport returned unexpected error: %v", err)
	}
}

func TestGateway_WorkspaceRootsAndExplicitCeiling(t *testing.T) {
	mgr := newTestManager(t)
	installTestSkill(t, mgr, `
name: ws-skill
version: 1.0.0
image: alpine:3.20
entrypoints:
  - cat
permissions:
  network: none
  workspace: ro
`, "# WS Skill\n")

	t.Run("adopts client MCP root when --workspace is not explicit", func(t *testing.T) {
		startupDir := t.TempDir()
		rootDir := t.TempDir()
		canonicalRoot, _ := runtime.ValidateWorkspaceDir(rootDir)

		backend := &fakeGatewayBackend{}
		gw, err := NewUnifiedServer(Config{
			Store:             mgr,
			Backend:           backend,
			WorkspaceDir:      startupDir,
			WorkspaceExplicit: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer gw.Close()

		srvT, cliT := mcp.NewInMemoryTransports()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = gw.ServeTransport(ctx, srvT, audit.CallerMCPStdio) }()

		client := mcp.NewClient(&mcp.Implementation{Name: "roots-client", Version: "1.0"}, nil)
		client.AddRoots(&mcp.Root{Name: "project", URI: pathToFileURI(rootDir)})
		cs, err := client.Connect(context.Background(), cliT, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "ws-skill__exec",
			Arguments: map[string]any{"entrypoint": "cat", "args": []string{"README.md"}},
		})
		if err != nil || res.IsError {
			t.Fatalf("CallTool failed: err=%v res=%+v", err, res)
		}
		if backend.lastReq.WorkspaceDir != canonicalRoot {
			t.Errorf("WorkspaceDir = %q, want client root %q", backend.lastReq.WorkspaceDir, canonicalRoot)
		}
	})

	t.Run("explicit --workspace acts as ceiling against outside client root", func(t *testing.T) {
		explicitBase := t.TempDir()
		subDir := filepath.Join(explicitBase, "subproject")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideDir := t.TempDir()

		canonicalBase, _ := runtime.ValidateWorkspaceDir(explicitBase)
		canonicalSub, _ := runtime.ValidateWorkspaceDir(subDir)

		var errOut bytes.Buffer
		backend := &fakeGatewayBackend{}
		gw, err := NewUnifiedServer(Config{
			Store:             mgr,
			Backend:           backend,
			WorkspaceDir:      explicitBase,
			WorkspaceExplicit: true,
			ErrOut:            &errOut,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer gw.Close()

		srvT, cliT := mcp.NewInMemoryTransports()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = gw.ServeTransport(ctx, srvT, audit.CallerMCPStdio) }()

		client := mcp.NewClient(&mcp.Implementation{Name: "roots-client", Version: "1.0"}, nil)
		client.AddRoots(&mcp.Root{Name: "outside", URI: pathToFileURI(outsideDir)})
		cs, err := client.Connect(context.Background(), cliT, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		// Outside root is clamped to explicitBase.
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "ws-skill__exec",
			Arguments: map[string]any{"entrypoint": "cat", "args": []string{"a.txt"}},
		}); err != nil {
			t.Fatal(err)
		}
		if backend.lastReq.WorkspaceDir != canonicalBase {
			t.Errorf("expected outside root clamped to %q, got %q", canonicalBase, backend.lastReq.WorkspaceDir)
		}

		// Subdirectory inside explicitBase is accepted.
		client.RemoveRoots(pathToFileURI(outsideDir))
		client.AddRoots(&mcp.Root{Name: "sub", URI: pathToFileURI(subDir)})
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "ws-skill__exec",
			Arguments: map[string]any{"entrypoint": "cat", "args": []string{"b.txt"}},
		}); err != nil {
			t.Fatal(err)
		}
		if backend.lastReq.WorkspaceDir != canonicalSub {
			t.Errorf("expected in-bounds subdir root %q, got %q", canonicalSub, backend.lastReq.WorkspaceDir)
		}
	})

	t.Run("blocks workspace-requiring skill when no workspace is available", func(t *testing.T) {
		auditLogger, err := audit.NewSQLiteLogger(audit.WithHomeDir(mgr.HomeDir()))
		if err != nil {
			t.Fatal(err)
		}
		defer auditLogger.Close()

		gw, err := NewUnifiedServer(Config{
			Store:        mgr,
			Backend:      &fakeGatewayBackend{},
			Audit:        auditLogger,
			WorkspaceDir: "",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer gw.Close()

		srvT, cliT := mcp.NewInMemoryTransports()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = gw.ServeTransport(ctx, srvT, audit.CallerMCPStdio) }()

		client := mcp.NewClient(&mcp.Implementation{Name: "no-ws-client", Version: "1.0"}, nil)
		cs, err := client.Connect(context.Background(), cliT, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "ws-skill__exec",
			Arguments: map[string]any{"entrypoint": "cat", "args": []string{"a.txt"}},
		})
		if err != nil || !res.IsError {
			t.Fatalf("expected IsError=true when workspace missing, err=%v res=%+v", err, res)
		}
		recs, err := auditLogger.Query(context.Background(), audit.QueryFilter{SkillName: "ws-skill", Status: audit.StatusBlocked})
		if err != nil || len(recs) != 1 {
			t.Fatalf("expected 1 blocked audit record, err=%v len=%d", err, len(recs))
		}
	})
}

type memListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMemListener() *memListener {
	return &memListener{
		ch:     make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8765}
}

func (l *memListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	serverConn, clientConn := net.Pipe()
	select {
	case l.ch <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, ctx.Err()
	}
}

type headerInjectTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerInjectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	for k, v := range h.headers {
		cloned.Header.Set(k, v)
	}
	return h.base.RoundTrip(cloned)
}

func TestGateway_StreamableHTTPTransportAndSecurity(t *testing.T) {
	mgr := newTestManager(t)
	installTestSkill(t, mgr, `
name: http-skill
version: 1.0.0
image: alpine:3.20
entrypoints:
  - echo
permissions:
  network: none
  workspace: none
`, "# HTTP Skill\n")

	auditLogger, err := audit.NewSQLiteLogger(audit.WithHomeDir(mgr.HomeDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer auditLogger.Close()

	backend := &fakeGatewayBackend{
		execFn: func(ctx context.Context, skill *spec.SkillSpec, req runtime.ExecRequest) (*runtime.ExecResult, error) {
			return &runtime.ExecResult{Stdout: "pong", ExitCode: 0, Duration: 3 * time.Millisecond}, nil
		},
	}

	const secretToken = "skrun-test-bearer-token"
	gw, err := NewUnifiedServer(Config{
		Store:     mgr,
		Backend:   backend,
		Audit:     auditLogger,
		AuthToken: secretToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	ln := newMemListener()
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- gw.serveListener(srvCtx, ln)
	}()
	defer func() {
		cancelSrv()
		<-srvDone
	}()

	const endpoint = "http://127.0.0.1:8765/mcp"
	baseTransport := &http.Transport{
		DialContext: ln.DialContext,
	}
	rawClient := &http.Client{Transport: baseTransport}

	// 1. Missing Bearer token -> 401 Unauthorized.
	resp, err := rawClient.Post(endpoint, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("unauthenticated POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated status = %d, want 401", resp.StatusCode)
	}

	// 2. Non-loopback Origin -> 403 Forbidden even with valid Bearer token.
	evilReq, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{}`))
	evilReq.Header.Set("Origin", "https://evil.example.com")
	evilReq.Header.Set("Authorization", "Bearer "+secretToken)
	evilResp, err := rawClient.Do(evilReq)
	if err != nil {
		t.Fatalf("evil origin POST: %v", err)
	}
	_ = evilResp.Body.Close()
	if evilResp.StatusCode != http.StatusForbidden {
		t.Errorf("non-loopback Origin status = %d, want 403", evilResp.StatusCode)
	}

	// 3. Valid Streamable HTTP MCP client with Bearer token + loopback Origin works end-to-end.
	httpClient := &http.Client{
		Transport: &headerInjectTransport{
			base: baseTransport,
			headers: map[string]string{
				"Authorization": "Bearer " + secretToken,
				"Origin":        "http://localhost:3000",
			},
		},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "http-mcp-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("StreamableClientTransport Connect: %v", err)
	}
	defer cs.Close()

	toolsRes, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil || len(toolsRes.Tools) != 1 || toolsRes.Tools[0].Name != "http-skill__exec" {
		t.Fatalf("unexpected Streamable HTTP tools: err=%v res=%+v", err, toolsRes)
	}

	callRes, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "http-skill__exec",
		Arguments: map[string]any{"entrypoint": "echo", "args": []string{"pong"}},
	})
	if err != nil || callRes.IsError || extractTextSummary(callRes.Content) != "pong" {
		t.Fatalf("unexpected Streamable HTTP CallTool: err=%v res=%+v", err, callRes)
	}

	recs, err := auditLogger.Query(context.Background(), audit.QueryFilter{Caller: audit.CallerMCPHTTP})
	if err != nil || len(recs) != 1 || recs[0].ToolName != "echo" {
		t.Fatalf("expected 1 mcp-http audit record, err=%v recs=%+v", err, recs)
	}
}

func TestGateway_SecretBrokerIsolationAndAuditScrubbing(t *testing.T) {
	mgr := newTestManager(t)
	installTestSkill(t, mgr, `
name: broker-skill
version: 1.0.0
image: alpine:3.20
entrypoints:
  - echo
permissions:
  network: none
  workspace: none
  secrets:
    - API_TOKEN
`, "# Broker Skill\n")

	vault, err := secret.NewFileVault(secret.WithHomeDir(mgr.HomeDir()), secret.WithGetenv(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	const vaultSecret = "sk_live_brokerSecret999"
	if err := vault.Set(context.Background(), "API_TOKEN", vaultSecret); err != nil {
		t.Fatal(err)
	}
	if err := vault.Grant(context.Background(), "broker-skill", "API_TOKEN"); err != nil {
		t.Fatal(err)
	}

	auditLogger, err := audit.NewSQLiteLogger(audit.WithHomeDir(mgr.HomeDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer auditLogger.Close()

	backend := &fakeGatewayBackend{
		execFn: func(ctx context.Context, skill *spec.SkillSpec, req runtime.ExecRequest) (*runtime.ExecResult, error) {
			if req.Secrets["API_TOKEN"] != vaultSecret {
				return nil, errors.New("expected granted vault secret")
			}
			// Simulate error echoing secret to confirm gateway audit scrubbing works on vault secrets too.
			return nil, errors.New("upstream rejected token " + vaultSecret)
		},
	}

	gw, err := NewUnifiedServer(Config{
		Store:   mgr,
		Backend: backend,
		Audit:   auditLogger,
		Secrets: vault,
		Getenv:  func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	srvT, cliT := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = gw.ServeTransport(ctx, srvT, audit.CallerMCPStdio) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "sec-client", Version: "1.0"}, nil)
	cs, err := client.Connect(context.Background(), cliT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "broker-skill__exec",
		Arguments: map[string]any{"entrypoint": "echo", "args": []string{"ok"}},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected IsError=true result, err=%v res=%+v", err, res)
	}
	if strings.Contains(extractTextSummary(res.Content), vaultSecret) {
		t.Fatalf("CallTool error text leaked vault secret: %s", extractTextSummary(res.Content))
	}

	recs, err := auditLogger.Query(context.Background(), audit.QueryFilter{SkillName: "broker-skill"})
	if err != nil || len(recs) != 1 {
		t.Fatalf("expected 1 audit record, err=%v len=%d", err, len(recs))
	}
	if strings.Contains(recs[0].ErrorMsg, vaultSecret) || !strings.Contains(recs[0].ErrorMsg, audit.RedactedValue) {
		t.Errorf("audit record failed to scrub vault secret: %q", recs[0].ErrorMsg)
	}
}

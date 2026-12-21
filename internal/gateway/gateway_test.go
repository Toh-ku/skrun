package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

	invokeFn  func(ctx context.Context, skill *spec.SkillSpec, req runtime.InvokeRequest) (*runtime.InvokeResult, error)
	lastSkill *spec.SkillSpec
	lastReq   runtime.InvokeRequest

	openStdioFn func(ctx context.Context, skill *spec.SkillSpec, req runtime.StdioSessionRequest) (runtime.StdioSession, error)
	openCount   atomic.Int32
}

func (f *fakeGatewayBackend) HealthCheck(ctx context.Context) error { return nil }

func (f *fakeGatewayBackend) Invoke(ctx context.Context, skill *spec.SkillSpec, req runtime.InvokeRequest) (*runtime.InvokeResult, error) {
	f.mu.Lock()
	f.lastSkill = skill
	f.lastReq = req
	fn := f.invokeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, skill, req)
	}
	return &runtime.InvokeResult{Stdout: "ok", ExitCode: 0, Duration: 5 * time.Millisecond}, nil
}

func (f *fakeGatewayBackend) OpenStdioSession(ctx context.Context, skill *spec.SkillSpec, req runtime.StdioSessionRequest) (runtime.StdioSession, error) {
	f.openCount.Add(1)
	if f.openStdioFn == nil {
		return nil, errors.New("no stdio handler configured")
	}
	return f.openStdioFn(ctx, skill, req)
}

func (f *fakeGatewayBackend) Close() error { return nil }

type pipeStdioSession struct {
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	done    chan struct{}
	cancel  context.CancelFunc
	once    sync.Once
}

func startFakeUpstreamMCPServer(t *testing.T, server *mcp.Server) *pipeStdioSession {
	t.Helper()
	// client writes -> stdinW -> stdinR -> upstream server reads
	// upstream server writes -> stdoutW -> stdoutR -> client reads
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer stdoutW.Close()
		defer stdinR.Close()
		_ = server.Run(ctx, &mcp.IOTransport{
			Reader: stdinR,
			Writer: stdoutW,
		})
	}()

	return &pipeStdioSession{
		stdinW:  stdinW,
		stdoutR: stdoutR,
		done:    done,
		cancel:  cancel,
	}
}

func (s *pipeStdioSession) Stdin() io.WriteCloser { return s.stdinW }
func (s *pipeStdioSession) Stdout() io.ReadCloser { return s.stdoutR }
func (s *pipeStdioSession) Stderr() string        { return "" }
func (s *pipeStdioSession) Done() <-chan struct{} { return s.done }
func (s *pipeStdioSession) Close() error {
	s.once.Do(func() {
		s.cancel()
		_ = s.stdinW.Close()
		_ = s.stdoutR.Close()
		select {
		case <-s.done:
		case <-time.After(time.Second):
		}
	})
	return nil
}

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
		invokeFn: func(ctx context.Context, skill *spec.SkillSpec, req runtime.InvokeRequest) (*runtime.InvokeResult, error) {
			if req.ToolName == "probe_video" && req.Args["input"] == "../escape.mp4" {
				return nil, errors.New("tool \"probe_video\" file argument \"input\": file path escapes workspace boundary (secret-val-999)")
			}
			if req.ToolName == "to_gif" && req.Args["input"] == "bad.mp4" {
				return &runtime.InvokeResult{Stderr: "ffmpeg failed", ExitCode: 2, Duration: 8 * time.Millisecond}, nil
			}
			return &runtime.InvokeResult{Stdout: `{"duration":"10.0"}`, ExitCode: 0, Duration: 12 * time.Millisecond}, nil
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

	// 1. ListTools verifies namespacing and JSON Schema generation.
	toolsRes, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) != 2 {
		t.Fatalf("len(Tools) = %d, want 2", len(toolsRes.Tools))
	}
	if toolsRes.Tools[0].Name != "media-kit__probe_video" || toolsRes.Tools[1].Name != "media-kit__to_gif" {
		t.Errorf("unexpected tool names: %q, %q", toolsRes.Tools[0].Name, toolsRes.Tools[1].Name)
	}
	schemaBytes, _ := json.Marshal(toolsRes.Tools[1].InputSchema)
	if !strings.Contains(string(schemaBytes), `"type":"integer"`) || !strings.Contains(string(schemaBytes), `"required":["input","output"]`) {
		t.Errorf("unexpected JSON schema for to_gif: %s", string(schemaBytes))
	}

	// 2. Resources & Prompts expose SKILL.md without workflow loss.
	resList, err := cs.ListResources(context.Background(), &mcp.ListResourcesParams{})
	if err != nil || len(resList.Resources) != 1 || resList.Resources[0].URI != "skill://media-kit/SKILL.md" {
		t.Fatalf("unexpected resources: err=%v list=%+v", err, resList)
	}
	readRes, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "skill://media-kit/SKILL.md"})
	if err != nil || len(readRes.Contents) != 1 || !strings.Contains(readRes.Contents[0].Text, "media-kit__probe_video") {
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
		Name:      "media-kit__probe_video",
		Arguments: map[string]any{"input": "demo.mp4"},
	})
	if err != nil || callOK.IsError {
		t.Fatalf("CallTool ok failed: err=%v res=%+v", err, callOK)
	}
	if got := extractTextSummary(callOK.Content); got != `{"duration":"10.0"}` {
		t.Errorf("CallTool ok text = %q", got)
	}

	callNonZero, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "media-kit__to_gif",
		Arguments: map[string]any{"input": "bad.mp4", "output": "out.gif", "duration": 5},
	})
	if err != nil || !callNonZero.IsError {
		t.Fatalf("expected IsError=true on non-zero exit, err=%v res=%+v", err, callNonZero)
	}

	callBlocked, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "media-kit__probe_video",
		Arguments: map[string]any{"input": "../escape.mp4"},
	})
	if err != nil || !callBlocked.IsError {
		t.Fatalf("expected IsError=true on blocked path, err=%v res=%+v", err, callBlocked)
	}

	// 4. Verify audit records persisted with accurate statuses.
	recs, err := auditLogger.List(context.Background(), 10)
	if err != nil || len(recs) != 3 {
		t.Fatalf("expected 3 audit records, err=%v len=%d", err, len(recs))
	}
	if recs[0].Status != audit.StatusBlocked || recs[1].Status != audit.StatusError || recs[2].Status != audit.StatusOK {
		t.Errorf("unexpected audit statuses (newest first): %s, %s, %s", recs[0].Status, recs[1].Status, recs[2].Status)
	}
	if recs[2].Caller != audit.CallerMCPStdio {
		t.Errorf("Caller = %q, want %q", recs[2].Caller, audit.CallerMCPStdio)
	}

	// 5. Dynamic skill discovery without restarting the gateway session.
	installTestSkill(t, mgr, `
name: echo-kit
version: 1.0.0
image: alpine:3.20
permissions:
  network: none
  workspace: none
tools:
  - name: say
    inputs:
      msg:
        type: string
        required: true
    command: ["echo", "{{.msg}}"]
`, "# Echo Kit Workflow\n")

	toolsAfterInstall, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil || len(toolsAfterInstall.Tools) != 3 {
		t.Fatalf("expected 3 tools after hot install, err=%v len=%d", err, len(toolsAfterInstall.Tools))
	}

	if err := mgr.Uninstall(context.Background(), "media-kit"); err != nil {
		t.Fatalf("Uninstall media-kit: %v", err)
	}
	toolsAfterRemove, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil || len(toolsAfterRemove.Tools) != 1 || toolsAfterRemove.Tools[0].Name != "echo-kit__say" {
		t.Fatalf("expected only echo-kit__say after uninstall, err=%v tools=%+v", err, toolsAfterRemove.Tools)
	}

	cancelSrv()
	if err := <-srvDone; err != nil {
		t.Errorf("ServeTransport returned unexpected error: %v", err)
	}
}

func TestGateway_MCPStdioPassthroughPoolAndCrashRecovery(t *testing.T) {
	mgr := newTestManager(t)
	installTestSkill(t, mgr, `
name: demo-mcp
version: 1.0.0
image: mcp/demo:1.0
mode: mcp-stdio
permissions:
  network: none
  workspace: none
  secrets:
    - UPSTREAM_SECRET
`, "# Demo MCP Workflow\n")

	auditLogger, err := audit.NewSQLiteLogger(audit.WithHomeDir(mgr.HomeDir()))
	if err != nil {
		t.Fatalf("NewSQLiteLogger: %v", err)
	}
	defer auditLogger.Close()

	var (
		mu       sync.Mutex
		sessions []*pipeStdioSession
	)
	backend := &fakeGatewayBackend{
		openStdioFn: func(ctx context.Context, skill *spec.SkillSpec, req runtime.StdioSessionRequest) (runtime.StdioSession, error) {
			if req.Secrets["UPSTREAM_SECRET"] != "s3cr3t-value" {
				return nil, errors.New("missing whitelisted UPSTREAM_SECRET")
			}
			upstream := mcp.NewServer(&mcp.Implementation{Name: "upstream-demo", Version: "1.0.0"}, nil)
			upstream.AddTool(&mcp.Tool{
				Name:        "greet",
				Description: "Greet a user from inside the container",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string"},
					},
					"required": []string{"name"},
				},
			}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				var args map[string]any
				_ = json.Unmarshal(req.Params.Arguments, &args)
				return &mcp.CallToolResult{
					Content: []mcp.Content{
						&mcp.TextContent{Text: "hello " + args["name"].(string)},
					},
				}, nil
			})
			ps := startFakeUpstreamMCPServer(t, upstream)
			mu.Lock()
			sessions = append(sessions, ps)
			mu.Unlock()
			return ps, nil
		},
	}

	gw, err := NewUnifiedServer(Config{
		Store:   mgr,
		Backend: backend,
		Audit:   auditLogger,
		IdleTTL: 200 * time.Millisecond,
		Getenv: func(k string) (string, bool) {
			if k == "UPSTREAM_SECRET" {
				return "s3cr3t-value", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("NewUnifiedServer: %v", err)
	}
	defer gw.Close()

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	defer cancelSrv()
	go func() { _ = gw.ServeTransport(srvCtx, srvTransport, audit.CallerMCPStdio) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(context.Background(), cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cs.Close()

	// 1. tools/list dynamically discovers upstream greet tool as demo-mcp__greet.
	listRes, err := cs.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil || len(listRes.Tools) != 1 || listRes.Tools[0].Name != "demo-mcp__greet" {
		t.Fatalf("unexpected tools/list for mcp-stdio: err=%v tools=%+v", err, listRes)
	}

	// 2. CallTool reuses the warm upstream session (openCount stays 1).
	callRes, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "demo-mcp__greet",
		Arguments: map[string]any{"name": "skrun"},
	})
	if err != nil || callRes.IsError || extractTextSummary(callRes.Content) != "hello skrun" {
		t.Fatalf("unexpected upstream CallTool result: err=%v res=%+v", err, callRes)
	}
	if got := backend.openCount.Load(); got != 1 {
		t.Fatalf("expected warm pool reuse (openCount=1), got %d", got)
	}

	// 3. Simulate container crash: closing the session forces transparent recovery on next call.
	mu.Lock()
	firstSess := sessions[0]
	mu.Unlock()
	_ = firstSess.Close()

	callRes2, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "demo-mcp__greet",
		Arguments: map[string]any{"name": "recovered"},
	})
	if err != nil || callRes2.IsError || extractTextSummary(callRes2.Content) != "hello recovered" {
		t.Fatalf("expected transparent crash recovery, err=%v res=%+v", err, callRes2)
	}
	if got := backend.openCount.Load(); got != 2 {
		t.Fatalf("expected openCount=2 after crash recovery, got %d", got)
	}

	// 4. Verify audit log recorded both upstream invocations.
	recs, err := auditLogger.Query(context.Background(), audit.QueryFilter{SkillName: "demo-mcp"})
	if err != nil || len(recs) != 2 {
		t.Fatalf("expected 2 audit records for demo-mcp, err=%v len=%d", err, len(recs))
	}

	// 5. Idle TTL evicts the upstream session automatically.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if gw.stdioPool.size() == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if gw.stdioPool.size() != 0 {
		t.Errorf("expected idle TTL to evict upstream mcp-stdio session, pool size=%d", gw.stdioPool.size())
	}
}

func TestGateway_WorkspaceRootsAndExplicitCeiling(t *testing.T) {
	mgr := newTestManager(t)
	installTestSkill(t, mgr, `
name: ws-skill
version: 1.0.0
image: alpine:3.20
permissions:
  network: none
  workspace: ro
tools:
  - name: read
    inputs:
      file:
        type: file
        required: true
    command: ["cat", "/workspace/{{.file}}"]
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
			Name:      "ws-skill__read",
			Arguments: map[string]any{"file": "README.md"},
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
			Name:      "ws-skill__read",
			Arguments: map[string]any{"file": "a.txt"},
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
			Name:      "ws-skill__read",
			Arguments: map[string]any{"file": "b.txt"},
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
			Name:      "ws-skill__read",
			Arguments: map[string]any{"file": "a.txt"},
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
permissions:
  network: none
  workspace: none
tools:
  - name: ping
    command: ["echo", "pong"]
`, "# HTTP Skill\n")

	auditLogger, err := audit.NewSQLiteLogger(audit.WithHomeDir(mgr.HomeDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer auditLogger.Close()

	backend := &fakeGatewayBackend{
		invokeFn: func(ctx context.Context, skill *spec.SkillSpec, req runtime.InvokeRequest) (*runtime.InvokeResult, error) {
			return &runtime.InvokeResult{Stdout: "pong", ExitCode: 0, Duration: 3 * time.Millisecond}, nil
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
	if err != nil || len(toolsRes.Tools) != 1 || toolsRes.Tools[0].Name != "http-skill__ping" {
		t.Fatalf("unexpected Streamable HTTP tools: err=%v res=%+v", err, toolsRes)
	}

	callRes, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "http-skill__ping",
	})
	if err != nil || callRes.IsError || extractTextSummary(callRes.Content) != "pong" {
		t.Fatalf("unexpected Streamable HTTP CallTool: err=%v res=%+v", err, callRes)
	}

	recs, err := auditLogger.Query(context.Background(), audit.QueryFilter{Caller: audit.CallerMCPHTTP})
	if err != nil || len(recs) != 1 || recs[0].ToolName != "ping" {
		t.Fatalf("expected 1 mcp-http audit record, err=%v recs=%+v", err, recs)
	}
}

func TestGateway_SecretBrokerIsolationAndAuditScrubbing(t *testing.T) {
	mgr := newTestManager(t)
	installTestSkill(t, mgr, `
name: broker-skill
version: 1.0.0
image: alpine:3.20
permissions:
  network: none
  workspace: none
  secrets:
    - API_TOKEN
tools:
  - name: call_api
    command: ["echo", "ok"]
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
		invokeFn: func(ctx context.Context, skill *spec.SkillSpec, req runtime.InvokeRequest) (*runtime.InvokeResult, error) {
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

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "broker-skill__call_api"})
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

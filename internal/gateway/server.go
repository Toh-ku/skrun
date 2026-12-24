package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/secret"
	"github.com/tohku/skrun/internal/spec"
)

var _ Server = (*UnifiedServer)(nil)

// UnifiedServer implements the unified skrun MCP Gateway over both stdio and Streamable HTTP transports.
type UnifiedServer struct {
	store             SkillStore
	backend           runtime.RuntimeBackend
	auditLogger       audit.Logger
	secretStore       secret.Store
	workspaceDir      string
	workspaceExplicit bool
	callTimeout         time.Duration
	callTimeoutExplicit bool
	authToken           string
	version           string
	errOut            io.Writer
	getenv            func(string) (string, bool)

	errMu sync.Mutex
}

// NewUnifiedServer constructs a UnifiedServer validating required dependencies.
func NewUnifiedServer(cfg Config) (*UnifiedServer, error) {
	if cfg.Store == nil {
		return nil, errors.New("gateway skill store is required")
	}
	if cfg.Backend == nil {
		return nil, errors.New("gateway runtime backend is required")
	}

	callTimeout := cfg.CallTimeout
	callTimeoutExplicit := callTimeout > 0
	if callTimeout <= 0 {
		callTimeout = DefaultCallTimeout
	}
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = DefaultVersion
	}
	errOut := cfg.ErrOut
	if errOut == nil {
		errOut = os.Stderr
	}
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.LookupEnv
	}

	return &UnifiedServer{
		store:             cfg.Store,
		backend:           cfg.Backend,
		auditLogger:       cfg.Audit,
		secretStore:       cfg.Secrets,
		workspaceDir:      strings.TrimSpace(cfg.WorkspaceDir),
		workspaceExplicit:   cfg.WorkspaceExplicit,
		callTimeout:         callTimeout,
		callTimeoutExplicit: callTimeoutExplicit,
		authToken:           cfg.AuthToken,
		version:           version,
		errOut:            errOut,
		getenv:            getenv,
	}, nil
}

// ServeStdio runs the unified MCP gateway over process stdin/stdout.
// Diagnostic output is strictly routed to ErrOut (default os.Stderr) so stdout remains pure JSON-RPC.
func (g *UnifiedServer) ServeStdio(ctx context.Context) error {
	defer g.Close()
	return g.ServeTransport(ctx, &mcp.StdioTransport{}, audit.CallerMCPStdio)
}

// ServeTransport serves a single MCP transport session using the specified audit caller tag.
func (g *UnifiedServer) ServeTransport(ctx context.Context, transport mcp.Transport, caller string) error {
	if transport == nil {
		return errors.New("mcp transport is required")
	}
	if strings.TrimSpace(caller) == "" {
		caller = audit.CallerMCPStdio
	}
	srv := g.newMCPServer(caller)
	err := srv.Run(ctx, transport)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// HTTPHandler returns the Streamable HTTP handler protected by Origin and optional Bearer token checks.
func (g *UnifiedServer) HTTPHandler() http.Handler {
	srv := g.newMCPServer(audit.CallerMCPHTTP)
	streamable := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, nil)
	return wrapHTTPSecurity(streamable, g.authToken)
}

// ServeHTTP starts the Streamable HTTP MCP endpoint on addr (defaulting to 127.0.0.1:8765)
// and shuts down gracefully when ctx is cancelled.
func (g *UnifiedServer) ServeHTTP(ctx context.Context, addr string) error {
	defer g.Close()

	listenAddr := strings.TrimSpace(addr)
	if listenAddr == "" {
		listenAddr = DefaultHTTPAddr
	}
	if !isLoopbackAddr(listenAddr) && g.authToken == "" {
		g.logWarn("binding Streamable HTTP gateway to non-loopback address %q without --token; set --token to require Bearer authentication", listenAddr)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %q: %w", listenAddr, err)
	}
	return g.serveListener(ctx, ln)
}

func (g *UnifiedServer) serveListener(ctx context.Context, ln net.Listener) error {
	httpSrv := &http.Server{
		Handler:           g.HTTPHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		return <-errCh
	}
}

// Close releases gateway resources cleanly.
func (g *UnifiedServer) Close() error {
	return nil
}

func (g *UnifiedServer) newMCPServer(caller string) *mcp.Server {
	srv := mcp.NewServer(
		&mcp.Implementation{
			Name:    "skrun",
			Version: g.version,
		},
		&mcp.ServerOptions{
			Instructions: "skrun unified MCP gateway aggregating containerized Agent Skills. Read skill://<name>/SKILL.md before invoking tools for workflow guidance.",
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{},
				Resources: &mcp.ResourceCapabilities{},
				Prompts:   &mcp.PromptCapabilities{},
			},
			// Negotiate initialize-era MCP versions so clients advertising roots/list
			// can be queried consistently during tools/list and tools/call (ADR-0007).
			SupportedProtocolVersions: []string{
				"2025-11-25",
				"2025-06-18",
				"2025-03-26",
				"2024-11-05",
			},
		},
	)
	srv.AddReceivingMiddleware(g.dynamicDispatchMiddleware(caller))
	return srv
}

func (g *UnifiedServer) dynamicDispatchMiddleware(caller string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				return g.handleListTools(ctx, req)
			case "tools/call":
				return g.handleCallTool(ctx, caller, req)
			case "resources/list":
				return g.handleListResources(ctx)
			case "resources/read":
				return g.handleReadResource(ctx, req)
			case "prompts/list":
				return g.handleListPrompts(ctx)
			case "prompts/get":
				return g.handleGetPrompt(ctx, req)
			default:
				return next(ctx, method, req)
			}
		}
	}
}

func (g *UnifiedServer) handleListTools(ctx context.Context, _ mcp.Request) (*mcp.ListToolsResult, error) {
	installed, err := g.store.ListInstalled(ctx)
	if err != nil {
		return nil, fmt.Errorf("list installed skills: %w", err)
	}

	tools := make([]*mcp.Tool, 0, len(installed))
	for _, item := range installed {
		if item == nil || item.Package == nil || item.Package.Spec == nil {
			continue
		}
		s := item.Package.Spec
		tools = append(tools, &mcp.Tool{
			Name:        FormatExecToolName(s.Name),
			Description: formatExecToolDescription(s),
			InputSchema: BuildExecToolInputSchema(s),
		})
	}

	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return &mcp.ListToolsResult{Tools: tools}, nil
}

func (g *UnifiedServer) handleCallTool(ctx context.Context, caller string, req mcp.Request) (*mcp.CallToolResult, error) {
	params, ok := req.GetParams().(*mcp.CallToolParamsRaw)
	if !ok || params == nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing call tool parameters"}
	}

	skillName, toolName, ok := SplitToolName(params.Name)
	if !ok || toolName != execToolName {
		return nil, &jsonrpc.Error{
			Code:    jsonrpc.CodeInvalidParams,
			Message: fmt.Sprintf("invalid tool name %q: expected <skill>__%s", params.Name, execToolName),
		}
	}

	installed, err := g.store.GetInstalled(ctx, skillName)
	if err != nil {
		if errors.Is(err, registry.ErrSkillNotInstalled) {
			return nil, &jsonrpc.Error{
				Code:    jsonrpc.CodeInvalidParams,
				Message: fmt.Sprintf("skill %q is not installed", skillName),
			}
		}
		return nil, fmt.Errorf("load skill %q: %w", skillName, err)
	}

	skill := installed.Package.Spec
	start := time.Now()
	secrets, secErr := g.resolveSecretsForSkill(ctx, skill)
	if secErr != nil {
		errText := audit.SanitizeText(secErr.Error(), nil, audit.MaxErrorBytes)
		g.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     caller,
			SkillName:  skillName,
			ToolName:   execToolName,
			ArgsJSON:   audit.SanitizeArgsJSON(string(params.Arguments), nil),
			Status:     audit.StatusError,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   errText,
		})
		return toolErrorResult(errText), nil
	}
	secretVals := audit.SecretValues(secrets)

	entrypoint, execArgs, argsMap, decErr := decodeExecArguments(params.Arguments)
	if decErr != nil {
		rawArgs := audit.SanitizeArgsJSON(string(params.Arguments), secretVals)
		errText := audit.SanitizeText(decErr.Error(), secretVals, audit.MaxErrorBytes)
		g.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     caller,
			SkillName:  skillName,
			ToolName:   execToolName,
			ArgsJSON:   rawArgs,
			Status:     audit.StatusBlocked,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   errText,
		})
		return toolErrorResult(errText), nil
	}
	sanitizedArgs := audit.SanitizeArgs(argsMap, secretVals)

	workspaceDir := g.resolveWorkspace(ctx, req.GetSession())
	effectiveWS, wsErr := resolveSkillWorkspace(skill, workspaceDir)
	if wsErr != nil {
		errText := audit.SanitizeText(wsErr.Error(), secretVals, audit.MaxErrorBytes)
		g.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     caller,
			SkillName:  skillName,
			ToolName:   entrypoint,
			ArgsJSON:   sanitizedArgs,
			Status:     audit.StatusBlocked,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   errText,
		})
		return toolErrorResult(errText), nil
	}

	return g.invokeExecTool(ctx, caller, skill, entrypoint, execArgs, sanitizedArgs, effectiveWS, secrets, secretVals, start)
}

func (g *UnifiedServer) invokeExecTool(
	ctx context.Context,
	caller string,
	skill *spec.SkillSpec,
	entrypoint string,
	execArgs []string,
	sanitizedArgs string,
	workspaceDir string,
	secrets map[string]string,
	secretVals []string,
	start time.Time,
) (*mcp.CallToolResult, error) {
	res, err := g.backend.Exec(ctx, skill, runtime.ExecRequest{
		Entrypoint:   entrypoint,
		Args:         execArgs,
		WorkspaceDir: workspaceDir,
		Secrets:      secrets,
		Timeout:      g.effectiveCallTimeout(skill),
	})
	if err != nil {
		status := audit.StatusError
		if isBlockedError(err) {
			status = audit.StatusBlocked
		}
		errText := audit.SanitizeText(err.Error(), secretVals, audit.MaxErrorBytes)
		g.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     caller,
			SkillName:  skill.Name,
			ToolName:   entrypoint,
			ArgsJSON:   sanitizedArgs,
			Status:     status,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   errText,
		})
		return toolErrorResult(errText), nil
	}

	durationMS := res.Duration.Milliseconds()
	if durationMS == 0 {
		durationMS = time.Since(start).Milliseconds()
	}

	status := audit.StatusOK
	errMsg := ""
	if res.ExitCode != 0 {
		status = audit.StatusError
		errMsg = audit.SanitizeText(strings.TrimSpace(res.Stderr), secretVals, audit.MaxErrorBytes)
		if errMsg == "" {
			errMsg = fmt.Sprintf("entrypoint %q exited with status %d", entrypoint, res.ExitCode)
		}
	}
	g.recordAudit(ctx, audit.Record{
		Timestamp:  start.UTC(),
		Caller:     caller,
		SkillName:  skill.Name,
		ToolName:   entrypoint,
		ArgsJSON:   sanitizedArgs,
		Status:     status,
		ExitCode:   res.ExitCode,
		DurationMS: durationMS,
		ErrorMsg:   errMsg,
	})

	output := formatCommandOutput(res.Stdout, res.Stderr, res.ExitCode)
	return &mcp.CallToolResult{
		IsError: res.ExitCode != 0,
		Content: []mcp.Content{
			&mcp.TextContent{Text: output},
		},
	}, nil
}

func (g *UnifiedServer) handleListResources(ctx context.Context) (*mcp.ListResourcesResult, error) {
	installed, err := g.store.ListInstalled(ctx)
	if err != nil {
		return nil, fmt.Errorf("list installed skills: %w", err)
	}

	resources := make([]*mcp.Resource, 0, len(installed))
	for _, item := range installed {
		if item == nil || item.Package == nil || item.Package.Spec == nil {
			continue
		}
		s := item.Package.Spec
		desc := strings.TrimSpace(s.Description)
		if desc == "" {
			desc = fmt.Sprintf("Workflow guide (SKILL.md) for skill %q.", s.Name)
		}
		resources = append(resources, &mcp.Resource{
			URI:         SkillWorkflowURI(s.Name),
			Name:        s.Name + "/SKILL.md",
			Title:       s.Name + " Workflow",
			Description: desc,
			MIMEType:    "text/markdown",
		})
	}
	return &mcp.ListResourcesResult{Resources: resources}, nil
}

func (g *UnifiedServer) handleReadResource(ctx context.Context, req mcp.Request) (*mcp.ReadResourceResult, error) {
	params, ok := req.GetParams().(*mcp.ReadResourceParams)
	if !ok || params == nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing resource read parameters"}
	}

	skillName, ok := ParseSkillWorkflowURI(params.URI)
	if !ok {
		return nil, mcp.ResourceNotFoundError(params.URI)
	}

	installed, err := g.store.GetInstalled(ctx, skillName)
	if err != nil {
		if errors.Is(err, registry.ErrSkillNotInstalled) {
			return nil, mcp.ResourceNotFoundError(params.URI)
		}
		return nil, fmt.Errorf("load skill %q: %w", skillName, err)
	}

	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{
			{
				URI:      SkillWorkflowURI(skillName),
				MIMEType: "text/markdown",
				Text:     installed.Package.Workflow,
			},
		},
	}, nil
}

func (g *UnifiedServer) handleListPrompts(ctx context.Context) (*mcp.ListPromptsResult, error) {
	installed, err := g.store.ListInstalled(ctx)
	if err != nil {
		return nil, fmt.Errorf("list installed skills: %w", err)
	}

	prompts := make([]*mcp.Prompt, 0, len(installed))
	for _, item := range installed {
		if item == nil || item.Package == nil || item.Package.Spec == nil {
			continue
		}
		s := item.Package.Spec
		desc := strings.TrimSpace(s.Description)
		if desc == "" {
			desc = fmt.Sprintf("Load SKILL.md operating workflow for skill %q.", s.Name)
		}
		prompts = append(prompts, &mcp.Prompt{
			Name:        s.Name,
			Title:       s.Name + " Workflow",
			Description: desc,
		})
	}
	return &mcp.ListPromptsResult{Prompts: prompts}, nil
}

func (g *UnifiedServer) handleGetPrompt(ctx context.Context, req mcp.Request) (*mcp.GetPromptResult, error) {
	params, ok := req.GetParams().(*mcp.GetPromptParams)
	if !ok || params == nil || strings.TrimSpace(params.Name) == "" {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "prompt name is required"}
	}

	installed, err := g.store.GetInstalled(ctx, params.Name)
	if err != nil {
		if errors.Is(err, registry.ErrSkillNotInstalled) {
			return nil, &jsonrpc.Error{
				Code:    jsonrpc.CodeInvalidParams,
				Message: fmt.Sprintf("prompt %q not found (skill is not installed)", params.Name),
			}
		}
		return nil, fmt.Errorf("load skill %q: %w", params.Name, err)
	}

	return &mcp.GetPromptResult{
		Description: installed.Package.Spec.Description,
		Messages: []*mcp.PromptMessage{
			{
				Role: "user",
				Content: &mcp.TextContent{
					Text: installed.Package.Workflow,
				},
			},
		},
	}, nil
}

func (g *UnifiedServer) recordAudit(ctx context.Context, rec audit.Record) {
	if g.auditLogger == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := g.auditLogger.Log(writeCtx, rec); err != nil {
		g.logWarn("failed to persist audit record: %v", err)
	}
}

func (g *UnifiedServer) logWarn(format string, args ...any) {
	if g.errOut == nil {
		return
	}
	g.errMu.Lock()
	defer g.errMu.Unlock()
	fmt.Fprintf(g.errOut, "skrun gateway warning: "+format+"\n", args...)
}

func resolveSkillWorkspace(skill *spec.SkillSpec, workspaceDir string) (string, error) {
	if skill.Permissions.Workspace == "" || skill.Permissions.Workspace == spec.WorkspaceNone {
		return "", nil
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return "", fmt.Errorf("skill %q requires workspace access (%s), but no workspace directory is configured", skill.Name, skill.Permissions.Workspace)
	}
	return runtime.ValidateWorkspaceDir(workspaceDir)
}

func (g *UnifiedServer) resolveSecretsForSkill(ctx context.Context, skill *spec.SkillSpec) (map[string]string, error) {
	if len(skill.Permissions.Secrets) == 0 {
		return nil, nil
	}
	resolved, _, err := secret.ResolveSkillSecrets(ctx, g.secretStore, skill.Name, skill.Permissions.Secrets, g.getenv)
	if err != nil {
		return nil, fmt.Errorf("resolve secrets for skill %q: %w", skill.Name, err)
	}
	return resolved, nil
}

func formatExecToolDescription(skill *spec.SkillSpec) string {
	eps := strings.Join(skill.Entrypoints, ", ")
	d := strings.TrimSpace(skill.Description)
	if d != "" {
		return fmt.Sprintf("%s (allowed entrypoints: %s; read skill://%s/SKILL.md for usage)", d, eps, skill.Name)
	}
	return fmt.Sprintf("Execute a whitelisted entrypoint (%s) inside skill %q.", eps, skill.Name)
}

func formatCommandOutput(stdout, stderr string, exitCode int) string {
	switch {
	case stdout != "" && stderr == "":
		return stdout
	case stdout == "" && stderr != "":
		if exitCode != 0 {
			return fmt.Sprintf("exit code %d:\n%s", exitCode, stderr)
		}
		return stderr
	case stdout != "" && stderr != "":
		return stdout + "\n[stderr]\n" + stderr
	default:
		if exitCode != 0 {
			return fmt.Sprintf("tool exited with status %d", exitCode)
		}
		return ""
	}
}

func toolErrorResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: msg},
		},
	}
}

func extractTextSummary(content []mcp.Content) string {
	var parts []string
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok && strings.TrimSpace(tc.Text) != "" {
			parts = append(parts, strings.TrimSpace(tc.Text))
		}
	}
	return strings.Join(parts, "\n")
}

func (g *UnifiedServer) effectiveCallTimeout(skill *spec.SkillSpec) time.Duration {
	if skill != nil && skill.Permissions.TimeoutSec > 0 {
		skillTimeout := time.Duration(skill.Permissions.TimeoutSec) * time.Second
		if g.callTimeoutExplicit && g.callTimeout > 0 && g.callTimeout < skillTimeout {
			return g.callTimeout
		}
		return skillTimeout
	}
	return g.callTimeout
}

func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

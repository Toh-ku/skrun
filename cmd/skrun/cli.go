package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/gateway"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/runtime/egress"
	"github.com/tohku/skrun/internal/secret"
	"github.com/tohku/skrun/internal/spec"
	"github.com/tohku/skrun/internal/tui"
)

// cliBackend narrows runtime.DockerBackend so CLI commands remain cleanly testable.
type cliBackend interface {
	runtime.RuntimeBackend
	InspectEngine(ctx context.Context) (*runtime.EngineInfo, error)
}

// cliAuditLogger narrows audit.SQLiteLogger for CLI audit queries and doctor diagnostics.
type cliAuditLogger interface {
	audit.Logger
	Path() string
	Ping(ctx context.Context) error
	Count(ctx context.Context) (int64, error)
}

// cliSecretStore narrows secret.FileVault for CLI secret management and doctor diagnostics.
type cliSecretStore interface {
	secret.Store
	Path() string
	Stats(ctx context.Context) (secret.VaultStats, error)
}

type app struct {
	stdin           io.Reader
	stdout          io.Writer
	stderr          io.Writer
	newManager      func() (*registry.Manager, error)
	newBackend      func() (cliBackend, error)
	newServeBackend func(idleTTL time.Duration) (cliBackend, error)
	newAuditLogger  func() (cliAuditLogger, error)
	newSecretStore  func() (cliSecretStore, error)
	newConnectors   func() ([]registry.ClientConnector, error)
	newTapManager   func() (*registry.TapManager, error)
	newGateway      func(cfg gateway.Config) (gateway.Server, error)
	runTUI          func(ctx context.Context, cfg tui.Config) error
	isTTY           func() bool
	executablePath  func() (string, error)
	getwd           func() (string, error)
	getenv          func(string) (string, bool)
}

func (a *app) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printUsage()
		return 0
	}

	switch args[0] {
	case "version", "-v", "--version":
		fmt.Fprintf(a.stdout, "skrun %s\n", version)
		return 0
	case "help", "-h", "--help":
		a.printUsage()
		return 0
	case "doctor":
		return a.cmdDoctor(ctx, args[1:])
	case "install":
		return a.cmdInstall(ctx, args[1:])
	case "list", "ls":
		return a.cmdList(ctx, args[1:])
	case "run":
		return a.cmdRun(ctx, args[1:])
	case "remove", "rm", "uninstall":
		return a.cmdRemove(ctx, args[1:])
	case "serve":
		return a.cmdServe(ctx, args[1:])
	case "tap", "taps":
		return a.cmdTap(ctx, args[1:])
	case "client", "clients":
		return a.cmdClient(ctx, args[1:])
	case "secret", "secrets":
		return a.cmdSecret(ctx, args[1:])
	case "audit":
		return a.cmdAudit(ctx, args[1:])
	case "ui", "tui":
		return a.cmdUI(ctx, args[1:])
	default:
		fmt.Fprintf(a.stderr, "unknown command: %s\n\n", args[0])
		a.printUsage()
		return 1
	}
}

func (a *app) printUsage() {
	fmt.Fprint(a.stdout, `skrun — Containerized Agent Skill Runtime & Unified MCP Gateway

Usage:
  skrun <command> [arguments]

Commands:
  doctor     Check local container engine (Docker/Podman/OrbStack) and agent sync setup
  install    Install a skill, review permissions, and sync SKILL.md to ~/.agents/skills
  list       List locally installed skills
  run        Execute a skill tool inside a sandboxed container
  remove     Uninstall a skill and clean up its synced SKILL.md
  serve      Start the unified MCP gateway (stdio or Streamable HTTP)
  tap        Manage remote Git Tap skill indexes (add, list, update, remove, search)
  client     Connect or disconnect AI clients (Claude, Cursor, Codex, Gemini)
  secret     Manage encrypted secrets and per-skill secret grants
  audit      View local skill invocation audit logs
  ui         Open the interactive Bubble Tea management dashboard
  version    Print version information
`)
}

func (a *app) cmdDoctor(ctx context.Context, args []string) int {
	if len(args) > 0 && isHelpFlag(args[0]) {
		fmt.Fprintln(a.stdout, "Usage: skrun doctor")
		return 0
	}

	hasFailure := false
	fmt.Fprintln(a.stdout, "skrun environment diagnostics:")

	backend, err := a.newBackend()
	if err != nil {
		fmt.Fprintf(a.stdout, "  [FAIL] Container engine client: %v\n", err)
		hasFailure = true
	} else {
		defer backend.Close()
		if err := backend.HealthCheck(ctx); err != nil {
			fmt.Fprintf(a.stdout, "  [FAIL] Container engine: %v\n", err)
			hasFailure = true
		} else if info, ierr := backend.InspectEngine(ctx); ierr == nil && info != nil {
			fmt.Fprintf(a.stdout, "  [OK]   Container engine: %s (API %s, %s/%s)\n",
				info.ServerVersion, info.APIVersion, info.OSType, info.Architecture)
		} else {
			fmt.Fprintln(a.stdout, "  [OK]   Container engine: connected")
		}
	}

	mgr, err := a.newManager()
	if err != nil {
		fmt.Fprintf(a.stdout, "  [FAIL] State store: %v\n", err)
		hasFailure = true
	} else {
		installed, lerr := mgr.ListInstalled(ctx)
		if lerr != nil {
			fmt.Fprintf(a.stdout, "  [FAIL] State store (%s): %v\n", mgr.HomeDir(), lerr)
			hasFailure = true
		} else {
			fmt.Fprintf(a.stdout, "  [OK]   State store: %s (%d skill(s) installed)\n", mgr.HomeDir(), len(installed))
		}

		for _, st := range mgr.CheckClients() {
			if st.Exists {
				fmt.Fprintf(a.stdout, "  [OK]   Agent sync target (%s): %s\n", st.ID, st.SkillsDir)
			} else {
				fmt.Fprintf(a.stdout, "  [INFO] Agent sync target (%s): %s (will be created on first install)\n", st.ID, st.SkillsDir)
			}
		}
	}

	if a.newAuditLogger != nil {
		al, aerr := a.newAuditLogger()
		if aerr != nil {
			fmt.Fprintf(a.stdout, "  [FAIL] Audit log: %v\n", aerr)
			hasFailure = true
		} else {
			defer al.Close()
			if perr := al.Ping(ctx); perr != nil {
				fmt.Fprintf(a.stdout, "  [FAIL] Audit log (%s): %v\n", al.Path(), perr)
				hasFailure = true
			} else if count, cerr := al.Count(ctx); cerr != nil {
				fmt.Fprintf(a.stdout, "  [FAIL] Audit log (%s): %v\n", al.Path(), cerr)
				hasFailure = true
			} else {
				fmt.Fprintf(a.stdout, "  [OK]   Audit log: %s (%d record(s))\n", al.Path(), count)
			}
		}
	}

	if a.newSecretStore != nil {
		ss, serr := a.newSecretStore()
		if serr != nil {
			fmt.Fprintf(a.stdout, "  [FAIL] Secret vault: %v\n", serr)
			hasFailure = true
		} else {
			st, sterr := ss.Stats(ctx)
			if sterr != nil {
				fmt.Fprintf(a.stdout, "  [FAIL] Secret vault (%s): %v\n", ss.Path(), sterr)
				hasFailure = true
			} else if !st.Exists {
				fmt.Fprintf(a.stdout, "  [INFO] Secret vault: %s (not initialized; key=%s)\n", st.VaultPath, st.KeyMode)
			} else {
				fmt.Fprintf(a.stdout, "  [OK]   Secret vault: %s (%d global, %d skill-scoped, %d grant(s), key=%s)\n",
					st.VaultPath, st.GlobalSecrets, st.SkillOverrides, st.GrantBindings, st.KeyMode)
			}
		}
	}

	if a.newConnectors != nil {
		connectors, cerr := a.newConnectors()
		if cerr != nil {
			fmt.Fprintf(a.stdout, "  [FAIL] AI client connectors: %v\n", cerr)
			hasFailure = true
		} else {
			var connected []string
			for _, c := range connectors {
				st, serr := c.Status()
				if serr != nil || !st.Connected {
					continue
				}
				label := fmt.Sprintf("%s(%s)", st.ID, st.Transport)
				if st.Transport == "stdio" && filepath.IsAbs(st.Detail) {
					if _, statErr := os.Stat(st.Detail); statErr != nil {
						label += " [WARN: missing binary]"
					}
				}
				connected = append(connected, label)
			}
			if len(connected) == 0 {
				fmt.Fprintln(a.stdout, "  [INFO] Connected MCP clients: (none; run `skrun client connect <claude|cursor|codex|gemini>`)")
			} else {
				fmt.Fprintf(a.stdout, "  [OK]   Connected MCP clients: %s\n", strings.Join(connected, ", "))
			}
		}
	}

	if a.newTapManager != nil {
		tm, terr := a.newTapManager()
		if terr != nil {
			fmt.Fprintf(a.stdout, "  [FAIL] Remote Git taps: %v\n", terr)
			hasFailure = true
		} else {
			if gitVer, gerr := tm.CheckGit(ctx); gerr != nil {
				fmt.Fprintf(a.stdout, "  [INFO] Git client: unavailable (%v; required for `skrun tap add/update`)\n", gerr)
			} else {
				fmt.Fprintf(a.stdout, "  [OK]   Git client: %s\n", gitVer)
			}
			taps, lerr := tm.List(ctx)
			if lerr != nil {
				fmt.Fprintf(a.stdout, "  [FAIL] Remote taps: %v\n", lerr)
				hasFailure = true
			} else if len(taps) == 0 {
				fmt.Fprintln(a.stdout, "  [INFO] Remote taps: (none; run `skrun tap add <name> <git-url>`)")
			} else {
				totalSkills := 0
				for _, t := range taps {
					totalSkills += t.SkillCount
				}
				fmt.Fprintf(a.stdout, "  [OK]   Remote taps: %d configured (%d skill(s) cached)\n", len(taps), totalSkills)
			}
		}
	}

	if hasFailure {
		return 1
	}
	return 0
}

func (a *app) cmdInstall(ctx context.Context, args []string) int {
	var (
		yes    bool
		force  bool
		tapDir string
		target string
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			fmt.Fprint(a.stdout, `Usage:
  skrun install [-y|--yes] [-f|--force] [--tap <name-or-dir>] <path|tap/skill|name>

Options:
  -y, --yes                   Skip interactive permission confirmation
  -f, --force                 Overwrite an existing unmanaged SKILL.md in ~/.agents/skills
      --tap <name-or-dir>     Registered remote tap name or local directory (defaults to taps / ./examples)
`)
			return 0
		case arg == "-y" || arg == "--yes":
			yes = true
		case arg == "-f" || arg == "--force":
			force = true
		case arg == "--tap":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --tap requires a tap name or directory path")
				return 1
			}
			i++
			tapDir = args[i]
		case strings.HasPrefix(arg, "--tap="):
			tapDir = strings.TrimPrefix(arg, "--tap=")
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for install: %s\n", arg)
			return 1
		default:
			if target != "" {
				fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", arg)
				return 1
			}
			target = arg
		}
	}

	if target == "" {
		fmt.Fprintln(a.stderr, "error: skill path or name is required (e.g. skrun install ./examples/media-kit or skrun install official/media-kit)")
		return 1
	}

	pkg, err := a.resolveInstallPackage(ctx, target, tapDir)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: %v\n", err)
		return 1
	}

	mgr, err := a.newManager()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize skill manager: %v\n", err)
		return 1
	}

	a.printPermissionSummary(pkg, mgr.CheckClients())

	if !yes {
		fmt.Fprint(a.stdout, "Proceed with installation? [y/N]: ")
		reader := bufio.NewReader(a.stdin)
		line, rerr := reader.ReadString('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			fmt.Fprintf(a.stderr, "error: read confirmation: %v\n", rerr)
			return 1
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(a.stdout, "Installation cancelled.")
			return 1
		}
	}

	installed, err := mgr.Install(ctx, pkg, registry.InstallOptions{
		Force:  force,
		Source: pkg.Source,
	})
	if err != nil {
		fmt.Fprintf(a.stderr, "error: install skill %q: %v\n", pkg.Spec.Name, err)
		return 1
	}

	fmt.Fprintf(a.stdout, "Installed skill %q (v%s) to %s\n",
		installed.Package.Spec.Name, installed.Package.Spec.Version, installed.InstallDir)
	for _, st := range installed.Meta.SyncedTargets {
		fmt.Fprintf(a.stdout, "Synced %s (%s) -> %s\n", registry.WorkflowFilename, st.Client, st.Path)
	}
	return 0
}

func (a *app) printPermissionSummary(pkg *registry.SkillPackage, clients []registry.ClientStatus) {
	s := pkg.Spec
	fmt.Fprintf(a.stdout, "Skill:       %s", s.Name)
	if s.Version != "" {
		fmt.Fprintf(a.stdout, " (v%s)", s.Version)
	}
	fmt.Fprintln(a.stdout)
	if s.Description != "" {
		fmt.Fprintf(a.stdout, "Description: %s\n", s.Description)
	}
	fmt.Fprintf(a.stdout, "Image:       %s\n", s.Image)
	if s.Digest != "" {
		fmt.Fprintf(a.stdout, "Digest:      %s\n", s.Digest)
	}
	fmt.Fprintf(a.stdout, "Mode:        %s\n", s.Mode)
	if len(s.Command) > 0 {
		fmt.Fprintf(a.stdout, "Command:     %s\n", strings.Join(s.Command, " "))
	}
	fmt.Fprintln(a.stdout, "Permissions:")
	if s.Permissions.Network == spec.NetworkAllowlist {
		fmt.Fprintf(a.stdout, "  Network:   %s (%s)\n", s.Permissions.Network, strings.Join(s.Permissions.AllowedDomains, ", "))
	} else {
		fmt.Fprintf(a.stdout, "  Network:   %s\n", s.Permissions.Network)
	}
	fmt.Fprintf(a.stdout, "  Workspace: %s\n", s.Permissions.Workspace)
	fmt.Fprintf(a.stdout, "  Resources: %d MB RAM, %.2g CPUs\n", s.Permissions.MemoryMB, s.Permissions.CPUs)
	if len(s.Permissions.Secrets) == 0 {
		fmt.Fprintln(a.stdout, "  Secrets:   (none)")
	} else {
		fmt.Fprintf(a.stdout, "  Secrets:   %s\n", strings.Join(s.Permissions.Secrets, ", "))
	}

	if len(s.Tools) > 0 {
		fmt.Fprintln(a.stdout, "Tools:")
		for _, t := range s.Tools {
			if t.Description != "" {
				fmt.Fprintf(a.stdout, "  - %s: %s\n", t.Name, t.Description)
			} else {
				fmt.Fprintf(a.stdout, "  - %s\n", t.Name)
			}
		}
	}

	if len(clients) > 0 {
		fmt.Fprintln(a.stdout, "Workflow sync targets:")
		for _, c := range clients {
			fmt.Fprintf(a.stdout, "  - %s: %s\n", c.ID, filepath.Join(c.SkillsDir, s.Name, registry.WorkflowFilename))
		}
	}
	fmt.Fprintln(a.stdout)
}

func (a *app) cmdList(ctx context.Context, args []string) int {
	if len(args) > 0 && isHelpFlag(args[0]) {
		fmt.Fprintln(a.stdout, "Usage: skrun list")
		return 0
	}

	mgr, err := a.newManager()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize skill manager: %v\n", err)
		return 1
	}

	installed, err := mgr.ListInstalled(ctx)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: list installed skills: %v\n", err)
		return 1
	}
	if len(installed) == 0 {
		fmt.Fprintln(a.stdout, "No skills installed. Try: skrun install ./examples/media-kit")
		return 0
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tVERSION\tMODE\tNETWORK\tWORKSPACE\tTOOLS")
	for _, item := range installed {
		s := item.Package.Spec
		ver := s.Version
		if ver == "" {
			ver = "-"
		}
		toolsCol := strconv.Itoa(len(s.Tools))
		if s.Mode == spec.ModeMCPStdio && len(s.Tools) == 0 {
			toolsCol = "dynamic"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			s.Name, ver, s.Mode, s.Permissions.Network, s.Permissions.Workspace, toolsCol)
	}
	_ = tw.Flush()
	return 0
}

func (a *app) cmdRemove(ctx context.Context, args []string) int {
	if len(args) == 0 || isHelpFlag(args[0]) {
		fmt.Fprintln(a.stdout, "Usage: skrun remove <skill-name>")
		if len(args) == 0 {
			return 1
		}
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", args[1])
		return 1
	}

	mgr, err := a.newManager()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize skill manager: %v\n", err)
		return 1
	}

	name := args[0]
	if err := mgr.Uninstall(ctx, name); err != nil {
		fmt.Fprintf(a.stderr, "error: remove skill %q: %v\n", name, err)
		return 1
	}
	fmt.Fprintf(a.stdout, "Removed skill %q and cleaned up synced %s.\n", name, registry.WorkflowFilename)
	return 0
}

func (a *app) cmdRun(ctx context.Context, args []string) int {
	var (
		workspaceDir string
		timeout      time.Duration
		skillName    string
		toolName     string
		toolRawArgs  []string
	)

	// Parse run-level flags before <skill> <tool>, preserving all flags after <tool>
	// for the tool itself.
	i := 0
	for i < len(args) {
		arg := args[i]
		if skillName == "" && isHelpFlag(arg) {
			a.printRunUsage()
			return 0
		}
		if skillName == "" && strings.HasPrefix(arg, "-") {
			next, err := parseRunGlobalFlag(args, i, &workspaceDir, &timeout)
			if err != nil {
				fmt.Fprintf(a.stderr, "error: %v\n", err)
				return 1
			}
			i = next
			continue
		}
		if skillName == "" {
			skillName = arg
			i++
			continue
		}
		if toolName == "" {
			if isHelpFlag(arg) {
				break
			}
			toolName = arg
			i++
			toolRawArgs = args[i:]
			break
		}
	}

	if skillName == "" {
		a.printRunUsage()
		return 1
	}

	mgr, err := a.newManager()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize skill manager: %v\n", err)
		return 1
	}

	installed, err := mgr.GetInstalled(ctx, skillName)
	if err != nil {
		if errors.Is(err, registry.ErrSkillNotInstalled) {
			fmt.Fprintf(a.stderr, "error: skill %q is not installed (run `skrun install <path-or-name>` first)\n", skillName)
			return 1
		}
		fmt.Fprintf(a.stderr, "error: load skill %q: %v\n", skillName, err)
		return 1
	}

	skillSpec := installed.Package.Spec
	if skillSpec.Mode == spec.ModeMCPStdio {
		msg := fmt.Sprintf("skill %q uses mode %q; its tools are discovered dynamically over MCP.\nStart the unified gateway with `skrun serve` or connect your AI client via `skrun client connect <claude|cursor|codex|gemini>`.\n",
			skillSpec.Name, spec.ModeMCPStdio)
		if toolName != "" {
			fmt.Fprintf(a.stderr, "error: cannot invoke %s/%s directly via `skrun run`: %s", skillSpec.Name, toolName, msg)
			return 1
		}
		fmt.Fprint(a.stdout, msg)
		return 0
	}
	if toolName == "" {
		a.printSkillToolsHelp(skillSpec)
		return 0
	}

	toolSpec, ok := skillSpec.FindTool(toolName)
	if !ok {
		fmt.Fprintf(a.stderr, "error: tool %q not found in skill %q\n\n", toolName, skillName)
		a.printSkillToolsHelp(skillSpec)
		return 1
	}

	if len(toolRawArgs) == 1 && isHelpFlag(toolRawArgs[0]) {
		a.printToolHelp(skillName, toolSpec)
		return 0
	}

	start := time.Now()
	cliStringArgs, err := parseDynamicToolArgs(toolSpec, toolRawArgs, &workspaceDir, &timeout)
	if err != nil {
		a.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     audit.CallerCLI,
			SkillName:  skillName,
			ToolName:   toolName,
			ArgsJSON:   "{}",
			Status:     audit.StatusBlocked,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   err.Error(),
		})
		fmt.Fprintf(a.stderr, "error: %v\n\n", err)
		a.printToolHelp(skillName, toolSpec)
		return 1
	}

	typedArgs, err := toolSpec.CoerceCLIArgs(cliStringArgs)
	if err != nil {
		rawMap := make(map[string]any, len(cliStringArgs))
		for k, v := range cliStringArgs {
			rawMap[k] = v
		}
		a.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     audit.CallerCLI,
			SkillName:  skillName,
			ToolName:   toolName,
			ArgsJSON:   audit.SanitizeArgs(rawMap, nil),
			Status:     audit.StatusBlocked,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   err.Error(),
		})
		fmt.Fprintf(a.stderr, "error: %v\n", err)
		return 1
	}

	if workspaceDir == "" && skillSpec.Permissions.Workspace != spec.WorkspaceNone {
		wd, werr := a.getwd()
		if werr != nil {
			a.recordAudit(ctx, audit.Record{
				Timestamp:  start.UTC(),
				Caller:     audit.CallerCLI,
				SkillName:  skillName,
				ToolName:   toolName,
				ArgsJSON:   audit.SanitizeArgs(typedArgs, nil),
				Status:     audit.StatusBlocked,
				ExitCode:   1,
				DurationMS: time.Since(start).Milliseconds(),
				ErrorMsg:   werr.Error(),
			})
			fmt.Fprintf(a.stderr, "error: determine current working directory: %v\n", werr)
			return 1
		}
		workspaceDir = wd
	}

	// Strictly resolve only secrets explicitly declared in skill.Permissions.Secrets,
	// preferring encrypted Secret Broker grants and falling back to host env vars.
	var secretStore secret.Store
	if a.newSecretStore != nil && len(skillSpec.Permissions.Secrets) > 0 {
		ss, serr := a.newSecretStore()
		if serr != nil {
			fmt.Fprintf(a.stderr, "error: initialize secret vault: %v\n", serr)
			return 1
		}
		secretStore = ss
	}
	secrets, _, serr := secret.ResolveSkillSecrets(ctx, secretStore, skillName, skillSpec.Permissions.Secrets, a.getenv)
	if serr != nil {
		a.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     audit.CallerCLI,
			SkillName:  skillName,
			ToolName:   toolName,
			ArgsJSON:   audit.SanitizeArgs(typedArgs, nil),
			Status:     audit.StatusError,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   serr.Error(),
		})
		fmt.Fprintf(a.stderr, "error: resolve secrets for %q: %v\n", skillName, serr)
		return 1
	}
	secretVals := audit.SecretValues(secrets)
	sanitizedArgs := audit.SanitizeArgs(typedArgs, secretVals)

	backend, err := a.newBackend()
	if err != nil {
		a.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     audit.CallerCLI,
			SkillName:  skillName,
			ToolName:   toolName,
			ArgsJSON:   sanitizedArgs,
			Status:     audit.StatusError,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   audit.SanitizeText(err.Error(), secretVals, audit.MaxErrorBytes),
		})
		fmt.Fprintf(a.stderr, "error: initialize container runtime: %v\n", err)
		return 1
	}
	defer backend.Close()

	res, err := backend.Invoke(ctx, skillSpec, runtime.InvokeRequest{
		ToolName:     toolName,
		Args:         typedArgs,
		WorkspaceDir: workspaceDir,
		Secrets:      secrets,
		Timeout:      timeout,
	})
	if err != nil {
		status := audit.StatusError
		if isBlockedInvocationError(err) {
			status = audit.StatusBlocked
		}
		a.recordAudit(ctx, audit.Record{
			Timestamp:  start.UTC(),
			Caller:     audit.CallerCLI,
			SkillName:  skillName,
			ToolName:   toolName,
			ArgsJSON:   sanitizedArgs,
			Status:     status,
			ExitCode:   1,
			DurationMS: time.Since(start).Milliseconds(),
			ErrorMsg:   audit.SanitizeText(err.Error(), secretVals, audit.MaxErrorBytes),
		})
		fmt.Fprintf(a.stderr, "error: execute %s/%s: %v\n", skillName, toolName, err)
		return 1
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
	}
	a.recordAudit(ctx, audit.Record{
		Timestamp:  start.UTC(),
		Caller:     audit.CallerCLI,
		SkillName:  skillName,
		ToolName:   toolName,
		ArgsJSON:   sanitizedArgs,
		Status:     status,
		ExitCode:   res.ExitCode,
		DurationMS: durationMS,
		ErrorMsg:   errMsg,
	})

	if res.Stdout != "" {
		_, _ = io.WriteString(a.stdout, res.Stdout)
	}
	if res.Stderr != "" {
		_, _ = io.WriteString(a.stderr, res.Stderr)
	}
	return res.ExitCode
}

func (a *app) cmdServe(ctx context.Context, args []string) int {
	var (
		transport         = "stdio"
		addr              string
		addrExplicit      bool
		workspaceDir      string
		workspaceExplicit bool
		idleTTL           = gateway.DefaultIdleTTL
		callTimeout       = gateway.DefaultCallTimeout
		authToken         string
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			a.printServeUsage()
			return 0
		case arg == "-t" || arg == "--transport":
			if i+1 >= len(args) {
				fmt.Fprintf(a.stderr, "error: %s requires a value (stdio or http)\n", arg)
				return 1
			}
			i++
			transport = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(arg, "--transport="):
			transport = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--transport=")))
		case arg == "--addr":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --addr requires a listen address (e.g. 127.0.0.1:8765)")
				return 1
			}
			i++
			addr = strings.TrimSpace(args[i])
			addrExplicit = true
		case strings.HasPrefix(arg, "--addr="):
			addr = strings.TrimSpace(strings.TrimPrefix(arg, "--addr="))
			addrExplicit = true
		case arg == "-w" || arg == "--workspace":
			if i+1 >= len(args) {
				fmt.Fprintf(a.stderr, "error: %s requires a directory path\n", arg)
				return 1
			}
			i++
			workspaceDir = strings.TrimSpace(args[i])
			workspaceExplicit = true
		case strings.HasPrefix(arg, "--workspace="):
			workspaceDir = strings.TrimSpace(strings.TrimPrefix(arg, "--workspace="))
			workspaceExplicit = true
		case arg == "--idle-ttl":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --idle-ttl requires a positive duration (e.g. 5m)")
				return 1
			}
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil || d <= 0 {
				fmt.Fprintf(a.stderr, "error: invalid --idle-ttl %q: expected positive duration (e.g. 5m)\n", args[i])
				return 1
			}
			idleTTL = d
		case strings.HasPrefix(arg, "--idle-ttl="):
			raw := strings.TrimPrefix(arg, "--idle-ttl=")
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				fmt.Fprintf(a.stderr, "error: invalid --idle-ttl %q: expected positive duration (e.g. 5m)\n", raw)
				return 1
			}
			idleTTL = d
		case arg == "--timeout":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --timeout requires a positive duration (e.g. 2m)")
				return 1
			}
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil || d <= 0 {
				fmt.Fprintf(a.stderr, "error: invalid --timeout %q: expected positive duration (e.g. 2m)\n", args[i])
				return 1
			}
			callTimeout = d
		case strings.HasPrefix(arg, "--timeout="):
			raw := strings.TrimPrefix(arg, "--timeout=")
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				fmt.Fprintf(a.stderr, "error: invalid --timeout %q: expected positive duration (e.g. 2m)\n", raw)
				return 1
			}
			callTimeout = d
		case arg == "--token":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --token requires a value")
				return 1
			}
			i++
			authToken = args[i]
		case strings.HasPrefix(arg, "--token="):
			authToken = strings.TrimPrefix(arg, "--token=")
		default:
			fmt.Fprintf(a.stderr, "error: unknown flag or argument for serve: %s\n", arg)
			return 1
		}
	}

	switch transport {
	case "stdio", "http":
	default:
		fmt.Fprintf(a.stderr, "error: unsupported --transport %q (expected stdio or http)\n", transport)
		return 1
	}
	if transport == "stdio" && addrExplicit {
		fmt.Fprintln(a.stderr, "error: --addr is only valid when --transport is http")
		return 1
	}
	if transport == "http" && addr == "" {
		addr = gateway.DefaultHTTPAddr
	}
	if transport == "http" && authToken == "" && a.getenv != nil {
		if envTok, ok := a.getenv("SKRUN_GATEWAY_TOKEN"); ok && strings.TrimSpace(envTok) != "" {
			authToken = envTok
		}
	}

	if workspaceExplicit {
		validatedWS, err := runtime.ValidateWorkspaceDir(workspaceDir)
		if err != nil {
			fmt.Fprintf(a.stderr, "error: invalid --workspace: %v\n", err)
			return 1
		}
		workspaceDir = validatedWS
	} else if a.getwd != nil {
		if wd, err := a.getwd(); err == nil {
			workspaceDir = wd
		}
	}

	mgr, err := a.newManager()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize skill manager: %v\n", err)
		return 1
	}

	var backend cliBackend
	if a.newServeBackend != nil {
		backend, err = a.newServeBackend(idleTTL)
	} else {
		backend, err = a.newBackend()
	}
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize container runtime: %v\n", err)
		return 1
	}
	defer backend.Close()

	// Fail-open audit logging per ADR-0009: never block gateway startup or pollute stdio stdout.
	var auditLogger audit.Logger
	if a.newAuditLogger != nil {
		al, aerr := a.newAuditLogger()
		if aerr != nil {
			fmt.Fprintf(a.stderr, "warning: failed to open audit log (continuing without persistence): %v\n", aerr)
		} else {
			defer al.Close()
			auditLogger = al
		}
	}

	var secretStore secret.Store
	if a.newSecretStore != nil {
		ss, serr := a.newSecretStore()
		if serr != nil {
			fmt.Fprintf(a.stderr, "warning: failed to open secret vault (continuing with env fallback): %v\n", serr)
		} else {
			secretStore = ss
		}
	}

	gwFactory := a.newGateway
	if gwFactory == nil {
		gwFactory = func(cfg gateway.Config) (gateway.Server, error) {
			return gateway.NewUnifiedServer(cfg)
		}
	}

	srv, err := gwFactory(gateway.Config{
		Store:             mgr,
		Backend:           backend,
		Audit:             auditLogger,
		Secrets:           secretStore,
		WorkspaceDir:      workspaceDir,
		WorkspaceExplicit: workspaceExplicit,
		IdleTTL:           idleTTL,
		CallTimeout:       callTimeout,
		AuthToken:         authToken,
		Version:           version,
		ErrOut:            a.stderr,
		Getenv:            a.getenv,
	})
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize MCP gateway: %v\n", err)
		return 1
	}

	if transport == "http" {
		if authToken != "" {
			fmt.Fprintf(a.stderr, "skrun MCP gateway (Streamable HTTP, Bearer auth enabled) listening on http://%s\n", addr)
		} else {
			fmt.Fprintf(a.stderr, "skrun MCP gateway (Streamable HTTP) listening on http://%s\n", addr)
		}
		if err := srv.ServeHTTP(ctx, addr); err != nil {
			fmt.Fprintf(a.stderr, "error: serve MCP over HTTP: %v\n", err)
			return 1
		}
		return 0
	}

	if err := srv.ServeStdio(ctx); err != nil {
		fmt.Fprintf(a.stderr, "error: serve MCP over stdio: %v\n", err)
		return 1
	}
	return 0
}

func (a *app) printServeUsage() {
	fmt.Fprint(a.stdout, `Usage:
  skrun serve [options]

Options:
  -t, --transport <stdio|http>  MCP transport protocol (default: stdio)
      --addr <host:port>        Listen address for Streamable HTTP (default: 127.0.0.1:8765)
  -w, --workspace <dir>         Explicit host workspace root boundary (default: current dir; adapts to MCP roots)
      --idle-ttl <duration>     Warm-pool container idle expiration (default: 5m)
      --timeout <duration>      Maximum per-tool invocation duration (default: 5m)
      --token <secret>          Optional Bearer token for Streamable HTTP (or set SKRUN_GATEWAY_TOKEN)

Examples:
  skrun serve
  skrun serve --workspace /path/to/project
  skrun serve --transport http --addr 127.0.0.1:8765 --token my-local-token
`)
}

func (a *app) resolveInstallPackage(ctx context.Context, target, tapRef string) (*registry.SkillPackage, error) {
	// 1. Direct local path (explicit relative/absolute path or existing skill directory on disk).
	isExplicitLocalPath := strings.HasPrefix(target, ".") || filepath.IsAbs(target) || strings.Contains(target, `\`)
	if isExplicitLocalPath {
		return registry.LoadPackageFromDir(target)
	}
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		if _, merr := os.Stat(filepath.Join(target, registry.ManifestFilename)); merr == nil {
			return registry.LoadPackageFromDir(target)
		}
	}

	// 2. Registered remote Git Taps (`<tap>/<skill>`, `--tap <tap-name>`, or unambiguous bare name).
	if a.newTapManager != nil {
		tm, terr := a.newTapManager()
		if terr == nil {
			pkg, _, rerr := tm.ResolveSkill(ctx, target, tapRef)
			if rerr == nil {
				return pkg, nil
			}
			if errors.Is(rerr, registry.ErrAmbiguousSkill) || errors.Is(rerr, registry.ErrTapNotFound) {
				return nil, rerr
			}
			if !errors.Is(rerr, registry.ErrSkillNotFoundInTaps) {
				// If user explicitly targeted a registered tap via --tap <name>, surface that error directly.
				if tapRef != "" && tm.HasTap(tapRef) {
					return nil, rerr
				}
			}
		}
	}

	// 3. Local tap directory fallback (`--tap <dir>` or `./examples` if present).
	localDir := tapRef
	if localDir == "" {
		if wd, err := a.getwd(); err == nil {
			candidate := filepath.Join(wd, "examples")
			if info, serr := os.Stat(candidate); serr == nil && info.IsDir() {
				localDir = candidate
			}
		}
	}
	return registry.NewLocalTapRegistry(localDir).Fetch(ctx, target)
}

func (a *app) cmdTap(ctx context.Context, args []string) int {
	if len(args) == 0 || isHelpFlag(args[0]) {
		a.printTapUsage()
		return 0
	}
	if a.newTapManager == nil {
		fmt.Fprintln(a.stderr, "error: remote tap manager is not configured")
		return 1
	}

	tm, err := a.newTapManager()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize tap manager: %v\n", err)
		return 1
	}

	switch args[0] {
	case "add":
		return a.cmdTapAdd(ctx, tm, args[1:])
	case "list", "ls":
		return a.cmdTapList(ctx, tm, args[1:])
	case "update", "sync":
		return a.cmdTapUpdate(ctx, tm, args[1:])
	case "remove", "rm", "delete":
		return a.cmdTapRemove(ctx, tm, args[1:])
	case "search":
		return a.cmdTapSearch(ctx, tm, args[1:])
	default:
		fmt.Fprintf(a.stderr, "error: unknown tap subcommand %q\n\n", args[0])
		a.printTapUsage()
		return 1
	}
}

func (a *app) cmdTapAdd(ctx context.Context, tm *registry.TapManager, args []string) int {
	var (
		branch     string
		positional []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun tap add <name> <git-url> [--branch <branch>]")
			return 0
		case arg == "-b" || arg == "--branch":
			if i+1 >= len(args) {
				fmt.Fprintf(a.stderr, "error: %s requires a branch name\n", arg)
				return 1
			}
			i++
			branch = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--branch="):
			branch = strings.TrimSpace(strings.TrimPrefix(arg, "--branch="))
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for tap add: %s\n", arg)
			return 1
		default:
			positional = append(positional, arg)
		}
	}

	if len(positional) != 2 {
		fmt.Fprintln(a.stderr, "error: expected `<name> <git-url>` (e.g. skrun tap add official https://github.com/Toh-ku/skrun-skills.git)")
		return 1
	}

	info, err := tm.Add(ctx, positional[0], positional[1], branch)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: add tap %q: %v\n", positional[0], err)
		return 1
	}

	branchLabel := info.Branch
	if branchLabel == "" {
		branchLabel = "default"
	}
	fmt.Fprintf(a.stdout, "Added tap %q (%s, branch=%s, commit=%s, %d skill(s) available)\n",
		info.Name, info.URL, branchLabel, info.Commit, info.SkillCount)
	return 0
}

func (a *app) cmdTapList(ctx context.Context, tm *registry.TapManager, args []string) int {
	var jsonOut bool
	for _, arg := range args {
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun tap list [--json]")
			return 0
		case arg == "--json":
			jsonOut = true
		default:
			fmt.Fprintf(a.stderr, "error: unknown flag for tap list: %s\n", arg)
			return 1
		}
	}

	taps, err := tm.List(ctx)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: list taps: %v\n", err)
		return 1
	}

	if jsonOut {
		if taps == nil {
			taps = []registry.TapInfo{}
		}
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(taps); err != nil {
			fmt.Fprintf(a.stderr, "error: encode taps json: %v\n", err)
			return 1
		}
		return 0
	}

	if len(taps) == 0 {
		fmt.Fprintln(a.stdout, "No remote taps configured. Try: skrun tap add official https://github.com/Toh-ku/skrun-skills.git")
		return 0
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tBRANCH\tCOMMIT\tSKILLS\tUPDATED\tURL")
	for _, t := range taps {
		br := t.Branch
		if br == "" {
			br = "-"
		}
		cm := t.Commit
		if cm == "" {
			cm = "-"
		}
		ts := "-"
		if !t.UpdatedAt.IsZero() {
			ts = t.UpdatedAt.UTC().Format("2006-01-02 15:04:05Z")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", t.Name, br, cm, t.SkillCount, ts, t.URL)
	}
	_ = tw.Flush()
	return 0
}

func (a *app) cmdTapUpdate(ctx context.Context, tm *registry.TapManager, args []string) int {
	var targetName string
	for _, arg := range args {
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun tap update [name]")
			return 0
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for tap update: %s\n", arg)
			return 1
		default:
			if targetName != "" {
				fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", arg)
				return 1
			}
			targetName = arg
		}
	}

	results, err := tm.Update(ctx, targetName)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: update tap: %v\n", err)
		return 1
	}
	if len(results) == 0 {
		fmt.Fprintln(a.stdout, "No remote taps configured.")
		return 0
	}

	for _, r := range results {
		if r.Changed {
			fmt.Fprintf(a.stdout, "Updated tap %q: %s -> %s (%d skill(s))\n", r.Name, r.OldCommit, r.NewCommit, r.SkillCount)
		} else {
			fmt.Fprintf(a.stdout, "Tap %q is already up to date at %s (%d skill(s))\n", r.Name, r.NewCommit, r.SkillCount)
		}
	}
	return 0
}

func (a *app) cmdTapRemove(ctx context.Context, tm *registry.TapManager, args []string) int {
	if len(args) == 0 || isHelpFlag(args[0]) {
		fmt.Fprintln(a.stdout, "Usage: skrun tap remove <name>")
		if len(args) == 0 {
			return 1
		}
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", args[1])
		return 1
	}

	if err := tm.Remove(ctx, args[0]); err != nil {
		fmt.Fprintf(a.stderr, "error: remove tap %q: %v\n", args[0], err)
		return 1
	}
	fmt.Fprintf(a.stdout, "Removed tap %q and cleaned up its local cache.\n", args[0])
	return 0
}

func (a *app) cmdTapSearch(ctx context.Context, tm *registry.TapManager, args []string) int {
	var (
		keyword string
		jsonOut bool
	)
	for _, arg := range args {
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun tap search [keyword] [--json]")
			return 0
		case arg == "--json":
			jsonOut = true
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for tap search: %s\n", arg)
			return 1
		default:
			if keyword != "" {
				keyword += " " + arg
			} else {
				keyword = arg
			}
		}
	}

	entries, err := tm.Search(ctx, keyword)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: search taps: %v\n", err)
		return 1
	}

	if jsonOut {
		if entries == nil {
			entries = []registry.TapSkillEntry{}
		}
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(entries); err != nil {
			fmt.Fprintf(a.stderr, "error: encode tap search json: %v\n", err)
			return 1
		}
		return 0
	}

	if len(entries) == 0 {
		if keyword == "" {
			fmt.Fprintln(a.stdout, "No skills found in configured taps. Add one with: skrun tap add <name> <git-url>")
		} else {
			fmt.Fprintf(a.stdout, "No skills matching %q found in configured taps.\n", keyword)
		}
		return 0
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "TAP/SKILL\tVERSION\tMODE\tNETWORK\tDESCRIPTION")
	for _, e := range entries {
		ver := e.Version
		if ver == "" {
			ver = "-"
		}
		fmt.Fprintf(tw, "%s/%s\t%s\t%s\t%s\t%s\n",
			e.Tap, e.Name, ver, e.Mode, e.Network, summarizeTableCell(e.Description, 60))
	}
	_ = tw.Flush()
	return 0
}

func (a *app) printTapUsage() {
	fmt.Fprint(a.stdout, `Usage:
  skrun tap <subcommand> [arguments]

Subcommands:
  add <name> <git-url> [--branch <branch>]   Clone and register a remote Git Tap index
  list [--json]                              List registered remote Git Taps
  update [name]                              Fetch latest commits for one or all taps
  remove <name>                              Remove a tap and its local cache
  search [keyword] [--json]                  Search available skills across cached taps

Examples:
  skrun tap add official https://github.com/Toh-ku/skrun-skills.git
  skrun tap search video
  skrun install official/media-kit
  skrun tap update
`)
}

func (a *app) cmdClient(ctx context.Context, args []string) int {
	if len(args) == 0 || isHelpFlag(args[0]) {
		a.printClientUsage()
		return 0
	}
	if a.newConnectors == nil {
		fmt.Fprintln(a.stderr, "error: client connectors are not configured")
		return 1
	}

	connectors, err := a.newConnectors()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize client connectors: %v\n", err)
		return 1
	}

	switch args[0] {
	case "list", "ls", "status":
		return a.cmdClientList(ctx, connectors, args[1:])
	case "connect":
		return a.cmdClientConnect(ctx, connectors, args[1:])
	case "disconnect":
		return a.cmdClientDisconnect(ctx, connectors, args[1:])
	default:
		fmt.Fprintf(a.stderr, "error: unknown client subcommand %q\n\n", args[0])
		a.printClientUsage()
		return 1
	}
}

type clientListEntry struct {
	registry.ConnectorStatus
	SkillsSyncEnabled bool `json:"skills_sync_enabled"`
}

func (a *app) cmdClientList(ctx context.Context, connectors []registry.ClientConnector, args []string) int {
	var jsonOut bool
	for _, arg := range args {
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun client list [--json]")
			return 0
		case arg == "--json":
			jsonOut = true
		default:
			fmt.Fprintf(a.stderr, "error: unknown flag for client list: %s\n", arg)
			return 1
		}
	}

	var mgr *registry.Manager
	if a.newManager != nil {
		if m, err := a.newManager(); err == nil {
			mgr = m
		}
	}

	entries := make([]clientListEntry, 0, len(connectors))
	for _, c := range connectors {
		st, err := c.Status()
		if err != nil {
			fmt.Fprintf(a.stderr, "error: inspect client %q: %v\n", c.ID(), err)
			return 1
		}
		syncEnabled := mgr != nil && mgr.IsClientSyncEnabled(c.ID())
		entries = append(entries, clientListEntry{
			ConnectorStatus:   st,
			SkillsSyncEnabled: syncEnabled,
		})
	}

	if jsonOut {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(entries); err != nil {
			fmt.Fprintf(a.stderr, "error: encode client list json: %v\n", err)
			return 1
		}
		return 0
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "CLIENT\tDETECTED\tCONNECTED\tTRANSPORT\tSKILLS_SYNC\tCONFIG_PATH")
	for _, e := range entries {
		detected := "no"
		if e.Detected {
			detected = "yes"
		}
		connected := "no"
		if e.Connected {
			connected = "yes"
		}
		transport := "-"
		if e.Transport != "" {
			transport = e.Transport
		}
		syncCol := "shared"
		if e.SkillsSyncEnabled {
			syncCol = "enabled"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			e.ID, detected, connected, transport, syncCol, e.ConfigPath)
	}
	_ = tw.Flush()
	return 0
}

func (a *app) cmdClientConnect(ctx context.Context, connectors []registry.ClientConnector, args []string) int {
	var (
		clientName string
		transport  = "stdio"
		httpURL    string
		workspace  string
		authToken  string
		syncSkills bool
		force      bool
		dryRun     bool
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			fmt.Fprint(a.stdout, `Usage:
  skrun client connect <claude|cursor|codex|gemini> [options]

Options:
  -t, --transport <stdio|http>  MCP transport protocol (default: stdio)
      --url <url>               Streamable HTTP endpoint URL (default: http://127.0.0.1:8765/mcp)
  -w, --workspace <dir>         Optional explicit --workspace bound in stdio serve args
      --token <secret>          Optional Bearer token header for http mode
      --sync-skills             Also sync SKILL.md into the client's dedicated skills directory
  -f, --force                   Overwrite unmanaged SKILL.md when --sync-skills is set
      --dry-run                 Preview config changes without writing to disk
`)
			return 0
		case arg == "-t" || arg == "--transport":
			if i+1 >= len(args) {
				fmt.Fprintf(a.stderr, "error: %s requires a value (stdio or http)\n", arg)
				return 1
			}
			i++
			transport = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(arg, "--transport="):
			transport = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--transport=")))
		case arg == "--url":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --url requires an HTTP endpoint URL")
				return 1
			}
			i++
			httpURL = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--url="):
			httpURL = strings.TrimSpace(strings.TrimPrefix(arg, "--url="))
		case arg == "-w" || arg == "--workspace":
			if i+1 >= len(args) {
				fmt.Fprintf(a.stderr, "error: %s requires a directory path\n", arg)
				return 1
			}
			i++
			workspace = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--workspace="):
			workspace = strings.TrimSpace(strings.TrimPrefix(arg, "--workspace="))
		case arg == "--token":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --token requires a value")
				return 1
			}
			i++
			authToken = args[i]
		case strings.HasPrefix(arg, "--token="):
			authToken = strings.TrimPrefix(arg, "--token=")
		case arg == "--sync-skills":
			syncSkills = true
		case arg == "-f" || arg == "--force":
			force = true
		case arg == "--dry-run":
			dryRun = true
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for client connect: %s\n", arg)
			return 1
		default:
			if clientName != "" {
				fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", arg)
				return 1
			}
			clientName = arg
		}
	}

	if clientName == "" {
		fmt.Fprintln(a.stderr, "error: client name is required (supported: claude, cursor, codex, gemini)")
		return 1
	}

	connector, err := registry.FindClientConnector(connectors, clientName)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: %v\n", err)
		return 1
	}

	if workspace != "" {
		validatedWS, werr := runtime.ValidateWorkspaceDir(workspace)
		if werr != nil {
			fmt.Fprintf(a.stderr, "error: invalid --workspace: %v\n", werr)
			return 1
		}
		workspace = validatedWS
	}

	cmdPath := "skrun"
	if a.executablePath != nil {
		if exe, eerr := a.executablePath(); eerr == nil && strings.TrimSpace(exe) != "" {
			cmdPath = exe
		}
	}

	res, err := connector.Connect(registry.ClientConnectOptions{
		Transport: transport,
		Command:   cmdPath,
		Workspace: workspace,
		URL:       httpURL,
		AuthToken: authToken,
		DryRun:    dryRun,
	})
	if err != nil {
		fmt.Fprintf(a.stderr, "error: connect %s: %v\n", connector.ID(), err)
		return 1
	}

	if dryRun {
		fmt.Fprintf(a.stdout, "[dry-run] Would update %s (%s):\n%s\n", connector.DisplayName(), res.ConfigPath, res.Preview)
		if syncSkills {
			fmt.Fprintf(a.stdout, "[dry-run] Would enable SKILL.md sync -> %s\n", connector.SkillsDir())
		}
		return 0
	}

	fmt.Fprintf(a.stdout, "Connected %s MCP config -> %s\n", connector.DisplayName(), res.ConfigPath)
	if res.BackupPath != "" {
		fmt.Fprintf(a.stdout, "Backed up previous config -> %s\n", res.BackupPath)
	}

	if syncSkills {
		mgr, merr := a.newManager()
		if merr != nil {
			fmt.Fprintf(a.stderr, "error: initialize skill manager for --sync-skills: %v\n", merr)
			return 1
		}
		synced, serr := mgr.EnableClientSync(ctx, connector.ID(), connector.DisplayName(), connector.SkillsDir(), force)
		if serr != nil {
			fmt.Fprintf(a.stderr, "error: enable skill sync for %s: %v\n", connector.ID(), serr)
			return 1
		}
		fmt.Fprintf(a.stdout, "Enabled %s SKILL.md sync (%d skill(s) synced to %s)\n",
			connector.ID(), len(synced), connector.SkillsDir())
	}
	return 0
}

func (a *app) cmdClientDisconnect(ctx context.Context, connectors []registry.ClientConnector, args []string) int {
	var (
		clientName string
		dryRun     bool
	)
	for _, arg := range args {
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun client disconnect <claude|cursor|codex|gemini> [--dry-run]")
			return 0
		case arg == "--dry-run":
			dryRun = true
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for client disconnect: %s\n", arg)
			return 1
		default:
			if clientName != "" {
				fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", arg)
				return 1
			}
			clientName = arg
		}
	}

	if clientName == "" {
		fmt.Fprintln(a.stderr, "error: client name is required (supported: claude, cursor, codex, gemini)")
		return 1
	}

	connector, err := registry.FindClientConnector(connectors, clientName)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: %v\n", err)
		return 1
	}

	res, err := connector.Disconnect(dryRun)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: disconnect %s: %v\n", connector.ID(), err)
		return 1
	}

	if dryRun {
		if !res.Changed {
			fmt.Fprintf(a.stdout, "[dry-run] %s is not connected (%s).\n", connector.DisplayName(), res.ConfigPath)
			return 0
		}
		fmt.Fprintf(a.stdout, "[dry-run] Would %s\n", res.Preview)
		return 0
	}

	if res.Changed {
		fmt.Fprintf(a.stdout, "Disconnected %s MCP config (%s)\n", connector.DisplayName(), res.ConfigPath)
		if res.BackupPath != "" {
			fmt.Fprintf(a.stdout, "Backed up previous config -> %s\n", res.BackupPath)
		}
	} else {
		fmt.Fprintf(a.stdout, "%s MCP config was not connected (%s).\n", connector.DisplayName(), res.ConfigPath)
	}

	if a.newManager != nil {
		mgr, merr := a.newManager()
		if merr == nil && mgr.IsClientSyncEnabled(connector.ID()) {
			if derr := mgr.DisableClientSync(ctx, connector.ID()); derr != nil {
				fmt.Fprintf(a.stderr, "error: clean up %s synced SKILL.md files: %v\n", connector.ID(), derr)
				return 1
			}
			fmt.Fprintf(a.stdout, "Disabled %s SKILL.md sync and cleaned up managed workflows.\n", connector.ID())
		}
	}
	return 0
}

func (a *app) printClientUsage() {
	fmt.Fprint(a.stdout, `Usage:
  skrun client <subcommand> [arguments]

Subcommands:
  list [--json]                                         Show detected AI clients and skrun connection status
  connect <claude|cursor|codex|gemini> [options]        Register skrun as an MCP server (lossless + .skrun.bak)
  disconnect <claude|cursor|codex|gemini> [--dry-run]   Remove skrun from the client's MCP config and clean sync

Examples:
  skrun client list
  skrun client connect claude --dry-run
  skrun client connect cursor --sync-skills
  skrun client connect codex --transport http --url http://127.0.0.1:8765/mcp
  skrun client disconnect cursor
`)
}

func (a *app) cmdSecret(ctx context.Context, args []string) int {
	if len(args) == 0 || isHelpFlag(args[0]) {
		a.printSecretUsage()
		return 0
	}
	if a.newSecretStore == nil {
		fmt.Fprintln(a.stderr, "error: secret vault is not configured")
		return 1
	}

	store, err := a.newSecretStore()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize secret vault: %v\n", err)
		return 1
	}

	switch args[0] {
	case "set":
		return a.cmdSecretSet(ctx, store, args[1:])
	case "list", "ls":
		return a.cmdSecretList(ctx, store, args[1:])
	case "grant":
		return a.cmdSecretGrantRevoke(ctx, store, args[1:], true)
	case "revoke":
		return a.cmdSecretGrantRevoke(ctx, store, args[1:], false)
	case "delete", "rm", "remove":
		return a.cmdSecretDelete(ctx, store, args[1:])
	default:
		fmt.Fprintf(a.stderr, "error: unknown secret subcommand %q\n\n", args[0])
		a.printSecretUsage()
		return 1
	}
}

func (a *app) cmdSecretSet(ctx context.Context, store cliSecretStore, args []string) int {
	var (
		skillName string
		fromStdin bool
		key       string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun secret set <KEY> [--skill <name>] [--stdin]")
			return 0
		case arg == "--stdin":
			fromStdin = true
		case arg == "--skill":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --skill requires a skill name")
				return 1
			}
			i++
			skillName = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--skill="):
			skillName = strings.TrimSpace(strings.TrimPrefix(arg, "--skill="))
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for secret set: %s\n", arg)
			return 1
		default:
			if key != "" {
				fmt.Fprintf(a.stderr, "error: unexpected extra argument %q (pass secret values via hidden prompt or --stdin, never as CLI args)\n", arg)
				return 1
			}
			key = strings.TrimSpace(arg)
		}
	}

	if key == "" {
		fmt.Fprintln(a.stderr, "error: secret key is required (e.g. skrun secret set GITHUB_TOKEN)")
		return 1
	}
	if err := secret.ValidateKey(key); err != nil {
		fmt.Fprintf(a.stderr, "error: %v\n", err)
		return 1
	}
	if skillName != "" {
		if err := secret.ValidateSkillName(skillName); err != nil {
			fmt.Fprintf(a.stderr, "error: %v\n", err)
			return 1
		}
	}

	val, err := a.readSecretInput(key, fromStdin)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: read secret value: %v\n", err)
		return 1
	}
	if val == "" {
		fmt.Fprintln(a.stderr, "error: secret value must not be empty")
		return 1
	}

	if skillName != "" {
		if err := store.SetForSkill(ctx, skillName, key, val); err != nil {
			fmt.Fprintf(a.stderr, "error: save skill-scoped secret: %v\n", err)
			return 1
		}
		fmt.Fprintf(a.stdout, "Saved encrypted secret %q scoped exclusively to skill %q.\n", key, skillName)
		return 0
	}

	if err := store.Set(ctx, key, val); err != nil {
		fmt.Fprintf(a.stderr, "error: save global secret: %v\n", err)
		return 1
	}
	fmt.Fprintf(a.stdout, "Saved encrypted global secret %q. Run `skrun secret grant %s --skill <name>` to authorize a skill.\n", key, key)
	return 0
}

func (a *app) cmdSecretList(ctx context.Context, store cliSecretStore, args []string) int {
	var (
		skillFilter string
		jsonOut     bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun secret list [--skill <name>] [--json]")
			return 0
		case arg == "--json":
			jsonOut = true
		case arg == "--skill":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --skill requires a skill name")
				return 1
			}
			i++
			skillFilter = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--skill="):
			skillFilter = strings.TrimSpace(strings.TrimPrefix(arg, "--skill="))
		default:
			fmt.Fprintf(a.stderr, "error: unknown flag or argument for secret list: %s\n", arg)
			return 1
		}
	}

	entries, err := store.List(ctx)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: list secrets: %v\n", err)
		return 1
	}

	if skillFilter != "" {
		var filtered []secret.EntryMeta
		for _, e := range entries {
			if e.Scope == "skill:"+skillFilter {
				filtered = append(filtered, e)
				continue
			}
			for _, g := range e.GrantedSkills {
				if g == skillFilter {
					filtered = append(filtered, e)
					break
				}
			}
		}
		entries = filtered
	}

	if jsonOut {
		if entries == nil {
			entries = []secret.EntryMeta{}
		}
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(entries); err != nil {
			fmt.Fprintf(a.stderr, "error: encode secret metadata json: %v\n", err)
			return 1
		}
		return 0
	}

	if len(entries) == 0 {
		fmt.Fprintln(a.stdout, "No secrets stored in vault.")
		return 0
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tSCOPE\tGRANTED_SKILLS\tUPDATED")
	for _, e := range entries {
		grants := "(none)"
		if len(e.GrantedSkills) > 0 {
			grants = strings.Join(e.GrantedSkills, ", ")
		}
		ts := "-"
		if !e.UpdatedAt.IsZero() {
			ts = e.UpdatedAt.UTC().Format("2006-01-02 15:04:05Z")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Key, e.Scope, grants, ts)
	}
	_ = tw.Flush()
	return 0
}

func (a *app) cmdSecretGrantRevoke(ctx context.Context, store cliSecretStore, args []string, isGrant bool) int {
	action := "grant"
	if !isGrant {
		action = "revoke"
	}

	var (
		skillName string
		key       string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			fmt.Fprintf(a.stdout, "Usage: skrun secret %s <KEY> --skill <name>\n", action)
			return 0
		case arg == "--skill":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --skill requires a skill name")
				return 1
			}
			i++
			skillName = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--skill="):
			skillName = strings.TrimSpace(strings.TrimPrefix(arg, "--skill="))
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for secret %s: %s\n", action, arg)
			return 1
		default:
			if key != "" {
				fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", arg)
				return 1
			}
			key = strings.TrimSpace(arg)
		}
	}

	if key == "" || skillName == "" {
		fmt.Fprintf(a.stderr, "error: both <KEY> and --skill <name> are required (e.g. skrun secret %s GITHUB_TOKEN --skill github-mcp)\n", action)
		return 1
	}

	if isGrant {
		if err := store.Grant(ctx, skillName, key); err != nil {
			fmt.Fprintf(a.stderr, "error: grant secret %q to %q: %v\n", key, skillName, err)
			return 1
		}
		fmt.Fprintf(a.stdout, "Granted secret %q to skill %q.\n", key, skillName)
		return 0
	}

	if err := store.Revoke(ctx, skillName, key); err != nil {
		fmt.Fprintf(a.stderr, "error: revoke secret %q from %q: %v\n", key, skillName, err)
		return 1
	}
	fmt.Fprintf(a.stdout, "Revoked secret %q from skill %q.\n", key, skillName)
	return 0
}

func (a *app) cmdSecretDelete(ctx context.Context, store cliSecretStore, args []string) int {
	var (
		skillName string
		key       string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			fmt.Fprintln(a.stdout, "Usage: skrun secret delete <KEY> [--skill <name>]")
			return 0
		case arg == "--skill":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --skill requires a skill name")
				return 1
			}
			i++
			skillName = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--skill="):
			skillName = strings.TrimSpace(strings.TrimPrefix(arg, "--skill="))
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(a.stderr, "error: unknown flag for secret delete: %s\n", arg)
			return 1
		default:
			if key != "" {
				fmt.Fprintf(a.stderr, "error: unexpected extra argument: %s\n", arg)
				return 1
			}
			key = strings.TrimSpace(arg)
		}
	}

	if key == "" {
		fmt.Fprintln(a.stderr, "error: secret key is required")
		return 1
	}

	if skillName != "" {
		if err := store.DeleteForSkill(ctx, skillName, key); err != nil {
			fmt.Fprintf(a.stderr, "error: delete skill-scoped secret: %v\n", err)
			return 1
		}
		fmt.Fprintf(a.stdout, "Deleted secret %q scoped to skill %q.\n", key, skillName)
		return 0
	}

	if err := store.Delete(ctx, key); err != nil {
		fmt.Fprintf(a.stderr, "error: delete global secret: %v\n", err)
		return 1
	}
	fmt.Fprintf(a.stdout, "Deleted global secret %q and cleaned up its grants.\n", key)
	return 0
}

func (a *app) readSecretInput(key string, forceStdin bool) (string, error) {
	if !forceStdin {
		if f, ok := a.stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			fmt.Fprintf(a.stderr, "Enter secret value for %s: ", key)
			raw, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(a.stderr)
			if err != nil {
				return "", err
			}
			return strings.TrimRight(string(raw), "\r\n"), nil
		}
	}

	reader := bufio.NewReader(a.stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (a *app) printSecretUsage() {
	fmt.Fprint(a.stdout, `Usage:
  skrun secret <subcommand> [arguments]

Subcommands:
  set <KEY> [--skill <name>] [--stdin]     Store an encrypted secret (hidden prompt or stdin)
  list [--skill <name>] [--json]           List stored secret metadata (never prints values)
  grant <KEY> --skill <name>               Authorize a skill to use a global secret
  revoke <KEY> --skill <name>              Revoke a skill's access to a global secret
  delete <KEY> [--skill <name>]            Delete a global or skill-scoped secret

Examples:
  skrun secret set GITHUB_TOKEN
  skrun secret grant GITHUB_TOKEN --skill github-mcp
  skrun secret set OPENAI_API_KEY --skill summarizer
  skrun secret list
`)
}

func (a *app) cmdUI(ctx context.Context, args []string) int {
	for _, arg := range args {
		if isHelpFlag(arg) {
			fmt.Fprint(a.stdout, `Usage:
  skrun ui

Opens the embedded Bubble Tea management dashboard (requires an interactive TTY):
  1:Skills   Inspect installed skills, view SKILL.md workflows, and uninstall
  2:Audit    Browse and filter local SQLite invocation audit logs
  3:Secrets  Inspect secret metadata (masked) and manage per-skill grants
  4:Runtime  Inspect container engine health and purge exited managed containers
`)
			return 0
		}
		fmt.Fprintf(a.stderr, "error: unknown flag or argument for ui: %s\n", arg)
		return 1
	}

	if !a.isInteractiveTerminal() {
		fmt.Fprintln(a.stderr, "error: skrun ui requires an interactive terminal (TTY)")
		return 1
	}

	mgr, err := a.newManager()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: initialize skill manager: %v\n", err)
		return 1
	}

	var auditReader tui.AuditReader
	if a.newAuditLogger != nil {
		if al, aerr := a.newAuditLogger(); aerr == nil {
			defer al.Close()
			auditReader = al
		}
	}

	var secretMgr tui.SecretManager
	if a.newSecretStore != nil {
		if ss, serr := a.newSecretStore(); serr == nil {
			secretMgr = ss
		}
	}

	var runtimeInsp tui.RuntimeInspector
	if a.newBackend != nil {
		if b, berr := a.newBackend(); berr == nil {
			defer b.Close()
			if insp, ok := b.(tui.RuntimeInspector); ok {
				runtimeInsp = insp
			}
		}
	}

	runner := a.runTUI
	if runner == nil {
		runner = tui.Run
	}
	if err := runner(ctx, tui.Config{
		Skills:  mgr,
		Audit:   auditReader,
		Secrets: secretMgr,
		Runtime: runtimeInsp,
		Version: version,
		Input:   a.stdin,
		Output:  a.stdout,
	}); err != nil {
		fmt.Fprintf(a.stderr, "error: run TUI dashboard: %v\n", err)
		return 1
	}
	return 0
}

func (a *app) isInteractiveTerminal() bool {
	if a.isTTY != nil {
		return a.isTTY()
	}
	inFile, okIn := a.stdin.(*os.File)
	outFile, okOut := a.stdout.(*os.File)
	if !okIn || !okOut {
		return false
	}
	return term.IsTerminal(int(inFile.Fd())) && term.IsTerminal(int(outFile.Fd()))
}

func (a *app) cmdAudit(ctx context.Context, args []string) int {
	var (
		filter   = audit.QueryFilter{Limit: audit.DefaultLimit}
		jsonOut  bool
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case isHelpFlag(arg):
			a.printAuditUsage()
			return 0
		case arg == "--json":
			jsonOut = true
		case arg == "-n" || arg == "--limit":
			if i+1 >= len(args) {
				fmt.Fprintf(a.stderr, "error: %s requires a positive integer\n", arg)
				return 1
			}
			i++
			n, err := parsePositiveInt(args[i])
			if err != nil {
				fmt.Fprintf(a.stderr, "error: invalid --limit %q: %v\n", args[i], err)
				return 1
			}
			filter.Limit = n
		case strings.HasPrefix(arg, "--limit="):
			raw := strings.TrimPrefix(arg, "--limit=")
			n, err := parsePositiveInt(raw)
			if err != nil {
				fmt.Fprintf(a.stderr, "error: invalid --limit %q: %v\n", raw, err)
				return 1
			}
			filter.Limit = n
		case arg == "--skill":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --skill requires a skill name")
				return 1
			}
			i++
			filter.SkillName = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--skill="):
			filter.SkillName = strings.TrimSpace(strings.TrimPrefix(arg, "--skill="))
		case arg == "--caller":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --caller requires a value (cli, mcp-stdio, mcp-http)")
				return 1
			}
			i++
			filter.Caller = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--caller="):
			filter.Caller = strings.TrimSpace(strings.TrimPrefix(arg, "--caller="))
		case arg == "--status":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "error: --status requires a value (ok, error, blocked)")
				return 1
			}
			i++
			filter.Status = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--status="):
			filter.Status = strings.TrimSpace(strings.TrimPrefix(arg, "--status="))
		default:
			fmt.Fprintf(a.stderr, "error: unknown flag or argument for audit: %s\n", arg)
			return 1
		}
	}

	if filter.Status != "" &&
		filter.Status != audit.StatusOK &&
		filter.Status != audit.StatusError &&
		filter.Status != audit.StatusBlocked {
		fmt.Fprintf(a.stderr, "error: invalid --status %q (expected ok, error, or blocked)\n", filter.Status)
		return 1
	}

	if a.newAuditLogger == nil {
		fmt.Fprintln(a.stderr, "error: audit logger is not configured")
		return 1
	}

	logger, err := a.newAuditLogger()
	if err != nil {
		fmt.Fprintf(a.stderr, "error: open audit log: %v\n", err)
		return 1
	}
	defer logger.Close()

	records, err := logger.Query(ctx, filter)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: query audit log: %v\n", err)
		return 1
	}

	if jsonOut {
		if records == nil {
			records = []audit.Record{}
		}
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(records); err != nil {
			fmt.Fprintf(a.stderr, "error: encode audit log json: %v\n", err)
			return 1
		}
		return 0
	}

	if len(records) == 0 {
		fmt.Fprintln(a.stdout, "No audit records found.")
		return 0
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tCALLER\tSKILL\tTOOL\tSTATUS\tEXIT\tDURATION\tERROR")
	for _, rec := range records {
		ts := "-"
		if !rec.Timestamp.IsZero() {
			ts = rec.Timestamp.UTC().Format("2006-01-02 15:04:05Z")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%dms\t%s\n",
			ts,
			rec.Caller,
			rec.SkillName,
			rec.ToolName,
			rec.Status,
			rec.ExitCode,
			rec.DurationMS,
			summarizeTableCell(rec.ErrorMsg, 64),
		)
	}
	_ = tw.Flush()
	return 0
}

func (a *app) printAuditUsage() {
	fmt.Fprint(a.stdout, `Usage:
  skrun audit [options]

Options:
  -n, --limit <n>       Maximum number of records to display (default: 50)
      --skill <name>    Filter records by skill name
      --caller <name>   Filter records by caller (cli, mcp-stdio, mcp-http)
      --status <state>  Filter records by status (ok, error, blocked)
      --json            Output audit records as formatted JSON
`)
}

func (a *app) egressBlockAuditHandler(caller string) func(egress.BlockEvent) {
	return func(ev egress.BlockEvent) {
		ts := ev.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		a.recordAudit(context.Background(), audit.Record{
			Timestamp: ts.UTC(),
			Caller:    caller,
			SkillName: ev.SkillName,
			ToolName:  "egress_proxy",
			ArgsJSON: audit.SanitizeArgs(map[string]any{
				"host": ev.TargetHost,
				"port": ev.TargetPort,
			}, nil),
			Status:   audit.StatusBlocked,
			ExitCode: 403,
			ErrorMsg: ev.Reason,
		})
	}
}

func (a *app) recordAudit(ctx context.Context, rec audit.Record) {
	if a.newAuditLogger == nil {
		return
	}
	logger, err := a.newAuditLogger()
	if err != nil {
		fmt.Fprintf(a.stderr, "warning: failed to open audit log: %v\n", err)
		return
	}
	defer logger.Close()

	writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := logger.Log(writeCtx, rec); err != nil {
		fmt.Fprintf(a.stderr, "warning: failed to write audit log: %v\n", err)
	}
}

func isBlockedInvocationError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	blockedHints := []string{
		"escapes workspace",
		"absolute file path",
		"drive-qualified file path",
		"symlink",
		"workspace directory",
		"missing required input",
		"unknown input parameter",
		"invalid input",
		"invalid file",
		"not allowed",
	}
	for _, hint := range blockedHints {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

func parsePositiveInt(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, errors.New("expected a positive integer")
	}
	return n, nil
}

func summarizeTableCell(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-"
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func (a *app) printRunUsage() {
	fmt.Fprint(a.stdout, `Usage:
  skrun run [--workspace <dir>] [--timeout <duration>] <skill> <tool> [--<param> <value> ...]

Options:
  -w, --workspace <dir>       Host workspace directory to bind-mount at /workspace (default: current dir)
      --timeout <duration>    Maximum execution duration (e.g. 30s, 2m)

Examples:
  skrun run media-kit probe_video --input demo.mp4
  skrun run media-kit to_gif --input demo.mp4 --output out/demo.gif --duration 5
`)
}

func (a *app) printSkillToolsHelp(s *spec.SkillSpec) {
	fmt.Fprintf(a.stdout, "Available tools for skill %q:\n", s.Name)
	for i := range s.Tools {
		t := &s.Tools[i]
		if t.Description != "" {
			fmt.Fprintf(a.stdout, "  %-18s %s\n", t.Name, t.Description)
		} else {
			fmt.Fprintf(a.stdout, "  %s\n", t.Name)
		}
	}
	fmt.Fprintf(a.stdout, "\nRun `skrun run %s <tool> --help` to inspect parameters.\n", s.Name)
}

func (a *app) printToolHelp(skillName string, t *spec.ToolSpec) {
	fmt.Fprintf(a.stdout, "Usage:\n  skrun run %s %s [flags]\n", skillName, t.Name)
	if t.Description != "" {
		fmt.Fprintf(a.stdout, "\n%s\n", t.Description)
	}
	if len(t.Inputs) == 0 {
		return
	}
	fmt.Fprintln(a.stdout, "\nParameters:")
	names := make([]string, 0, len(t.Inputs))
	for k := range t.Inputs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		in := t.Inputs[k]
		meta := string(in.Type)
		if in.Required {
			meta += ", required"
		}
		if in.Default != nil {
			meta += fmt.Sprintf(", default=%v", in.Default)
		}
		fmt.Fprintf(a.stdout, "  --%-16s (%s) %s\n", k, meta, in.Description)
	}
}

func parseRunGlobalFlag(args []string, idx int, workspaceDir *string, timeout *time.Duration) (int, error) {
	arg := args[idx]
	switch {
	case arg == "-w" || arg == "--workspace":
		if idx+1 >= len(args) {
			return idx, fmt.Errorf("%s requires a directory path", arg)
		}
		*workspaceDir = args[idx+1]
		return idx + 2, nil
	case strings.HasPrefix(arg, "--workspace="):
		*workspaceDir = strings.TrimPrefix(arg, "--workspace=")
		return idx + 1, nil
	case arg == "--timeout":
		if idx+1 >= len(args) {
			return idx, errors.New("--timeout requires a duration (e.g. 30s)")
		}
		d, err := time.ParseDuration(args[idx+1])
		if err != nil || d <= 0 {
			return idx, fmt.Errorf("invalid --timeout %q: expected positive duration (e.g. 30s)", args[idx+1])
		}
		*timeout = d
		return idx + 2, nil
	case strings.HasPrefix(arg, "--timeout="):
		raw := strings.TrimPrefix(arg, "--timeout=")
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return idx, fmt.Errorf("invalid --timeout %q: expected positive duration (e.g. 30s)", raw)
		}
		*timeout = d
		return idx + 1, nil
	default:
		return idx, fmt.Errorf("unknown run option: %s", arg)
	}
}

func parseDynamicToolArgs(tool *spec.ToolSpec, raw []string, workspaceDir *string, timeout *time.Duration) (map[string]string, error) {
	result := make(map[string]string)
	for i := 0; i < len(raw); i++ {
		arg := raw[i]
		if !strings.HasPrefix(arg, "-") {
			return nil, fmt.Errorf("unexpected positional argument %q (pass parameters as --name value)", arg)
		}

		// Allow trailing --workspace / --timeout when they do not collide with declared tool inputs.
		if (arg == "-w" || arg == "--workspace" || strings.HasPrefix(arg, "--workspace=")) && !hasInput(tool, "workspace") {
			next, err := parseRunGlobalFlag(raw, i, workspaceDir, timeout)
			if err != nil {
				return nil, err
			}
			i = next - 1
			continue
		}
		if (arg == "--timeout" || strings.HasPrefix(arg, "--timeout=")) && !hasInput(tool, "timeout") {
			next, err := parseRunGlobalFlag(raw, i, workspaceDir, timeout)
			if err != nil {
				return nil, err
			}
			i = next - 1
			continue
		}

		trimmed := strings.TrimLeft(arg, "-")
		if trimmed == "" {
			return nil, fmt.Errorf("invalid flag %q", arg)
		}

		name, val, hasEq := strings.Cut(trimmed, "=")
		schema, declared := tool.Inputs[name]
		if !declared {
			return nil, fmt.Errorf("unknown parameter --%s for tool %q", name, tool.Name)
		}

		if hasEq {
			result[name] = val
			continue
		}

		// Bare boolean flags like `--verbose` default to "true" unless followed by an explicit bool literal.
		if schema.Type == spec.InputBoolean {
			if i+1 < len(raw) && !strings.HasPrefix(raw[i+1], "-") {
				nextLower := strings.ToLower(strings.TrimSpace(raw[i+1]))
				if nextLower == "true" || nextLower == "false" || nextLower == "1" || nextLower == "0" {
					i++
					result[name] = raw[i]
					continue
				}
			}
			result[name] = "true"
			continue
		}

		if i+1 >= len(raw) {
			return nil, fmt.Errorf("parameter --%s requires a value", name)
		}
		i++
		result[name] = raw[i]
	}
	return result, nil
}

func hasInput(t *spec.ToolSpec, name string) bool {
	_, ok := t.Inputs[name]
	return ok
}

func isHelpFlag(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/gateway"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/secret"
	"github.com/tohku/skrun/internal/tui"
)

// version can be overridden at build time via -ldflags "-X main.version=v0.3.0".
var version = "0.3.0"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var a *app
	a = &app{
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		newManager: func() (*registry.Manager, error) {
			return registry.NewManager()
		},
		newBackend: func() (cliBackend, error) {
			return runtime.NewDockerBackend(
				runtime.WithEgressBlockHandler(a.egressBlockAuditHandler(audit.CallerCLI)),
			)
		},
		newServeBackend: func(idleTTL time.Duration) (cliBackend, error) {
			opts := []runtime.DockerOption{
				runtime.WithEgressBlockHandler(a.egressBlockAuditHandler(audit.CallerMCPStdio)),
			}
			if idleTTL > 0 {
				opts = append(opts, runtime.WithIdleTTL(idleTTL))
			}
			return runtime.NewDockerBackend(opts...)
		},
		newAuditLogger: func() (cliAuditLogger, error) {
			return audit.NewSQLiteLogger()
		},
		newSecretStore: func() (cliSecretStore, error) {
			return secret.NewFileVault()
		},
		newConnectors: func() ([]registry.ClientConnector, error) {
			return registry.DefaultClientConnectors("")
		},
		newTapManager: func() (*registry.TapManager, error) {
			return registry.NewTapManager()
		},
		newGateway: func(cfg gateway.Config) (gateway.Server, error) {
			return gateway.NewUnifiedServer(cfg)
		},
		runTUI:         tui.Run,
		executablePath: os.Executable,
		getwd:          os.Getwd,
		getenv:         os.LookupEnv,
	}

	os.Exit(a.run(ctx, os.Args[1:]))
}

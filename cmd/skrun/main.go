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
)

// version can be overridden at build time via -ldflags "-X main.version=v0.3.0".
var version = "0.2.0"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a := &app{
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		newManager: func() (*registry.Manager, error) {
			return registry.NewManager()
		},
		newBackend: func() (cliBackend, error) {
			return runtime.NewDockerBackend()
		},
		newServeBackend: func(idleTTL time.Duration) (cliBackend, error) {
			if idleTTL > 0 {
				return runtime.NewDockerBackend(runtime.WithIdleTTL(idleTTL))
			}
			return runtime.NewDockerBackend()
		},
		newAuditLogger: func() (cliAuditLogger, error) {
			return audit.NewSQLiteLogger()
		},
		newSecretStore: func() (cliSecretStore, error) {
			return secret.NewFileVault()
		},
		newGateway: func(cfg gateway.Config) (gateway.Server, error) {
			return gateway.NewUnifiedServer(cfg)
		},
		getwd:  os.Getwd,
		getenv: os.LookupEnv,
	}

	os.Exit(a.run(ctx, os.Args[1:]))
}

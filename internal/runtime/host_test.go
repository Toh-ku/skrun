package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveDockerContextHost(t *testing.T) {
	cfgDir := t.TempDir()

	// Write ~/.docker/config.json pointing to desktop-linux.
	cfgJSON := `{"currentContext": "desktop-linux"}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write context metadata under sha256("desktop-linux").
	sum := sha256.Sum256([]byte("desktop-linux"))
	metaDir := filepath.Join(cfgDir, "contexts", "meta", hex.EncodeToString(sum[:]))
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	metaJSON := `{"Name":"desktop-linux","Endpoints":{"docker":{"Host":"npipe:////./pipe/dockerDesktopLinuxEngine"}}}`
	if err := os.WriteFile(filepath.Join(metaDir, "meta.json"), []byte(metaJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	got := resolveDockerContextHost(cfgDir, "")
	want := "npipe:////./pipe/dockerDesktopLinuxEngine"
	if got != want {
		t.Errorf("resolveDockerContextHost = %q, want %q", got, want)
	}

	// Explicit "default" context override returns empty to fall back to SDK default.
	if gotDefault := resolveDockerContextHost(cfgDir, "default"); gotDefault != "" {
		t.Errorf("resolveDockerContextHost(default) = %q, want empty", gotDefault)
	}
}

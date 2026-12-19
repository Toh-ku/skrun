package runtime

import (
	"path/filepath"
	"testing"
)

func TestResolveWorkspacePath(t *testing.T) {
	ws := t.TempDir()

	t.Run("valid nested file", func(t *testing.T) {
		hostPath, containerPath, err := ResolveWorkspacePath(ws, "out/demo.gif")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantHost := filepath.Join(ws, "out", "demo.gif")
		if hostPath != wantHost {
			t.Errorf("hostPath = %q, want %q", hostPath, wantHost)
		}
		if containerPath != "/workspace/out/demo.gif" {
			t.Errorf("containerPath = %q, want %q", containerPath, "/workspace/out/demo.gif")
		}
	})

	t.Run("rejects parent traversal", func(t *testing.T) {
		if _, _, err := ResolveWorkspacePath(ws, "../../etc/passwd"); err == nil {
			t.Fatal("expected error for path traversal, got nil")
		}
	})

	t.Run("rejects absolute path", func(t *testing.T) {
		abs := filepath.Join(ws, "demo.mp4")
		if _, _, err := ResolveWorkspacePath(ws, abs); err == nil {
			t.Fatal("expected error for absolute path, got nil")
		}
	})
}

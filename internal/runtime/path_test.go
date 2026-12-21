package runtime

import (
	"os"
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

	t.Run("rejects POSIX root and control characters", func(t *testing.T) {
		for _, bad := range []string{"", "   ", "/etc/passwd", "bad\x00name", "line\nbreak"} {
			if _, _, err := ResolveWorkspacePath(ws, bad); err == nil {
				t.Errorf("expected error for %q, got nil", bad)
			}
		}
	})

	t.Run("symlink escape checks", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsideSecret := filepath.Join(outsideDir, "secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("top-secret"), 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}

		// Create a directory symlink inside workspace pointing outside.
		dirLink := filepath.Join(ws, "escape_dir")
		if err := os.Symlink(outsideDir, dirLink); err != nil {
			// Windows without Developer Mode or elevated privilege may disallow os.Symlink.
			t.Skipf("skipping symlink tests (os.Symlink unavailable: %v)", err)
		}

		// 1. Existing file accessed via escaping directory symlink.
		if _, _, err := ResolveWorkspacePath(ws, "escape_dir/secret.txt"); err == nil {
			t.Error("expected error when traversing symlinked directory outside workspace, got nil")
		}

		// 2. Non-existent output file under escaping directory symlink.
		if _, _, err := ResolveWorkspacePath(ws, "escape_dir/new_output.gif"); err == nil {
			t.Error("expected error for non-existent leaf under escaping directory symlink, got nil")
		}

		// 3. Direct file symlink pointing outside workspace.
		fileLink := filepath.Join(ws, "secret_link.txt")
		if err := os.Symlink(outsideSecret, fileLink); err == nil {
			if _, _, err := ResolveWorkspacePath(ws, "secret_link.txt"); err == nil {
				t.Error("expected error for file symlink pointing outside workspace, got nil")
			}
		}

		// 4. Dangling file symlink pointing to a not-yet-created file outside workspace.
		danglingOutside := filepath.Join(outsideDir, "authorized_keys")
		danglingLink := filepath.Join(ws, "dangling_out.txt")
		if err := os.Symlink(danglingOutside, danglingLink); err == nil {
			if _, _, err := ResolveWorkspacePath(ws, "dangling_out.txt"); err == nil {
				t.Error("expected error for dangling symlink targeting outside workspace, got nil")
			}
		}

		// 5. Internal symlink staying strictly within workspace is allowed.
		insideSub := filepath.Join(ws, "real_clips")
		if err := os.MkdirAll(insideSub, 0o755); err != nil {
			t.Fatalf("mkdir insideSub: %v", err)
		}
		insideLink := filepath.Join(ws, "clips_alias")
		if err := os.Symlink(insideSub, insideLink); err == nil {
			if _, containerPath, err := ResolveWorkspacePath(ws, "clips_alias/demo.mp4"); err != nil {
				t.Errorf("expected internal symlink to succeed, got error: %v", err)
			} else if containerPath != "/workspace/clips_alias/demo.mp4" {
				t.Errorf("containerPath = %q, want /workspace/clips_alias/demo.mp4", containerPath)
			}
		}
	})
}

func TestValidateWorkspaceDir(t *testing.T) {
	ws := t.TempDir()
	got, err := ValidateWorkspaceDir(ws)
	if err != nil {
		t.Fatalf("ValidateWorkspaceDir(%q) unexpected error: %v", ws, err)
	}
	if got == "" {
		t.Fatal("expected non-empty canonical workspace dir")
	}

	// File path instead of directory must fail.
	f := filepath.Join(ws, "file.txt")
	if err := os.WriteFile(f, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateWorkspaceDir(f); err == nil {
		t.Error("expected error when workspace path is a regular file, got nil")
	}

	if _, err := ValidateWorkspaceDir(""); err == nil {
		t.Error("expected error for empty workspace path, got nil")
	}
}

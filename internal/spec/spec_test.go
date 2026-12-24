package spec

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadFile_MediaKitExample(t *testing.T) {
	examplePath := filepath.Join("..", "..", "examples", "media-kit", "skill.yaml")
	s, err := LoadFile(examplePath)
	if err != nil {
		t.Fatalf("LoadFile(%q) failed: %v", examplePath, err)
	}

	if s.Name != "media-kit" {
		t.Errorf("Name = %q, want %q", s.Name, "media-kit")
	}
	if s.Permissions.Network != NetworkNone {
		t.Errorf("Permissions.Network = %q, want %q", s.Permissions.Network, NetworkNone)
	}
	if s.Permissions.Workspace != WorkspaceReadWrite {
		t.Errorf("Permissions.Workspace = %q, want %q", s.Permissions.Workspace, WorkspaceReadWrite)
	}
	wantEntrypoints := []string{"ffprobe", "ffmpeg"}
	if !reflect.DeepEqual(s.Entrypoints, wantEntrypoints) {
		t.Fatalf("Entrypoints = %#v, want %#v", s.Entrypoints, wantEntrypoints)
	}

	t.Run("BuildExecArgv allows whitelisted entrypoint", func(t *testing.T) {
		argv, err := s.BuildExecArgv("ffprobe", []string{"-v", "quiet", "clips/intro.mp4"})
		if err != nil {
			t.Fatalf("BuildExecArgv failed: %v", err)
		}
		want := []string{"ffprobe", "-v", "quiet", "clips/intro.mp4"}
		if !reflect.DeepEqual(argv, want) {
			t.Errorf("argv = %#v, want %#v", argv, want)
		}
	})

	t.Run("BuildExecArgv rejects undeclared entrypoint and NUL byte", func(t *testing.T) {
		if _, err := s.BuildExecArgv("sh", []string{"-c", "id"}); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("expected undeclared entrypoint error, got: %v", err)
		}
		if _, err := s.BuildExecArgv("ffmpeg", []string{"bad\x00arg"}); err == nil || !strings.Contains(err.Error(), "NUL byte") {
			t.Errorf("expected NUL byte error, got: %v", err)
		}
	})
}

func TestParse_SecureDefaults(t *testing.T) {
	t.Run("fills least-privilege defaults when omitted", func(t *testing.T) {
		raw := `
name: minimal-echo
image: alpine:3.20
entrypoints:
  - echo
`
		s, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if s.Permissions.Network != NetworkNone {
			t.Errorf("Network = %q, want %q", s.Permissions.Network, NetworkNone)
		}
		if s.Permissions.Workspace != WorkspaceNone {
			t.Errorf("Workspace = %q, want %q", s.Permissions.Workspace, WorkspaceNone)
		}
		if s.Permissions.MemoryMB != DefaultMemoryMB {
			t.Errorf("MemoryMB = %d, want %d", s.Permissions.MemoryMB, DefaultMemoryMB)
		}
		if s.Permissions.CPUs != DefaultCPUs {
			t.Errorf("CPUs = %v, want %v", s.Permissions.CPUs, DefaultCPUs)
		}
		if s.Permissions.TmpfsMB != DefaultTmpfsMB {
			t.Errorf("TmpfsMB = %d, want %d", s.Permissions.TmpfsMB, DefaultTmpfsMB)
		}
		if s.Permissions.ShmMB != DefaultShmMB {
			t.Errorf("ShmMB = %d, want %d", s.Permissions.ShmMB, DefaultShmMB)
		}
		if s.Permissions.PidsLimit != DefaultPidsLimit {
			t.Errorf("PidsLimit = %d, want %d", s.Permissions.PidsLimit, DefaultPidsLimit)
		}
		if s.Permissions.TimeoutSec != DefaultTimeoutSec {
			t.Errorf("TimeoutSec = %d, want %d", s.Permissions.TimeoutSec, DefaultTimeoutSec)
		}
	})

	t.Run("accepts entrypoint filenames containing double dots without path traversal", func(t *testing.T) {
		raw := `
name: dot-tool
image: alpine:3.20
entrypoints:
  - tool..v2
  - /usr/local/bin/my..tool
`
		s, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse failed for benign '..' in filename: %v", err)
		}
		if len(s.Entrypoints) != 2 {
			t.Fatalf("Entrypoints = %v, want 2", s.Entrypoints)
		}
	})

	t.Run("accepts custom sandbox resource limits within ADR-0018 caps", func(t *testing.T) {
		raw := `
name: heavy-renderer
image: ghcr.io/example/renderer:1.0
digest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
entrypoints:
  - om
  - ffmpeg
permissions:
  network: allowlist
  allowed_domains:
    - api.github.com
    - "*.githubusercontent.com"
  workspace: rw
  secrets:
    - GITHUB_TOKEN
  memory_mb: 3072
  cpus: 2.0
  tmpfs_mb: 1024
  shm_mb: 512
  pids_limit: 512
  timeout_sec: 600
`
		s, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if s.Permissions.MemoryMB != 3072 || s.Permissions.TmpfsMB != 1024 ||
			s.Permissions.ShmMB != 512 || s.Permissions.PidsLimit != 512 || s.Permissions.TimeoutSec != 600 {
			t.Errorf("unexpected custom permissions: %+v", s.Permissions)
		}
	})
}

func TestParse_ValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantSub string
	}{
		{
			name:    "empty yaml",
			yaml:    "   \n  ",
			wantSub: "empty",
		},
		{
			name: "unknown top-level field rejected",
			yaml: `
name: demo
image: alpine:3.20
unknown_flag: true
entrypoints: ["echo"]
`,
			wantSub: "not found",
		},
		{
			name: "legacy mode field rejected",
			yaml: `
name: demo
image: alpine:3.20
mode: mcp-stdio
entrypoints: ["echo"]
`,
			wantSub: "field mode not found",
		},
		{
			name: "legacy tools field rejected",
			yaml: `
name: demo
image: alpine:3.20
tools:
  - name: say
    command: ["echo", "hi"]
`,
			wantSub: "field tools not found",
		},
		{
			name: "trailing second yaml document rejected",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
---
name: second
`,
			wantSub: "single YAML document",
		},
		{
			name: "double underscore in skill name rejected",
			yaml: `
name: bad__skill
image: alpine:3.20
entrypoints: ["echo"]
`,
			wantSub: "double underscores",
		},
		{
			name: "missing entrypoints rejected",
			yaml: `
name: empty-ep
image: alpine:3.20
`,
			wantSub: "at least one entrypoint",
		},
		{
			name: "duplicate entrypoint rejected",
			yaml: `
name: dup-ep
image: alpine:3.20
entrypoints: ["yq", "yq"]
`,
			wantSub: "duplicate entrypoint",
		},
		{
			name: "raw shell entrypoint sh rejected",
			yaml: `
name: shell-ep
image: alpine:3.20
entrypoints: ["/bin/sh"]
`,
			wantSub: "raw shell binaries cannot be declared",
		},
		{
			name: "raw shell entrypoint bash rejected",
			yaml: `
name: bash-ep
image: alpine:3.20
entrypoints: ["bash"]
`,
			wantSub: "raw shell binaries cannot be declared",
		},
		{
			name: "raw shell entrypoint pwsh.exe rejected",
			yaml: `
name: pwsh-ep
image: alpine:3.20
entrypoints: ["pwsh.exe"]
`,
			wantSub: "raw shell binaries cannot be declared",
		},
		{
			name: "entrypoint with path traversal rejected",
			yaml: `
name: trav-ep
image: alpine:3.20
entrypoints: ["../bin/tool"]
`,
			wantSub: "path traversal",
		},
		{
			name: "entrypoint with inner path traversal segment rejected",
			yaml: `
name: inner-trav-ep
image: alpine:3.20
entrypoints: ["/usr/../bin/tool"]
`,
			wantSub: "path traversal",
		},
		{
			name: "entrypoint with whitespace rejected",
			yaml: `
name: space-ep
image: alpine:3.20
entrypoints: ["echo hi"]
`,
			wantSub: "whitespace",
		},
		{
			name: "invalid digest format rejected",
			yaml: `
name: bad-digest
image: alpine:3.20
digest: md5:1234
entrypoints: ["echo"]
`,
			wantSub: "invalid image digest",
		},
		{
			name: "allowlist without domains rejected",
			yaml: `
name: net-bad
image: alpine:3.20
entrypoints: ["curl"]
permissions:
  network: allowlist
`,
			wantSub: "allowed_domains must not be empty",
		},
		{
			name: "domains with network none rejected",
			yaml: `
name: net-mismatch
image: alpine:3.20
entrypoints: ["curl"]
permissions:
  network: none
  allowed_domains: ["api.github.com"]
`,
			wantSub: "only valid when network mode is \"allowlist\"",
		},
		{
			name: "invalid secret env var name rejected",
			yaml: `
name: sec-bad
image: alpine:3.20
entrypoints: ["curl"]
permissions:
  secrets: ["lowercase_key"]
`,
			wantSub: "invalid secret name",
		},
		{
			name: "cpus negative rejected with clear range message",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  cpus: -1
`,
			wantSub: "permissions.cpus must be > 0 and <= 16",
		},
		{
			name: "cpus above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  cpus: 32
`,
			wantSub: "permissions.cpus must be > 0 and <= 16",
		},
		{
			name: "memory_mb above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  memory_mb: 32768
`,
			wantSub: "permissions.memory_mb must be between 1 and",
		},
		{
			name: "tmpfs_mb above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  tmpfs_mb: 8192
`,
			wantSub: "permissions.tmpfs_mb must be between 1 and",
		},
		{
			name: "shm_mb above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  shm_mb: 4096
`,
			wantSub: "permissions.shm_mb must be between 1 and",
		},
		{
			name: "pids_limit above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  pids_limit: 4096
`,
			wantSub: "permissions.pids_limit must be between 1 and",
		},
		{
			name: "timeout_sec above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
entrypoints: ["echo"]
permissions:
  timeout_sec: 7200
`,
			wantSub: "permissions.timeout_sec must be between 1 and",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

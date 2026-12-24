package spec

import (
	"encoding/json"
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
	if len(s.Tools) != 2 {
		t.Fatalf("len(Tools) = %d, want 2", len(s.Tools))
	}

	t.Run("probe_video normalizes Windows path to POSIX container argv", func(t *testing.T) {
		inv, err := s.ResolveInvocation("probe_video", map[string]any{
			"input": `clips\intro.mp4`,
		})
		if err != nil {
			t.Fatalf("ResolveInvocation failed: %v", err)
		}

		wantCmd := []string{
			"ffprobe", "-v", "quiet", "-print_format", "json",
			"-show_format", "-show_streams", "/workspace/clips/intro.mp4",
		}
		if !reflect.DeepEqual(inv.Command, wantCmd) {
			t.Errorf("Command = %#v, want %#v", inv.Command, wantCmd)
		}

		wantFiles := []FileArg{
			{Name: "input", RelPath: "clips/intro.mp4", Access: WorkspaceReadOnly},
		}
		if !reflect.DeepEqual(inv.Files, wantFiles) {
			t.Errorf("Files = %#v, want %#v", inv.Files, wantFiles)
		}
	})

	t.Run("to_gif applies default duration and extracts ro/rw file args", func(t *testing.T) {
		inv, err := s.ResolveInvocation("to_gif", map[string]any{
			"input":  "./raw/demo.mp4",
			"output": "out/demo.gif",
		})
		if err != nil {
			t.Fatalf("ResolveInvocation failed: %v", err)
		}

		wantCmd := []string{
			"ffmpeg", "-y", "-t", "10",
			"-i", "/workspace/raw/demo.mp4",
			"-vf", "fps=12,scale=800:-1:flags=lanczos",
			"/workspace/out/demo.gif",
		}
		if !reflect.DeepEqual(inv.Command, wantCmd) {
			t.Errorf("Command = %#v, want %#v", inv.Command, wantCmd)
		}

		wantFiles := []FileArg{
			{Name: "input", RelPath: "raw/demo.mp4", Access: WorkspaceReadOnly},
			{Name: "output", RelPath: "out/demo.gif", Access: WorkspaceReadWrite},
		}
		if !reflect.DeepEqual(inv.Files, wantFiles) {
			t.Errorf("Files = %#v, want %#v", inv.Files, wantFiles)
		}
	})

	t.Run("to_gif accepts JSON float64 integer and CLI string coercion", func(t *testing.T) {
		tool, ok := s.FindTool("to_gif")
		if !ok {
			t.Fatal("expected tool to_gif")
		}

		coerced, err := tool.CoerceCLIArgs(map[string]string{
			"input":    "demo.mp4",
			"output":   "demo.gif",
			"duration": "25",
		})
		if err != nil {
			t.Fatalf("CoerceCLIArgs failed: %v", err)
		}
		cmd, err := tool.RenderCommand(coerced)
		if err != nil {
			t.Fatalf("RenderCommand failed: %v", err)
		}
		if cmd[3] != "25" {
			t.Errorf("duration argv[3] = %q, want %q", cmd[3], "25")
		}

		// Simulate JSON-RPC unmarshaling where numbers decode as float64.
		cmdJSON, err := tool.RenderCommand(map[string]any{
			"input":    "demo.mp4",
			"output":   "demo.gif",
			"duration": float64(15),
		})
		if err != nil {
			t.Fatalf("RenderCommand with float64 failed: %v", err)
		}
		if cmdJSON[3] != "15" {
			t.Errorf("duration argv[3] = %q, want %q", cmdJSON[3], "15")
		}
	})
}

func TestParse_SecureDefaults(t *testing.T) {
	t.Run("fills least-privilege defaults when omitted", func(t *testing.T) {
		raw := `
name: minimal-echo
image: alpine:3.20
tools:
  - name: say
    inputs:
      msg:
        type: string
        required: true
    command: ["echo", "{{.msg}}"]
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

	t.Run("accepts custom sandbox resource limits within ADR-0018 caps", func(t *testing.T) {
		raw := `
name: heavy-renderer
image: ghcr.io/example/renderer:1.0
permissions:
  network: none
  workspace: rw
  memory_mb: 3072
  cpus: 2.0
  tmpfs_mb: 1024
  shm_mb: 512
  pids_limit: 512
  timeout_sec: 600
tools:
  - name: render
    command: ["render"]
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
			name: "unknown yaml field rejected",
			yaml: `
name: demo
image: alpine:3.20
unknown_field: true
tools:
  - name: t
    command: ["echo"]
`,
			wantSub: "field unknown_field not found",
		},
		{
			name: "multiple yaml documents rejected",
			yaml: `
name: demo
image: alpine:3.20
tools:
  - name: t
    command: ["echo"]
---
name: second
`,
			wantSub: "single YAML document",
		},
		{
			name: "double underscore in skill name rejected",
			yaml: `
name: bad__name
image: alpine:3.20
tools:
  - name: t
    command: ["echo"]
`,
			wantSub: "double underscores",
		},
		{
			name: "double underscore in tool name rejected",
			yaml: `
name: demo
image: alpine:3.20
tools:
  - name: bad__tool
    command: ["echo"]
`,
			wantSub: "double underscores",
		},
		{
			name: "duplicate tool name rejected",
			yaml: `
name: demo
image: alpine:3.20
tools:
  - name: ping
    command: ["echo", "1"]
  - name: ping
    command: ["echo", "2"]
`,
			wantSub: "duplicate tool name",
		},
		{
			name: "invalid digest rejected",
			yaml: `
name: demo
image: alpine:3.20
digest: md5:1234
tools:
  - name: t
    command: ["echo"]
`,
			wantSub: "invalid image digest",
		},
		{
			name: "allowlist without domains rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  network: allowlist
tools:
  - name: t
    command: ["echo"]
`,
			wantSub: "allowed_domains must not be empty",
		},
		{
			name: "allowed_domains with network none rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  network: none
  allowed_domains: ["example.com"]
tools:
  - name: t
    command: ["echo"]
`,
			wantSub: "only valid when network mode is \"allowlist\"",
		},
		{
			name: "file input when workspace is none rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  workspace: none
tools:
  - name: read
    inputs:
      src:
        type: file
    command: ["cat", "/workspace/{{.src}}"]
`,
			wantSub: "permissions.workspace is \"none\"",
		},
		{
			name: "rw file input when workspace is ro rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  workspace: ro
tools:
  - name: write
    inputs:
      dst:
        type: file
        access: rw
    command: ["touch", "/workspace/{{.dst}}"]
`,
			wantSub: "exceeding skill permissions.workspace \"ro\"",
		},
		{
			name: "shell -c with template interpolation rejected",
			yaml: `
name: demo
image: alpine:3.20
tools:
  - name: unsafe
    inputs:
      cmd:
        type: string
    command: ["sh", "-c", "echo {{.cmd}}"]
`,
			wantSub: "shell '-c' command string is forbidden",
		},
		{
			name: "undeclared template variable caught at load time",
			yaml: `
name: demo
image: alpine:3.20
tools:
  - name: typo
    inputs:
      msg:
        type: string
    command: ["echo", "{{.mgs}}"]
`,
			wantSub: "invalid command template",
		},
		{
			name: "default value type mismatch caught at load time",
			yaml: `
name: demo
image: alpine:3.20
tools:
  - name: baddefault
    inputs:
      count:
        type: integer
        default: "not-a-number"
    command: ["echo", "{{.count}}"]
`,
			wantSub: "invalid default value",
		},
		{
			name: "legacy mode field rejected as unknown field after ADR-0015",
			yaml: `
name: demo
image: alpine:3.20
mode: mcp-stdio
`,
			wantSub: "field mode not found",
		},
		{
			name: "memory_mb above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  memory_mb: 32768
tools:
  - name: ping
    command: ["echo", "ok"]
`,
			wantSub: "permissions.memory_mb must be between 1 and",
		},
		{
			name: "tmpfs_mb above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  tmpfs_mb: 8192
tools:
  - name: ping
    command: ["echo", "ok"]
`,
			wantSub: "permissions.tmpfs_mb must be between 1 and",
		},
		{
			name: "shm_mb above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  shm_mb: 4096
tools:
  - name: ping
    command: ["echo", "ok"]
`,
			wantSub: "permissions.shm_mb must be between 1 and",
		},
		{
			name: "pids_limit above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  pids_limit: 4096
tools:
  - name: ping
    command: ["echo", "ok"]
`,
			wantSub: "permissions.pids_limit must be between 1 and",
		},
		{
			name: "timeout_sec above ADR-0018 cap rejected",
			yaml: `
name: demo
image: alpine:3.20
permissions:
  timeout_sec: 7200
tools:
  - name: ping
    command: ["echo", "ok"]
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

func TestResolve_ArgumentSecurityAndTypes(t *testing.T) {
	raw := `
name: sec-check
image: alpine:3.20
permissions:
  workspace: rw
tools:
  - name: run
    inputs:
      target:
        type: file
        required: true
      label:
        type: string
        default: "safe"
      retries:
        type: integer
        default: 3
      verbose:
        type: boolean
        default: false
    command:
      - mytool
      - --file=/workspace/{{.target}}
      - --label={{.label}}
      - --retries={{.retries}}
      - --verbose={{.verbose}}
`
	s, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	tool, _ := s.FindTool("run")

	t.Run("shell metacharacters remain isolated in a single argv element", func(t *testing.T) {
		payload := "; rm -rf / && $(whoami) `id`"
		cmd, err := tool.RenderCommand(map[string]any{
			"target":  "docs/report.pdf",
			"label":   payload,
			"retries": json.Number("5"),
			"verbose": true,
		})
		if err != nil {
			t.Fatalf("RenderCommand failed: %v", err)
		}
		if len(cmd) != 5 {
			t.Fatalf("len(cmd) = %d, want 5", len(cmd))
		}
		if cmd[2] != "--label="+payload {
			t.Errorf("cmd[2] = %q, want exact literal %q", cmd[2], "--label="+payload)
		}
		if cmd[3] != "--retries=5" || cmd[4] != "--verbose=true" {
			t.Errorf("unexpected rendered flags: %#v", cmd)
		}
	})

	t.Run("rejects path traversal and absolute file inputs", func(t *testing.T) {
		badPaths := []string{
			"",
			"   ",
			".",
			"..",
			"../etc/passwd",
			"sub/../../secret.env",
			"/etc/passwd",
			`\Windows\System32`,
			`C:\Users\hu\.ssh\id_rsa`,
			"line1\nline2",
			"null\x00byte",
		}
		for _, p := range badPaths {
			if _, err := tool.Resolve(map[string]any{"target": p}); err == nil {
				t.Errorf("expected error for unsafe file path %q, got nil", p)
			}
		}
	})

	t.Run("rejects missing required, unknown param, and non-integral float", func(t *testing.T) {
		if _, err := tool.Resolve(nil); err == nil {
			t.Error("expected missing required error, got nil")
		}
		if _, err := tool.Resolve(map[string]any{"target": "a.txt", "extra": 1}); err == nil {
			t.Error("expected unknown parameter error, got nil")
		}
		if _, err := tool.Resolve(map[string]any{"target": "a.txt", "retries": 2.5}); err == nil {
			t.Error("expected non-integral float error, got nil")
		}
	})
}

package runtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"github.com/tohku/skrun/internal/spec"
)

func TestDockerBackend_MCPStdioSandboxStreamsAndCleanup(t *testing.T) {
	fake := newFakeDockerClient()
	fake.images["mcp/demo:1.0"] = types.ImageInspect{ID: "sha256:demo"}
	fake.attachHandler = func(containerID string, opts container.AttachOptions, stdin io.Reader, stdout, stderr io.Writer) {
		_, _ = io.WriteString(stderr, "boot: mcp server ready\n")
		scanner := bufio.NewScanner(stdin)
		for scanner.Scan() {
			line := scanner.Text()
			_, _ = io.WriteString(stderr, "debug: handled request\n")
			_, _ = fmt.Fprintf(stdout, `{"jsonrpc":"2.0","echo":%q}`+"\n", line)
		}
	}

	backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
	defer backend.Close()

	wsDir := t.TempDir()
	skill := &spec.SkillSpec{
		Name:    "mcp-demo",
		Version: "1.0.0",
		Image:   "mcp/demo:1.0",
		Mode:    spec.ModeMCPStdio,
		Command: []string{"node", "/app/server.js", "--stdio"},
		Permissions: spec.Permissions{
			Network:   spec.NetworkNone,
			Workspace: spec.WorkspaceReadOnly,
			MemoryMB:  256,
			CPUs:      1.0,
			Secrets:   []string{"ALLOWED_TOKEN"},
		},
	}

	sess, err := backend.OpenStdioSession(context.Background(), skill, StdioSessionRequest{
		WorkspaceDir: wsDir,
		Secrets: map[string]string{
			"ALLOWED_TOKEN": "tok-123",
			"FORBIDDEN_KEY": "must-not-inject",
		},
	})
	if err != nil {
		t.Fatalf("OpenStdioSession failed: %v", err)
	}
	if backend.ActiveStdioSessions() != 1 {
		t.Fatalf("ActiveStdioSessions = %d, want 1", backend.ActiveStdioSessions())
	}

	// Verify JSON-RPC stdin -> demultiplexed pure stdout while stderr stays separated.
	if _, err := io.WriteString(sess.Stdin(), `{"method":"tools/list"}`+"\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}

	reader := bufio.NewReader(sess.Stdout())
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	wantLine := `{"jsonrpc":"2.0","echo":"{\"method\":\"tools/list\"}"}` + "\n"
	if line != wantLine {
		t.Errorf("stdout line = %q, want %q", line, wantLine)
	}
	if !strings.Contains(sess.Stderr(), "boot: mcp server ready") || !strings.Contains(sess.Stderr(), "debug: handled request") {
		t.Errorf("expected stderr diagnostics captured separately, got: %q", sess.Stderr())
	}

	// Verify sandbox configuration invariants on the created container.
	fake.mu.Lock()
	if len(fake.containers) != 1 {
		fake.mu.Unlock()
		t.Fatalf("expected 1 created container, got %d", len(fake.containers))
	}
	var st *fakeContainerState
	for _, c := range fake.containers {
		st = c
	}
	fake.mu.Unlock()

	if st.cfg.Tty {
		t.Error("mcp-stdio container must have Tty=false")
	}
	if !st.cfg.OpenStdin || !st.cfg.AttachStdin || !st.cfg.AttachStdout || !st.cfg.AttachStderr {
		t.Errorf("expected stdin/stdout/stderr attached, got cfg=%+v", st.cfg)
	}
	if st.cfg.Labels[LabelManagedBy] != ManagedByValue || st.cfg.Labels[LabelSkillMode] != spec.ModeMCPStdio {
		t.Errorf("unexpected labels: %#v", st.cfg.Labels)
	}
	if !reflect.DeepEqual([]string(st.cfg.Entrypoint), []string{"node"}) || !reflect.DeepEqual([]string(st.cfg.Cmd), []string{"/app/server.js", "--stdio"}) {
		t.Errorf("unexpected entrypoint/cmd: entrypoint=%#v cmd=%#v", st.cfg.Entrypoint, st.cfg.Cmd)
	}
	if !reflect.DeepEqual(st.cfg.Env, []string{"ALLOWED_TOKEN=tok-123"}) {
		t.Errorf("Env = %#v, want strictly whitelisted secret", st.cfg.Env)
	}
	if !st.hostCfg.ReadonlyRootfs || st.hostCfg.Privileged || !reflect.DeepEqual([]string(st.hostCfg.CapDrop), []string{"ALL"}) {
		t.Errorf("sandbox hardening violated: %+v", st.hostCfg)
	}
	if len(st.hostCfg.Mounts) != 1 || st.hostCfg.Mounts[0].Type != mount.TypeBind || !st.hostCfg.Mounts[0].ReadOnly || st.hostCfg.Mounts[0].Target != ContainerWorkspaceDir {
		t.Errorf("unexpected workspace bind mount: %+v", st.hostCfg.Mounts)
	}

	// Closing session stops and removes the container and closes Done().
	if err := sess.Close(); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}
	select {
	case <-sess.Done():
	case <-time.After(time.Second):
		t.Fatal("expected sess.Done() to close after Close()")
	}
	if backend.ActiveStdioSessions() != 0 {
		t.Errorf("ActiveStdioSessions = %d, want 0", backend.ActiveStdioSessions())
	}

	fake.mu.Lock()
	removedCount := len(fake.removedIDs)
	fake.mu.Unlock()
	if removedCount != 1 {
		t.Errorf("removed container count = %d, want 1", removedCount)
	}
}

func TestDockerBackend_MCPStdioBackendCloseAndFailureRollback(t *testing.T) {
	t.Run("backend Close cleans up open stdio sessions", func(t *testing.T) {
		fake := newFakeDockerClient()
		fake.images["mcp/native:latest"] = types.ImageInspect{ID: "sha256:native"}

		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
		skill := &spec.SkillSpec{
			Name:  "native-mcp",
			Image: "mcp/native:latest",
			Mode:  spec.ModeMCPStdio,
			Permissions: spec.Permissions{
				Network:   spec.NetworkNone,
				Workspace: spec.WorkspaceNone,
			},
		}

		sess, err := backend.OpenStdioSession(context.Background(), skill, StdioSessionRequest{})
		if err != nil {
			t.Fatalf("OpenStdioSession failed: %v", err)
		}

		// Native image with omitted Command keeps Entrypoint and Cmd nil.
		fake.mu.Lock()
		for _, c := range fake.containers {
			if len(c.cfg.Entrypoint) != 0 || len(c.cfg.Cmd) != 0 {
				fake.mu.Unlock()
				t.Fatalf("expected nil Entrypoint/Cmd when skill.Command omitted, got %v / %v", c.cfg.Entrypoint, c.cfg.Cmd)
			}
		}
		fake.mu.Unlock()

		if err := backend.Close(); err != nil {
			t.Fatalf("backend.Close: %v", err)
		}
		select {
		case <-sess.Done():
		case <-time.After(time.Second):
			t.Fatal("expected session Done() to close when backend closes")
		}
		fake.mu.Lock()
		removed := len(fake.removedIDs)
		fake.mu.Unlock()
		if removed != 1 {
			t.Errorf("expected container removed on backend.Close(), got %d", removed)
		}
	})

	t.Run("rejects wrong mode and cleans up on attach or start failure", func(t *testing.T) {
		fake := newFakeDockerClient()
		fake.images["mcp/fail:latest"] = types.ImageInspect{ID: "sha256:fail"}
		fake.startErr = errors.New("start boom")

		backend := newDockerBackendWithClient(fake, WithOrphanCleanupOnStart(false))
		defer backend.Close()

		cmdSkill := &spec.SkillSpec{
			Name:  "cmd-skill",
			Image: "alpine:3.20",
			Mode:  spec.ModeCommand,
			Tools: []spec.ToolSpec{{Name: "ping", Command: []string{"echo", "ok"}}},
		}
		if _, err := backend.OpenStdioSession(context.Background(), cmdSkill, StdioSessionRequest{}); err == nil {
			t.Fatal("expected error when opening stdio session for command-mode skill")
		}

		mcpSkill := &spec.SkillSpec{
			Name:  "fail-mcp",
			Image: "mcp/fail:latest",
			Mode:  spec.ModeMCPStdio,
		}
		if _, err := backend.OpenStdioSession(context.Background(), mcpSkill, StdioSessionRequest{}); err == nil {
			t.Fatal("expected start failure error")
		}
		fake.mu.Lock()
		removed := len(fake.removedIDs)
		fake.mu.Unlock()
		if removed != 1 {
			t.Errorf("expected failed container to be cleaned up, removed=%d", removed)
		}
	})

	t.Run("bounded stderr buffer caps retained diagnostics", func(t *testing.T) {
		buf := newBoundedBuffer(16)
		_, _ = buf.Write([]byte("0123456789"))
		_, _ = buf.Write([]byte("abcdefghij"))
		if got := buf.String(); got != "456789abcdefghij" {
			t.Errorf("boundedBuffer = %q, want trailing 16 bytes", got)
		}
		_, _ = buf.Write([]byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
		if got := buf.String(); got != "KLMNOPQRSTUVWXYZ" {
			t.Errorf("boundedBuffer overflow = %q, want %q", got, "KLMNOPQRSTUVWXYZ")
		}
	})
}

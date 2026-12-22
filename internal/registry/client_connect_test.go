package registry

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONClientConnector_LosslessConnectBackupDisconnectAndCorruptionGuard(t *testing.T) {
	home := t.TempDir()
	connectors, err := DefaultClientConnectors(home)
	if err != nil {
		t.Fatalf("DefaultClientConnectors: %v", err)
	}

	claude, err := FindClientConnector(connectors, "claude")
	if err != nil {
		t.Fatal(err)
	}

	// Pre-populate ~/.claude.json with unrelated fields and another MCP server.
	original := `{
  "theme": "dark",
  "mcpServers": {
    "existing-server": {
      "command": "npx",
      "args": ["-y", "some-other-mcp"]
    }
  }
}
`
	if err := os.WriteFile(claude.ConfigPath(), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run previews changes without modifying disk or creating backup.
	dryRes, err := claude.Connect(ClientConnectOptions{
		Transport: "stdio",
		Command:   "/usr/local/bin/skrun",
		Workspace: "/work/proj",
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("Connect dry-run: %v", err)
	}
	if !dryRes.DryRun || !strings.Contains(dryRes.Preview, "/usr/local/bin/skrun") {
		t.Errorf("unexpected dry-run result: %+v", dryRes)
	}
	if _, err := os.Stat(claude.ConfigPath() + backupSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dry-run must not write backup file, err=%v", err)
	}

	// 2. Real Connect writes backup, preserves unrelated keys & servers, and injects skrun.
	res, err := claude.Connect(ClientConnectOptions{
		Transport: "stdio",
		Command:   "/usr/local/bin/skrun",
		Workspace: "/work/proj",
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if res.BackupPath == "" {
		t.Error("expected BackupPath to be recorded when modifying existing config")
	}
	bakBytes, err := os.ReadFile(res.BackupPath)
	if err != nil || string(bakBytes) != original {
		t.Fatalf("backup mismatch: err=%v content=%q", err, string(bakBytes))
	}

	rawAfter, err := os.ReadFile(claude.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawAfter, &parsed); err != nil {
		t.Fatalf("invalid JSON written: %v", err)
	}
	if parsed["theme"] != "dark" {
		t.Errorf("top-level field \"theme\" lost: %#v", parsed)
	}
	servers := parsed["mcpServers"].(map[string]any)
	if _, ok := servers["existing-server"]; !ok {
		t.Error("existing MCP server entry was clobbered")
	}
	skrunEntry := servers["skrun"].(map[string]any)
	if skrunEntry["command"] != "/usr/local/bin/skrun" {
		t.Errorf("unexpected skrun command: %#v", skrunEntry)
	}

	st, err := claude.Status()
	if err != nil || !st.Connected || st.Transport != "stdio" {
		t.Errorf("unexpected status after connect: err=%v st=%+v", err, st)
	}

	// 3. HTTP mode with token redacts token in preview while persisting Bearer header.
	const tok = "secret-bearer-token"
	httpRes, err := claude.Connect(ClientConnectOptions{
		Transport: "http",
		URL:       "http://127.0.0.1:8765/mcp",
		AuthToken: tok,
	})
	if err != nil {
		t.Fatalf("Connect http: %v", err)
	}
	if strings.Contains(httpRes.Preview, tok) {
		t.Errorf("Connect preview leaked Bearer token: %s", httpRes.Preview)
	}
	stHTTP, _ := claude.Status()
	if !stHTTP.Connected || stHTTP.Transport != "http" {
		t.Errorf("expected http status, got %+v", stHTTP)
	}

	// 4. Disconnect removes ONLY skrun, preserving existing-server and top-level theme.
	discRes, err := claude.Disconnect(false)
	if err != nil || !discRes.Changed {
		t.Fatalf("Disconnect: err=%v res=%+v", err, discRes)
	}
	rawAfterDisc, _ := os.ReadFile(claude.ConfigPath())
	var afterDisc map[string]any
	_ = json.Unmarshal(rawAfterDisc, &afterDisc)
	if afterDisc["theme"] != "dark" {
		t.Error("theme lost after disconnect")
	}
	discServers := afterDisc["mcpServers"].(map[string]any)
	if _, ok := discServers["existing-server"]; !ok {
		t.Error("existing-server lost after disconnect")
	}
	if _, ok := discServers["skrun"]; ok {
		t.Error("skrun entry still present after disconnect")
	}

	// 5. Corrupted JSON file refuses overwrite cleanly.
	if err := os.WriteFile(claude.ConfigPath(), []byte("{ broken json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := claude.Connect(ClientConnectOptions{}); !errors.Is(err, ErrCorruptedClientConfig) {
		t.Fatalf("expected ErrCorruptedClientConfig on broken JSON, got: %v", err)
	}
}

func TestTOMLClientConnector_CodexLosslessSectionEditAndDisconnect(t *testing.T) {
	home := t.TempDir()
	connectors, err := DefaultClientConnectors(home)
	if err != nil {
		t.Fatal(err)
	}
	codex, err := FindClientConnector(connectors, "codex")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(codex.ConfigPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	originalTOML := `# User Codex configuration
model = "gpt-5"

[mcp_servers.other]
command = "node"
args = ["other.js"]
`
	if err := os.WriteFile(codex.ConfigPath(), []byte(originalTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Connect over stdio and verify comments & other tables remain intact.
	res, err := codex.Connect(ClientConnectOptions{
		Transport: "stdio",
		Command:   `C:\Tools\skrun.exe`,
	})
	if err != nil {
		t.Fatalf("Codex Connect: %v", err)
	}
	if res.BackupPath == "" {
		t.Error("expected backup file on Codex connect")
	}
	afterBytes, _ := os.ReadFile(codex.ConfigPath())
	afterStr := string(afterBytes)
	if !strings.Contains(afterStr, "# User Codex configuration") || !strings.Contains(afterStr, `[mcp_servers.other]`) {
		t.Errorf("unrelated comments or tables lost:\n%s", afterStr)
	}
	if !strings.Contains(afterStr, `[mcp_servers.skrun]`) {
		t.Errorf("missing [mcp_servers.skrun] section:\n%s", afterStr)
	}

	st, err := codex.Status()
	if err != nil || !st.Connected || st.Transport != "stdio" || st.Detail != `C:\Tools\skrun.exe` {
		t.Errorf("unexpected Codex status: err=%v st=%+v", err, st)
	}

	// Re-connect over HTTP with token -> idempotently replaces [mcp_servers.skrun] without duplicating sections.
	if _, err := codex.Connect(ClientConnectOptions{
		Transport: "http",
		URL:       "http://127.0.0.1:8765/mcp",
		AuthToken: "codex-tok",
	}); err != nil {
		t.Fatalf("Codex Connect http: %v", err)
	}
	afterHTTP, _ := os.ReadFile(codex.ConfigPath())
	if strings.Count(string(afterHTTP), "[mcp_servers.skrun]") != 1 {
		t.Errorf("expected exactly 1 [mcp_servers.skrun] section, got:\n%s", string(afterHTTP))
	}
	if !strings.Contains(string(afterHTTP), "[mcp_servers.skrun.http_headers]") {
		t.Errorf("expected http_headers sub-table, got:\n%s", string(afterHTTP))
	}

	// Disconnect removes both [mcp_servers.skrun] and [mcp_servers.skrun.http_headers], preserving user sections.
	disc, err := codex.Disconnect(false)
	if err != nil || !disc.Changed {
		t.Fatalf("Codex Disconnect: err=%v res=%+v", err, disc)
	}
	afterDisc, _ := os.ReadFile(codex.ConfigPath())
	if strings.Contains(string(afterDisc), "mcp_servers.skrun") {
		t.Errorf("skrun TOML sections still present:\n%s", string(afterDisc))
	}
	if !strings.Contains(string(afterDisc), "# User Codex configuration") || !strings.Contains(string(afterDisc), "[mcp_servers.other]") {
		t.Errorf("user config lost after Codex disconnect:\n%s", string(afterDisc))
	}

	// Corrupted TOML header refuses overwrite.
	if err := os.WriteFile(codex.ConfigPath(), []byte("[broken_header\nfoo = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := codex.Connect(ClientConnectOptions{}); !errors.Is(err, ErrCorruptedClientConfig) {
		t.Fatalf("expected ErrCorruptedClientConfig on broken TOML, got: %v", err)
	}
}

func TestManager_PersistentClientSyncEnableAndDisable(t *testing.T) {
	ctx := context.Background()
	skrunHome := filepath.Join(t.TempDir(), ".skrun")
	agentsDir := filepath.Join(t.TempDir(), ".agents", "skills")
	claudeSkillsDir := filepath.Join(t.TempDir(), ".claude", "skills")

	mgr, err := NewManager(WithHomeDir(skrunHome), WithAgentsSkillsDir(agentsDir))
	if err != nil {
		t.Fatal(err)
	}

	mediaKitDir := filepath.Join("..", "..", "examples", "media-kit")
	if _, err := mgr.InstallFromPath(ctx, mediaKitDir, InstallOptions{}); err != nil {
		t.Fatalf("InstallFromPath: %v", err)
	}

	// Enable explicit Claude SKILL.md sync -> immediately syncs existing installed skills and persists config.json.
	synced, err := mgr.EnableClientSync(ctx, ClientClaude, "Claude Code", claudeSkillsDir, false)
	if err != nil {
		t.Fatalf("EnableClientSync: %v", err)
	}
	if len(synced) != 1 || synced[0].Client != ClientClaude {
		t.Fatalf("unexpected synced targets: %+v", synced)
	}
	claudeWF := filepath.Join(claudeSkillsDir, "media-kit", WorkflowFilename)
	if _, err := os.Stat(claudeWF); err != nil {
		t.Fatalf("expected SKILL.md synced to %q: %v", claudeWF, err)
	}

	// Reloading a fresh Manager picks up persisted sync_clients from config.json automatically.
	mgr2, err := NewManager(WithHomeDir(skrunHome), WithAgentsSkillsDir(agentsDir))
	if err != nil {
		t.Fatalf("reload Manager: %v", err)
	}
	if !mgr2.IsClientSyncEnabled(ClientClaude) {
		t.Error("expected reloaded Manager to have claude sync enabled from config.json")
	}

	// DisableClientSync cleans up skrun-managed files and removes claude from config.json.
	if err := mgr2.DisableClientSync(ctx, ClientClaude); err != nil {
		t.Fatalf("DisableClientSync: %v", err)
	}
	if mgr2.IsClientSyncEnabled(ClientClaude) {
		t.Error("expected claude sync disabled after DisableClientSync")
	}
	if _, err := os.Stat(claudeWF); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected managed claude SKILL.md cleaned up, err=%v", err)
	}
}

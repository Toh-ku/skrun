package registry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLocalTapRegistry_ExamplesMediaKit(t *testing.T) {
	ctx := context.Background()
	examplesRoot := filepath.Join("..", "..", "examples")
	reg := NewLocalTapRegistry(examplesRoot)

	names, err := reg.List(ctx)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if !slices.Contains(names, "media-kit") || !slices.Contains(names, "filesystem-mcp") {
		t.Errorf("List() = %v, want to include media-kit and filesystem-mcp", names)
	}
	if !slices.IsSorted(names) {
		t.Errorf("List() = %v, want sorted order", names)
	}

	// Fetch by logical name from tap root.
	pkg, err := reg.Fetch(ctx, "media-kit")
	if err != nil {
		t.Fatalf("Fetch by name failed: %v", err)
	}
	if pkg.Spec.Name != "media-kit" {
		t.Errorf("Spec.Name = %q, want media-kit", pkg.Spec.Name)
	}
	if !strings.Contains(pkg.Workflow, "Media Kit Workflow") {
		t.Errorf("unexpected workflow content: %q", pkg.Workflow)
	}

	// Fetch by direct local directory path.
	pkgByPath, err := reg.Fetch(ctx, filepath.Join(examplesRoot, "media-kit"))
	if err != nil {
		t.Fatalf("Fetch by path failed: %v", err)
	}
	if pkgByPath.Spec.Name != "media-kit" {
		t.Errorf("Spec.Name = %q, want media-kit", pkgByPath.Spec.Name)
	}

	// Reject path traversal names.
	if _, err := reg.Fetch(ctx, ".."); err == nil {
		t.Error("expected error for traversal skill name, got nil")
	}
}

func TestLoadPackageFromDir_RequiresNonEmptyWorkflow(t *testing.T) {
	dir := t.TempDir()
	manifest := `
name: minimal
image: alpine:3.20
tools:
  - name: ping
    command: ["echo", "pong"]
`
	if err := os.WriteFile(filepath.Join(dir, ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// Missing SKILL.md must fail.
	if _, err := LoadPackageFromDir(dir); err == nil {
		t.Fatal("expected error when SKILL.md is missing, got nil")
	}

	// Blank SKILL.md must fail.
	if err := os.WriteFile(filepath.Join(dir, WorkflowFilename), []byte("   \n\t "), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPackageFromDir(dir); err == nil {
		t.Fatal("expected error when SKILL.md is blank, got nil")
	}
}

func TestManager_InstallUpdateAndUninstallLifecycle(t *testing.T) {
	ctx := context.Background()
	skrunHome := filepath.Join(t.TempDir(), ".skrun")
	agentsSkillsDir := filepath.Join(t.TempDir(), ".agents", "skills")

	// Pre-create an unrelated native skill in ~/.agents/skills to verify zero interference.
	nativeDir := filepath.Join(agentsSkillsDir, "existing-user-skill")
	if err := os.MkdirAll(nativeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nativeWorkflow := filepath.Join(nativeDir, WorkflowFilename)
	if err := os.WriteFile(nativeWorkflow, []byte("# My Native Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(
		WithHomeDir(skrunHome),
		WithAgentsSkillsDir(agentsSkillsDir),
	)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// CheckClients detects the ~/.agents/skills target.
	clients := mgr.CheckClients()
	if len(clients) != 1 || clients[0].ID != ClientAgents || !clients[0].Exists {
		t.Fatalf("unexpected client status: %+v", clients)
	}

	// 1. Install examples/media-kit.
	mediaKitDir := filepath.Join("..", "..", "examples", "media-kit")
	installed, err := mgr.InstallFromPath(ctx, mediaKitDir, InstallOptions{})
	if err != nil {
		t.Fatalf("InstallFromPath failed: %v", err)
	}

	wantSyncedPath := filepath.Join(agentsSkillsDir, "media-kit", WorkflowFilename)
	if len(installed.Meta.SyncedTargets) != 1 || installed.Meta.SyncedTargets[0].Path != wantSyncedPath {
		t.Fatalf("unexpected synced targets: %+v", installed.Meta.SyncedTargets)
	}

	syncedBytes, err := os.ReadFile(wantSyncedPath)
	if err != nil {
		t.Fatalf("read synced SKILL.md: %v", err)
	}
	if string(syncedBytes) != installed.Package.Workflow {
		t.Errorf("synced SKILL.md content mismatch")
	}

	// Verify local state store persisted manifest, workflow, and metadata.
	got, err := mgr.GetInstalled(ctx, "media-kit")
	if err != nil {
		t.Fatalf("GetInstalled failed: %v", err)
	}
	if got.Package.Spec.Name != "media-kit" || got.Meta.Version != "1.0.0" {
		t.Errorf("unexpected installed record: %+v", got.Meta)
	}

	all, err := mgr.ListInstalled(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("ListInstalled = %d, err = %v; want 1", len(all), err)
	}

	// 2. Re-install / update SKILL.md content without --force (managed marker permits update).
	updatedPkg := &SkillPackage{
		Spec:     installed.Package.Spec,
		Workflow: "# Updated Media Kit Workflow\n",
		RawSpec:  installed.Package.RawSpec,
		Source:   installed.Package.Source,
	}
	if _, err := mgr.Install(ctx, updatedPkg, InstallOptions{}); err != nil {
		t.Fatalf("re-install update failed: %v", err)
	}
	syncedBytes, err = os.ReadFile(wantSyncedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(syncedBytes) != "# Updated Media Kit Workflow\n" {
		t.Errorf("synced SKILL.md was not updated: %q", string(syncedBytes))
	}

	// 3. Uninstall removes skrun-managed files & local state without touching sibling native skills.
	if err := mgr.Uninstall(ctx, "media-kit"); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agentsSkillsDir, "media-kit")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected synced media-kit dir to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(skrunHome, "skills", "media-kit")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected local state dir to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(nativeWorkflow); err != nil {
		t.Errorf("unrelated native skill must remain untouched: %v", err)
	}

	// 4. Second uninstall reports ErrSkillNotInstalled.
	if err := mgr.Uninstall(ctx, "media-kit"); !errors.Is(err, ErrSkillNotInstalled) {
		t.Errorf("expected ErrSkillNotInstalled, got %v", err)
	}
}

func TestManager_OwnershipProtection(t *testing.T) {
	ctx := context.Background()
	skrunHome := filepath.Join(t.TempDir(), ".skrun")
	agentsSkillsDir := filepath.Join(t.TempDir(), ".agents", "skills")

	// Pre-populate an unmanaged skill with the same name "media-kit" in ~/.agents/skills.
	conflictDir := filepath.Join(agentsSkillsDir, "media-kit")
	if err := os.MkdirAll(conflictDir, 0o755); err != nil {
		t.Fatal(err)
	}
	conflictWorkflow := filepath.Join(conflictDir, WorkflowFilename)
	const originalUserContent = "# Hand-written media-kit skill\n"
	if err := os.WriteFile(conflictWorkflow, []byte(originalUserContent), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(
		WithHomeDir(skrunHome),
		WithAgentsSkillsDir(agentsSkillsDir),
	)
	if err != nil {
		t.Fatal(err)
	}

	mediaKitDir := filepath.Join("..", "..", "examples", "media-kit")

	// Install without Force must fail and leave both user SKILL.md and skrun store untouched.
	if _, err := mgr.InstallFromPath(ctx, mediaKitDir, InstallOptions{Force: false}); !errors.Is(err, ErrUnmanagedSkillExists) {
		t.Fatalf("expected ErrUnmanagedSkillExists, got %v", err)
	}
	gotUserContent, err := os.ReadFile(conflictWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotUserContent) != originalUserContent {
		t.Errorf("unmanaged SKILL.md was modified: got %q", string(gotUserContent))
	}
	if _, err := os.Stat(filepath.Join(skrunHome, "skills", "media-kit")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed install must not leave partial state in skrun store: %v", err)
	}

	// Install with Force=true takes ownership cleanly.
	if _, err := mgr.InstallFromPath(ctx, mediaKitDir, InstallOptions{Force: true}); err != nil {
		t.Fatalf("Install with Force=true failed: %v", err)
	}

	// Extra user file placed inside synced directory must survive Uninstall.
	extraNote := filepath.Join(conflictDir, "notes.txt")
	if err := os.WriteFile(extraNote, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Uninstall(ctx, "media-kit"); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if _, err := os.Stat(conflictWorkflow); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected SKILL.md to be removed on uninstall, err = %v", err)
	}
	if _, err := os.Stat(extraNote); err != nil {
		t.Errorf("expected unrelated user file notes.txt to be preserved: %v", err)
	}
}

func TestDefaultDirectories(t *testing.T) {
	customHome := filepath.Join(t.TempDir(), "custom-skrun")
	t.Setenv("SKRUN_HOME", customHome)
	gotHome, err := DefaultHomeDir()
	if err != nil {
		t.Fatalf("DefaultHomeDir failed: %v", err)
	}
	if gotHome != customHome {
		t.Errorf("DefaultHomeDir() = %q, want %q", gotHome, customHome)
	}

	customAgents := filepath.Join(t.TempDir(), "custom-agents-skills")
	t.Setenv("SKRUN_AGENTS_SKILLS_DIR", customAgents)
	gotAgents, err := DefaultAgentsSkillsDir()
	if err != nil {
		t.Fatalf("DefaultAgentsSkillsDir failed: %v", err)
	}
	if gotAgents != customAgents {
		t.Errorf("DefaultAgentsSkillsDir() = %q, want %q", gotAgents, customAgents)
	}

	// Unset override resolves under OS home directory ending in .agents/skills.
	t.Setenv("SKRUN_AGENTS_SKILLS_DIR", "")
	defaultAgents, err := DefaultAgentsSkillsDir()
	if err != nil {
		t.Fatalf("DefaultAgentsSkillsDir fallback failed: %v", err)
	}
	wantSuffix := filepath.Join(".agents", "skills")
	if !strings.HasSuffix(defaultAgents, wantSuffix) {
		t.Errorf("DefaultAgentsSkillsDir() = %q, want suffix %q", defaultAgents, wantSuffix)
	}
}

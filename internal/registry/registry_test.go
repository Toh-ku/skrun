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
	if !slices.Contains(names, "media-kit") {
		t.Errorf("List() = %v, want to include media-kit", names)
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
entrypoints:
  - echo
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

func TestManager_FullDocsSyncUpgradeCleanupAndExclusions(t *testing.T) {
	ctx := context.Background()
	skrunHome := filepath.Join(t.TempDir(), ".skrun")
	agentsSkillsDir := filepath.Join(t.TempDir(), ".agents", "skills")
	srcDir := filepath.Join(t.TempDir(), "motion-kit")

	// Build a multi-doc skill package with allowed (references/, assets/) and disallowed (scripts/, bin/, Dockerfile) files.
	writeTestFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeTestFile("skill.yaml", `
name: motion-kit
version: 1.0.0
image: alpine:3.20
entrypoints:
  - om
`)
	writeTestFile("SKILL.md", "# Motion Kit\nRead references/director.md.\n")
	writeTestFile("references/director.md", "# Director Guide\n")
	writeTestFile("references/library/kinetic.md", "# Kinetic Grammar\n")
	writeTestFile("assets/palette.txt", "#ff0000\n")
	writeTestFile("scripts/host-helper.sh", "#!/bin/sh\necho never-sync\n")
	writeTestFile("bin/om", "#!/bin/sh\necho never-sync\n")
	writeTestFile("Dockerfile", "FROM alpine:3.20\n")

	mgr, err := NewManager(
		WithHomeDir(skrunHome),
		WithAgentsSkillsDir(agentsSkillsDir),
	)
	if err != nil {
		t.Fatal(err)
	}

	installed, err := mgr.InstallFromPath(ctx, srcDir, InstallOptions{})
	if err != nil {
		t.Fatalf("InstallFromPath failed: %v", err)
	}
	if len(installed.Package.Docs) != 3 {
		t.Fatalf("len(Docs) = %d, want 3 (%+v)", len(installed.Package.Docs), installed.Package.Docs)
	}

	syncedRoot := filepath.Join(agentsSkillsDir, "motion-kit")
	for _, wantRel := range []string{
		"SKILL.md",
		"references/director.md",
		"references/library/kinetic.md",
		"assets/palette.txt",
	} {
		if _, err := os.Stat(filepath.Join(syncedRoot, filepath.FromSlash(wantRel))); err != nil {
			t.Errorf("expected synced doc %q to exist: %v", wantRel, err)
		}
	}
	// Non-whitelisted files must NEVER be synced to ~/.agents/skills.
	for _, forbidden := range []string{"skill.yaml", "Dockerfile", "scripts/host-helper.sh", "bin/om"} {
		if _, err := os.Stat(filepath.Join(syncedRoot, filepath.FromSlash(forbidden))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("disallowed file %q must not be synced to client dir", forbidden)
		}
	}

	// Verify local state store persists docs too (so GetInstalled / EnableClientSync work offline).
	reloaded, err := mgr.GetInstalled(ctx, "motion-kit")
	if err != nil {
		t.Fatalf("GetInstalled failed: %v", err)
	}
	if len(reloaded.Package.Docs) != 3 {
		t.Errorf("reloaded Docs len = %d, want 3", len(reloaded.Package.Docs))
	}

	// Place an extra user-authored file inside syncedRoot to verify upgrade/uninstall never deletes it.
	userNote := filepath.Join(syncedRoot, "my-notes.md")
	if err := os.WriteFile(userNote, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Upgrade: remove references/library/kinetic.md and add references/rhythm.md.
	if err := os.Remove(filepath.Join(srcDir, "references", "library", "kinetic.md")); err != nil {
		t.Fatal(err)
	}
	writeTestFile("references/rhythm.md", "# Rhythm Guide\n")

	if _, err := mgr.InstallFromPath(ctx, srcDir, InstallOptions{}); err != nil {
		t.Fatalf("upgrade InstallFromPath failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(syncedRoot, "references", "rhythm.md")); err != nil {
		t.Errorf("expected new doc references/rhythm.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(syncedRoot, "references", "library", "kinetic.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected stale doc references/library/kinetic.md to be removed on upgrade")
	}
	if _, err := os.Stat(filepath.Join(syncedRoot, "references", "library")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected empty subdir references/library to be pruned on upgrade")
	}
	if _, err := os.Stat(userNote); err != nil {
		t.Errorf("expected user note to survive upgrade: %v", err)
	}

	// Uninstall cleans all managed files and empty subdirs, preserving userNote.
	if err := mgr.Uninstall(ctx, "motion-kit"); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	for _, removed := range []string{"SKILL.md", "references/director.md", "references/rhythm.md", "assets/palette.txt", ".skrun-managed", "references", "assets"} {
		if _, err := os.Stat(filepath.Join(syncedRoot, filepath.FromSlash(removed))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %q to be cleaned on uninstall", removed)
		}
	}
	if _, err := os.Stat(userNote); err != nil {
		t.Errorf("expected user note to survive uninstall: %v", err)
	}
}

func TestSyncer_LegacyManagedMarkerCompatibility(t *testing.T) {
	agentsDir := filepath.Join(t.TempDir(), ".agents", "skills")
	skillDir := filepath.Join(agentsDir, "legacy-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, WorkflowFilename), []byte("# Old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Legacy 2-line .skrun-managed marker without file= lines.
	if err := os.WriteFile(filepath.Join(skillDir, managedMarkerFilename), []byte("managed-by=skrun\nskill=legacy-skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	syncer, err := NewAgentsClientSyncer(agentsDir)
	if err != nil {
		t.Fatal(err)
	}

	// Upgrade succeeds without --force and adds references/.
	if _, err := syncer.SyncSkill("legacy-skill", "# New\n", []SkillDocFile{
		{RelPath: "references/guide.md", Content: []byte("# Guide\n")},
	}, false); err != nil {
		t.Fatalf("SyncSkill upgrade over legacy marker failed: %v", err)
	}
	if err := syncer.UnsyncSkill("legacy-skill"); err != nil {
		t.Fatalf("UnsyncSkill failed: %v", err)
	}
	if _, err := os.Stat(skillDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected legacy-skill directory to be completely removed, err=%v", err)
	}
}

func TestSyncer_RejectsInvalidDocPaths(t *testing.T) {
	syncer, err := NewAgentsClientSyncer(filepath.Join(t.TempDir(), ".agents", "skills"))
	if err != nil {
		t.Fatal(err)
	}
	badPaths := []string{
		"../escape.md",
		"references/../escape.md",
		"scripts/run.sh",
		"bin/om",
		"/etc/passwd",
		"references\\win.md",
	}
	for _, p := range badPaths {
		if _, err := syncer.SyncSkill("demo", "# Demo\n", []SkillDocFile{{RelPath: p, Content: []byte("x")}}, true); err == nil {
			t.Errorf("expected error for invalid doc path %q, got nil", p)
		}
	}
}

type stubRecordingSyncer struct {
	id       ClientID
	failNext bool
	workflow string
	docs     []SkillDocFile
}

func (s *stubRecordingSyncer) ID() ClientID        { return s.id }
func (s *stubRecordingSyncer) DisplayName() string { return string(s.id) }
func (s *stubRecordingSyncer) SkillsDir() string   { return "/stub" }
func (s *stubRecordingSyncer) Detect() ClientStatus {
	return ClientStatus{ID: s.id, DisplayName: string(s.id), SkillsDir: "/stub", Exists: true}
}
func (s *stubRecordingSyncer) SyncSkill(skillName, workflow string, docs []SkillDocFile, force bool) (string, error) {
	if s.failNext {
		s.failNext = false
		return "", errors.New("simulated sync failure")
	}
	s.workflow = workflow
	s.docs = append([]SkillDocFile(nil), docs...)
	return "/stub/" + skillName + "/SKILL.md", nil
}
func (s *stubRecordingSyncer) UnsyncSkill(skillName string) error {
	s.workflow = ""
	s.docs = nil
	return nil
}

func TestManager_UpgradeFailureRollsBackSyncersAndPreservesStore(t *testing.T) {
	ctx := context.Background()
	skrunHome := filepath.Join(t.TempDir(), ".skrun")
	agentsDir := filepath.Join(t.TempDir(), ".agents", "skills")

	realSyncer, err := NewAgentsClientSyncer(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	secondSyncer := &stubRecordingSyncer{id: ClientID("stub")}

	mgr, err := NewManager(
		WithHomeDir(skrunHome),
		WithSyncers(realSyncer, secondSyncer),
	)
	if err != nil {
		t.Fatal(err)
	}

	mediaKitDir := filepath.Join("..", "..", "examples", "media-kit")
	basePkg, err := LoadPackageFromDir(mediaKitDir)
	if err != nil {
		t.Fatal(err)
	}
	v1Pkg := &SkillPackage{
		Spec:     basePkg.Spec,
		Workflow: "# Media Kit v1\n",
		Docs:     []SkillDocFile{{RelPath: "references/v1.md", Content: []byte("v1-doc")}},
		RawSpec:  basePkg.RawSpec,
		Source:   basePkg.Source,
	}
	if _, err := mgr.Install(ctx, v1Pkg, InstallOptions{}); err != nil {
		t.Fatalf("v1 install failed: %v", err)
	}

	// Case 1: second syncer fails during upgrade -> first syncer rolls back to v1 and store keeps v1.
	secondSyncer.failNext = true
	v2Pkg := &SkillPackage{
		Spec:     basePkg.Spec,
		Workflow: "# Media Kit v2\n",
		Docs:     []SkillDocFile{{RelPath: "references/v2.md", Content: []byte("v2-doc")}},
		RawSpec:  basePkg.RawSpec,
		Source:   basePkg.Source,
	}
	if _, err := mgr.Install(ctx, v2Pkg, InstallOptions{}); err == nil {
		t.Fatal("expected upgrade error when second syncer fails, got nil")
	}

	syncedWF, err := os.ReadFile(filepath.Join(agentsDir, "media-kit", WorkflowFilename))
	if err != nil {
		t.Fatalf("read synced SKILL.md after rollback: %v", err)
	}
	if string(syncedWF) != "# Media Kit v1\n" {
		t.Errorf("synced SKILL.md = %q, want v1 rolled back", string(syncedWF))
	}
	if _, err := os.Stat(filepath.Join(agentsDir, "media-kit", "references", "v1.md")); err != nil {
		t.Errorf("expected references/v1.md restored after rollback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agentsDir, "media-kit", "references", "v2.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected references/v2.md cleaned up after rollback")
	}

	// Case 2: persistence fails during staging (invalid doc path bypassing a lenient syncer) ->
	// both syncer and local store stay on v1.
	lenientSyncer := &stubRecordingSyncer{id: ClientID("lenient")}
	mgr2, err := NewManager(
		WithHomeDir(filepath.Join(t.TempDir(), ".skrun")),
		WithSyncers(lenientSyncer),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr2.Install(ctx, v1Pkg, InstallOptions{}); err != nil {
		t.Fatalf("v1 install on mgr2 failed: %v", err)
	}
	badUpgrade := &SkillPackage{
		Spec:     basePkg.Spec,
		Workflow: "# Media Kit broken\n",
		Docs:     []SkillDocFile{{RelPath: "../escape.md", Content: []byte("evil")}},
		RawSpec:  basePkg.RawSpec,
		Source:   basePkg.Source,
	}
	if _, err := mgr2.Install(ctx, badUpgrade, InstallOptions{}); err == nil {
		t.Fatal("expected staging failure for invalid doc path, got nil")
	}
	if lenientSyncer.workflow != "# Media Kit v1\n" {
		t.Errorf("lenientSyncer workflow = %q, want rolled back v1", lenientSyncer.workflow)
	}
	stored, err := mgr2.GetInstalled(ctx, "media-kit")
	if err != nil {
		t.Fatalf("GetInstalled after failed upgrade: %v", err)
	}
	if stored.Package.Workflow != "# Media Kit v1\n" {
		t.Errorf("stored workflow = %q, want intact v1", stored.Package.Workflow)
	}
}

package registry

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type stubGitClient struct {
	version    string
	cloneFn    func(repoURL, destDir, branch string) (string, string, error)
	updateFn   func(repoDir, branch string) (string, error)
	cloneCalls int
}

func (s *stubGitClient) CheckInstalled(ctx context.Context) (string, error) {
	if s.version == "" {
		return "git version 2.47.0", nil
	}
	return s.version, nil
}

func (s *stubGitClient) Clone(ctx context.Context, repoURL, destDir, branch string) (string, string, error) {
	s.cloneCalls++
	if s.cloneFn != nil {
		return s.cloneFn(repoURL, destDir, branch)
	}
	return "abc1234", "main", nil
}

func (s *stubGitClient) Update(ctx context.Context, repoDir, branch string) (string, error) {
	if s.updateFn != nil {
		return s.updateFn(repoDir, branch)
	}
	return "def5678", nil
}

func writeSampleTapSkill(t *testing.T, rootDir, skillName, desc string) {
	t.Helper()
	skillDir := filepath.Join(rootDir, skillName)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "name: " + skillName + "\nversion: 1.0.0\ndescription: " + desc + "\nimage: alpine:3.20\ntools:\n  - name: ping\n    command: [\"echo\", \"ok\"]\n"
	if err := os.WriteFile(filepath.Join(skillDir, ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, WorkflowFilename), []byte("# "+skillName+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestValidateTapURLAndName(t *testing.T) {
	validURLs := []string{
		"https://github.com/Toh-ku/skrun-tap.git",
		"ssh://git@github.com/Toh-ku/skrun-tap.git",
		"git@github.com:Toh-ku/skrun-tap.git",
	}
	for _, u := range validURLs {
		if err := ValidateTapURL(u, false); err != nil {
			t.Errorf("expected valid URL %q, got error: %v", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"http://insecure.example.com/repo.git",
		"file:///etc/passwd",
		"ext::sh -c id",
		"-u/bin/sh",
		"https://example.com/repo with space.git",
	}
	for _, u := range invalidURLs {
		if err := ValidateTapURL(u, false); err == nil {
			t.Errorf("expected invalid URL %q to be rejected", u)
		}
	}

	for _, badName := range []string{"", "../evil", "bad/name", "bad__tap", "UPPER"} {
		if err := ValidateTapName(badName); err == nil {
			t.Errorf("expected invalid tap name %q to be rejected", badName)
		}
	}

	// Verify ExecGitClient enforces hardened anti-RCE config flags by default.
	gc := NewExecGitClient(false)
	joinedArgs := strings.Join(gc.hardenedPrefixArgs(), " ")
	for _, want := range []string{
		"core.hooksPath=" + os.DevNull,
		"core.symlinks=false",
		"protocol.allow=never",
		"protocol.https.allow=always",
		"protocol.ssh.allow=always",
		"protocol.file.allow=never",
	} {
		if !strings.Contains(joinedArgs, want) {
			t.Errorf("hardenedPrefixArgs missing %q: %s", want, joinedArgs)
		}
	}
}

func TestTapManager_AddListSearchUpdateResolveAndAmbiguityDefense(t *testing.T) {
	ctx := context.Background()
	homeDir := filepath.Join(t.TempDir(), ".skrun")

	gitStub := &stubGitClient{
		cloneFn: func(repoURL, destDir, branch string) (string, string, error) {
			if strings.Contains(repoURL, "official") {
				// Standard skills/ layout.
				writeSampleTapSkill(t, filepath.Join(destDir, "skills"), "media-kit", "FFmpeg video toolkit")
				writeSampleTapSkill(t, filepath.Join(destDir, "skills"), "shared-tool", "Official shared tool")
				return "111aaaa", "main", nil
			}
			// Root-level fallback layout.
			writeSampleTapSkill(t, destDir, "shared-tool", "Community shared tool")
			writeSampleTapSkill(t, destDir, "sec-scan", "Security scanner")
			return "222bbbb", "main", nil
		},
		updateFn: func(repoDir, branch string) (string, error) {
			if strings.HasSuffix(repoDir, "official") {
				writeSampleTapSkill(t, filepath.Join(repoDir, "skills"), "new-skill", "Freshly added skill")
				return "333cccc", nil
			}
			return "222bbbb", nil
		},
	}

	tm, err := NewTapManager(WithTapHomeDir(homeDir), WithGitClient(gitStub))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Add two remote taps.
	info1, err := tm.Add(ctx, "official", "https://github.com/Toh-ku/skrun-official-tap.git", "")
	if err != nil {
		t.Fatalf("Add official: %v", err)
	}
	if info1.SkillCount != 2 || info1.Commit != "111aaaa" {
		t.Errorf("unexpected official TapInfo: %+v", info1)
	}

	// Duplicate tap name rejected cleanly.
	if _, err := tm.Add(ctx, "official", "https://github.com/Toh-ku/other.git", ""); !errors.Is(err, ErrTapAlreadyExists) {
		t.Fatalf("expected ErrTapAlreadyExists, got %v", err)
	}

	if _, err := tm.Add(ctx, "community", "git@github.com:example/community-tap.git", "main"); err != nil {
		t.Fatalf("Add community: %v", err)
	}

	// 2. Search across taps.
	found, err := tm.Search(ctx, "ffmpeg")
	if err != nil || len(found) != 1 || found[0].Tap != "official" || found[0].Name != "media-kit" {
		t.Fatalf("Search ffmpeg: err=%v found=%+v", err, found)
	}

	// 3. ResolveSkill: unambiguous bare name works, qualified name works, ambiguous bare name fails closed!
	pkg, src, err := tm.ResolveSkill(ctx, "sec-scan", "")
	if err != nil || pkg.Spec.Name != "sec-scan" || src != "tap:community/sec-scan@222bbbb" {
		t.Fatalf("ResolveSkill bare sec-scan: err=%v src=%q", err, src)
	}

	if _, _, err := tm.ResolveSkill(ctx, "shared-tool", ""); !errors.Is(err, ErrAmbiguousSkill) {
		t.Fatalf("expected ErrAmbiguousSkill for duplicate skill across taps, got: %v", err)
	}

	pkgQual, srcQual, err := tm.ResolveSkill(ctx, "official/shared-tool", "")
	if err != nil || pkgQual.Spec.Description != "Official shared tool" || srcQual != "tap:official/shared-tool@111aaaa" {
		t.Fatalf("ResolveSkill official/shared-tool: err=%v pkg=%+v src=%q", err, pkgQual, srcQual)
	}

	// 4. Update picks up new commits & skills.
	updates, err := tm.Update(ctx, "")
	if err != nil || len(updates) != 2 {
		t.Fatalf("Update all: err=%v results=%+v", err, updates)
	}
	foundNew, err := tm.Search(ctx, "freshly")
	if err != nil || len(foundNew) != 1 || foundNew[0].Name != "new-skill" {
		t.Fatalf("expected new-skill after update, err=%v found=%+v", err, foundNew)
	}

	// 5. Remove deletes cache and config entry.
	if err := tm.Remove(ctx, "community"); err != nil {
		t.Fatalf("Remove community: %v", err)
	}
	list, err := tm.List(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "official" {
		t.Fatalf("unexpected taps after remove: err=%v list=%+v", err, list)
	}
}

func TestExecGitClient_LocalRepoCloneAndUpdate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git executable not available in PATH")
	}

	ctx := context.Background()
	originDir := t.TempDir()
	t.Cleanup(func() { _ = removeAllWritable(originDir) })
	runLocalGit(t, originDir, "init", "-b", "main")
	runLocalGit(t, originDir, "config", "user.name", "skrun-test")
	runLocalGit(t, originDir, "config", "user.email", "test@skrun.local")

	writeSampleTapSkill(t, filepath.Join(originDir, "skills"), "alpha-kit", "Alpha v1")
	runLocalGit(t, originDir, "add", ".")
	runLocalGit(t, originDir, "commit", "-m", "initial tap")

	homeDir := filepath.Join(t.TempDir(), ".skrun")
	t.Cleanup(func() { _ = removeAllWritable(homeDir) })
	tm, err := NewTapManager(WithTapHomeDir(homeDir), WithAllowLocalTapURLs(true))
	if err != nil {
		t.Fatal(err)
	}

	originURI := "file:///" + strings.TrimPrefix(filepath.ToSlash(originDir), "/")
	info, err := tm.Add(ctx, "localtest", originURI, "main")
	if err != nil {
		if strings.Contains(err.Error(), "NtCreateDirectoryObject") {
			t.Skipf("skipping real git clone in restricted Windows MSYS2 sandbox: %v", err)
		}
		t.Fatalf("TapManager.Add with real ExecGitClient: %v", err)
	}
	if info.SkillCount != 1 || info.Commit == "" {
		t.Fatalf("unexpected TapInfo from real git clone: %+v", info)
	}

	// Push a second commit to originDir and verify TapManager.Update advances HEAD.
	writeSampleTapSkill(t, filepath.Join(originDir, "skills"), "beta-kit", "Beta v1")
	runLocalGit(t, originDir, "add", ".")
	runLocalGit(t, originDir, "commit", "-m", "add beta-kit")

	updates, err := tm.Update(ctx, "localtest")
	if err != nil || len(updates) != 1 {
		t.Fatalf("TapManager.Update with real ExecGitClient: err=%v updates=%+v", err, updates)
	}
	if !updates[0].Changed || updates[0].SkillCount != 2 {
		t.Errorf("expected changed update with 2 skills, got %+v", updates[0])
	}

	// Verify Remove cleans up read-only .git/objects files cleanly on Windows too.
	if err := tm.Remove(ctx, "localtest"); err != nil {
		t.Fatalf("TapManager.Remove with real git repo: %v", err)
	}
}

func runLocalGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

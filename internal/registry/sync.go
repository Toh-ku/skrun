package registry

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// ClientID identifies a local AI agent skill sync target.
type ClientID string

const (
	// ClientAgents represents the cross-agent shared skills directory (~/.agents/skills)
	// standardized in ADR-0005.
	ClientAgents ClientID = "agents"

	// managedMarkerFilename marks a synced skill folder as owned by skrun so
	// install/uninstall never clobbers or deletes manually authored user skills.
	managedMarkerFilename = ".skrun-managed"
)

var (
	// ErrUnmanagedSkillExists is returned when a target SKILL.md already exists in
	// the sync directory without skrun's ownership marker and Force is false.
	ErrUnmanagedSkillExists = errors.New("existing SKILL.md is not managed by skrun")
)

// ClientStatus reports diagnostic readiness for a sync target (used by `skrun doctor`).
type ClientStatus struct {
	ID          ClientID `json:"id"`
	DisplayName string   `json:"display_name"`
	SkillsDir   string   `json:"skills_dir"`
	Exists      bool     `json:"exists"`
}

// SyncedTarget records where a skill's SKILL.md was synced.
type SyncedTarget struct {
	Client ClientID `json:"client"`
	Path   string   `json:"path"`
}

// ClientSyncer synchronizes and removes SKILL.md workflow and static doc assets
// (references/, assets/) for a local agent root per ADR-0005 and ADR-0017.
type ClientSyncer interface {
	ID() ClientID
	DisplayName() string
	SkillsDir() string
	Detect() ClientStatus
	SyncSkill(skillName, workflow string, docs []SkillDocFile, force bool) (string, error)
	UnsyncSkill(skillName string) error
}

// DirClientSyncer syncs skills into `<skillsDir>/<skill-name>/SKILL.md` with ownership tracking.
type DirClientSyncer struct {
	id          ClientID
	displayName string
	skillsDir   string
}

// DefaultAgentsSkillsDir returns `~/.agents/skills` (overridable via SKRUN_AGENTS_SKILLS_DIR).
func DefaultAgentsSkillsDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("SKRUN_AGENTS_SKILLS_DIR")); custom != "" {
		return filepath.Abs(custom)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	return filepath.Join(home, ".agents", "skills"), nil
}

// NewAgentsClientSyncer constructs the default cross-agent shared syncer (~/.agents/skills).
// If skillsDir is empty, DefaultAgentsSkillsDir() is used.
func NewAgentsClientSyncer(skillsDir string) (*DirClientSyncer, error) {
	dir := strings.TrimSpace(skillsDir)
	if dir == "" {
		var err error
		dir, err = DefaultAgentsSkillsDir()
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		dir, err = filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("resolve agents skills dir %q: %w", skillsDir, err)
		}
	}
	return &DirClientSyncer{
		id:          ClientAgents,
		displayName: "Cross-Agent Shared Skills (~/.agents/skills)",
		skillsDir:   filepath.Clean(dir),
	}, nil
}

// NewDirClientSyncer creates a syncer for an arbitrary client directory (extensibility hook).
func NewDirClientSyncer(id ClientID, displayName, skillsDir string) (*DirClientSyncer, error) {
	if strings.TrimSpace(string(id)) == "" {
		return nil, errors.New("client id is required")
	}
	if strings.TrimSpace(skillsDir) == "" {
		return nil, errors.New("client skills directory is required")
	}
	absDir, err := filepath.Abs(skillsDir)
	if err != nil {
		return nil, fmt.Errorf("resolve client skills dir %q: %w", skillsDir, err)
	}
	return &DirClientSyncer{
		id:          id,
		displayName: displayName,
		skillsDir:   filepath.Clean(absDir),
	}, nil
}

func (s *DirClientSyncer) ID() ClientID        { return s.id }
func (s *DirClientSyncer) DisplayName() string { return s.displayName }
func (s *DirClientSyncer) SkillsDir() string   { return s.skillsDir }

// Detect inspects whether the target skills directory currently exists on disk.
func (s *DirClientSyncer) Detect() ClientStatus {
	info, err := os.Stat(s.skillsDir)
	return ClientStatus{
		ID:          s.id,
		DisplayName: s.displayName,
		SkillsDir:   s.skillsDir,
		Exists:      err == nil && info.IsDir(),
	}
}

// SyncSkill writes `<skillsDir>/<skillName>/SKILL.md` and optional static doc assets
// (`references/`, `assets/`) with mode 0644 together with a `.skrun-managed` manifest
// (ADR-0005, ADR-0017). It refuses to overwrite existing unmanaged files unless force is true,
// and cleans up stale managed files removed during upgrades.
func (s *DirClientSyncer) SyncSkill(skillName, workflow string, docs []SkillDocFile, force bool) (string, error) {
	skillDir, err := s.resolveSkillDir(skillName)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(workflow) == "" {
		return "", fmt.Errorf("workflow content for skill %q must not be empty", skillName)
	}

	// Validate and deduplicate requested doc asset paths up front before touching disk.
	sortedDocs := make([]SkillDocFile, 0, len(docs))
	seenDocs := make(map[string]struct{}, len(docs))
	for _, doc := range docs {
		if err := validateDocRelPath(doc.RelPath); err != nil {
			return "", fmt.Errorf("skill %q doc asset: %w", skillName, err)
		}
		if _, dup := seenDocs[doc.RelPath]; dup {
			return "", fmt.Errorf("skill %q has duplicate doc asset %q", skillName, doc.RelPath)
		}
		seenDocs[doc.RelPath] = struct{}{}
		sortedDocs = append(sortedDocs, doc)
	}
	sort.Slice(sortedDocs, func(i, j int) bool {
		return sortedDocs[i].RelPath < sortedDocs[j].RelPath
	})

	workflowPath := filepath.Join(skillDir, WorkflowFilename)
	markerPath := filepath.Join(skillDir, managedMarkerFilename)

	// Reject symlinked skillDir itself.
	if info, err := os.Lstat(skillDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("synced skill directory %q must not be a symlink", skillDir)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("synced skill path %q is not a directory", skillDir)
		}
	}

	var prevManaged []string
	markerInfo, mkErr := os.Lstat(markerPath)
	if mkErr == nil {
		if markerInfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("ownership marker %q must not be a symlink", markerPath)
		}
		rawMarker, rerr := os.ReadFile(markerPath)
		if rerr != nil {
			return "", fmt.Errorf("read ownership marker %q: %w", markerPath, rerr)
		}
		prevManaged = parseManagedManifest(rawMarker)
	} else if errors.Is(mkErr, os.ErrNotExist) {
		if !force {
			if _, wfErr := os.Lstat(workflowPath); wfErr == nil {
				return "", fmt.Errorf("%w at %q (pass --force to overwrite)", ErrUnmanagedSkillExists, workflowPath)
			}
			for _, doc := range sortedDocs {
				targetPath := filepath.Join(skillDir, filepath.FromSlash(doc.RelPath))
				if _, derr := os.Lstat(targetPath); derr == nil {
					return "", fmt.Errorf("%w at %q (pass --force to overwrite)", ErrUnmanagedSkillExists, targetPath)
				}
			}
		}
	} else {
		return "", fmt.Errorf("stat ownership marker %q: %w", markerPath, mkErr)
	}

	// Verify no symlinks exist along any target relative path before writing.
	if err := ensureNoSymlinkPath(skillDir, WorkflowFilename); err != nil {
		return "", err
	}
	for _, doc := range sortedDocs {
		if err := ensureNoSymlinkPath(skillDir, doc.RelPath); err != nil {
			return "", err
		}
	}

	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return "", fmt.Errorf("create synced skill directory %q: %w", skillDir, err)
	}

	if err := writeFileAtomic(workflowPath, []byte(workflow), 0o644); err != nil {
		return "", fmt.Errorf("write synced %s to %q: %w", WorkflowFilename, workflowPath, err)
	}

	newManaged := make([]string, 0, 1+len(sortedDocs))
	newManaged = append(newManaged, WorkflowFilename)
	newManagedSet := map[string]struct{}{WorkflowFilename: {}}

	for _, doc := range sortedDocs {
		destPath := filepath.Join(skillDir, filepath.FromSlash(doc.RelPath))
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return "", fmt.Errorf("create synced doc directory for %q: %w", doc.RelPath, err)
		}
		if err := writeFileAtomic(destPath, doc.Content, 0o644); err != nil {
			return "", fmt.Errorf("write synced doc %q: %w", doc.RelPath, err)
		}
		newManaged = append(newManaged, doc.RelPath)
		newManagedSet[doc.RelPath] = struct{}{}
	}

	markerContent := formatManagedManifest(skillName, newManaged)
	if err := writeFileAtomic(markerPath, []byte(markerContent), 0o644); err != nil {
		return "", fmt.Errorf("write ownership marker %q: %w", markerPath, err)
	}

	// Remove stale files from prior managed versions that are no longer part of this package.
	for _, oldRel := range prevManaged {
		if _, keep := newManagedSet[oldRel]; keep {
			continue
		}
		oldPath, perr := resolveManagedTargetPath(skillDir, oldRel)
		if perr != nil {
			continue
		}
		_ = os.Remove(oldPath)
		pruneEmptyParents(filepath.Dir(oldPath), skillDir)
	}

	return workflowPath, nil
}

// UnsyncSkill removes all skrun-managed files recorded in `.skrun-managed` and prunes
// empty subdirectories, cleaning up the skill folder only if empty. Unmanaged files are never deleted.
func (s *DirClientSyncer) UnsyncSkill(skillName string) error {
	skillDir, err := s.resolveSkillDir(skillName)
	if err != nil {
		return err
	}

	if _, err := os.Stat(skillDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	markerPath := filepath.Join(skillDir, managedMarkerFilename)
	rawMarker, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("refusing to remove %q: %w", skillDir, ErrUnmanagedSkillExists)
		}
		return fmt.Errorf("read ownership marker %q: %w", markerPath, err)
	}

	managedFiles := parseManagedManifest(rawMarker)
	for _, rel := range managedFiles {
		targetPath, perr := resolveManagedTargetPath(skillDir, rel)
		if perr != nil {
			continue
		}
		if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove synced file %q: %w", targetPath, err)
		}
		pruneEmptyParents(filepath.Dir(targetPath), skillDir)
	}

	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove ownership marker %q: %w", markerPath, err)
	}

	// Remove the skill folder only when empty so unrelated user files are never lost.
	entries, err := os.ReadDir(skillDir)
	if err == nil && len(entries) == 0 {
		_ = os.Remove(skillDir)
	}
	return nil
}

func formatManagedManifest(skillName string, files []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "managed-by=skrun\nskill=%s\n", skillName)
	for _, rel := range files {
		fmt.Fprintf(&b, "file=%s\n", rel)
	}
	return b.String()
}

// parseManagedManifest reads relative file paths from `.skrun-managed`.
// Legacy markers without `file=` entries default to managing only SKILL.md.
func parseManagedManifest(raw []byte) []string {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var files []string
	seen := make(map[string]struct{})
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "file=") {
			continue
		}
		rel := strings.TrimPrefix(line, "file=")
		if err := validateManagedRelPath(rel); err != nil {
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		files = append(files, rel)
	}
	if len(files) == 0 {
		return []string{WorkflowFilename}
	}
	sort.Strings(files)
	return files
}

func validateManagedRelPath(rel string) error {
	if rel == WorkflowFilename {
		return nil
	}
	return validateDocRelPath(rel)
}

func resolveManagedTargetPath(skillDir, rel string) (string, error) {
	if err := validateManagedRelPath(rel); err != nil {
		return "", err
	}
	joined := filepath.Clean(filepath.Join(skillDir, filepath.FromSlash(rel)))
	check, err := filepath.Rel(skillDir, joined)
	if err != nil || check == "." || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("managed path %q escapes skill directory", rel)
	}
	return joined, nil
}

func ensureNoSymlinkPath(skillDir, rel string) error {
	cleaned := path.Clean(rel)
	parts := strings.Split(cleaned, "/")
	curr := skillDir
	for _, part := range parts {
		curr = filepath.Join(curr, part)
		info, err := os.Lstat(curr)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("stat %q: %w", curr, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to sync across symlink %q", curr)
		}
	}
	return nil
}

func pruneEmptyParents(dir, stopAt string) {
	stopClean := filepath.Clean(stopAt)
	curr := filepath.Clean(dir)
	for curr != stopClean && curr != "." && curr != string(filepath.Separator) {
		rel, err := filepath.Rel(stopClean, curr)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		entries, err := os.ReadDir(curr)
		if err != nil || len(entries) != 0 {
			return
		}
		if err := os.Remove(curr); err != nil {
			return
		}
		curr = filepath.Dir(curr)
	}
}

func (s *DirClientSyncer) resolveSkillDir(skillName string) (string, error) {
	if err := validateSafeSkillName(skillName); err != nil {
		return "", err
	}
	joined := filepath.Clean(filepath.Join(s.skillsDir, skillName))
	rel, err := filepath.Rel(s.skillsDir, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("skill name %q escapes sync root %q", skillName, s.skillsDir)
	}
	return joined, nil
}

func writeFileAtomic(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, ".skrun-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		// On Windows, os.Rename may fail when destination already exists.
		_ = os.Remove(dest)
		if rerr := os.Rename(tmpName, dest); rerr != nil {
			return rerr
		}
	}
	cleanup = false
	return nil
}

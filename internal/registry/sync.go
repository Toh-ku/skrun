package registry

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// ClientSyncer synchronizes and removes SKILL.md workflow files for a local agent root.
type ClientSyncer interface {
	ID() ClientID
	DisplayName() string
	SkillsDir() string
	Detect() ClientStatus
	SyncSkill(skillName, workflow string, force bool) (string, error)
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

// SyncSkill writes `<skillsDir>/<skillName>/SKILL.md` together with a `.skrun-managed`
// ownership marker. It refuses to overwrite an existing unmanaged SKILL.md unless force is true.
func (s *DirClientSyncer) SyncSkill(skillName, workflow string, force bool) (string, error) {
	skillDir, err := s.resolveSkillDir(skillName)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(workflow) == "" {
		return "", fmt.Errorf("workflow content for skill %q must not be empty", skillName)
	}

	workflowPath := filepath.Join(skillDir, WorkflowFilename)
	markerPath := filepath.Join(skillDir, managedMarkerFilename)

	_, wfErr := os.Stat(workflowPath)
	_, mkErr := os.Stat(markerPath)
	if wfErr == nil && errors.Is(mkErr, os.ErrNotExist) && !force {
		return "", fmt.Errorf("%w at %q (pass --force to overwrite)", ErrUnmanagedSkillExists, workflowPath)
	}

	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return "", fmt.Errorf("create synced skill directory %q: %w", skillDir, err)
	}

	if err := writeFileAtomic(workflowPath, []byte(workflow), 0o644); err != nil {
		return "", fmt.Errorf("write synced %s to %q: %w", WorkflowFilename, workflowPath, err)
	}

	markerContent := fmt.Sprintf("managed-by=skrun\nskill=%s\n", skillName)
	if err := writeFileAtomic(markerPath, []byte(markerContent), 0o644); err != nil {
		return "", fmt.Errorf("write ownership marker %q: %w", markerPath, err)
	}

	return workflowPath, nil
}

// UnsyncSkill removes a skrun-managed SKILL.md and ownership marker, cleaning up the
// skill subdirectory only if it is empty. Unmanaged skills are never deleted.
func (s *DirClientSyncer) UnsyncSkill(skillName string) error {
	skillDir, err := s.resolveSkillDir(skillName)
	if err != nil {
		return err
	}

	if _, err := os.Stat(skillDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	markerPath := filepath.Join(skillDir, managedMarkerFilename)
	if _, err := os.Stat(markerPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("refusing to remove %q: %w", skillDir, ErrUnmanagedSkillExists)
	}

	workflowPath := filepath.Join(skillDir, WorkflowFilename)
	if err := os.Remove(workflowPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove synced workflow %q: %w", workflowPath, err)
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

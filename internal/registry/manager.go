package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const installMetaFilename = "install.json"

// ErrSkillNotInstalled is returned when querying or uninstalling a skill that is not present.
var ErrSkillNotInstalled = errors.New("skill is not installed")

// InstallMetadata persists installation provenance and synced client paths in ~/.skrun/skills/<name>/install.json.
type InstallMetadata struct {
	Name          string         `json:"name"`
	Version       string         `json:"version"`
	Source        string         `json:"source,omitempty"`
	InstalledAt   time.Time      `json:"installed_at"`
	SyncedTargets []SyncedTarget `json:"synced_targets,omitempty"`
}

// InstalledSkill bundles a loaded installed skill package with its persisted metadata.
type InstalledSkill struct {
	Package    *SkillPackage
	Meta       InstallMetadata
	InstallDir string
}

// InstallOptions controls install behavior.
type InstallOptions struct {
	// Force overwrites an existing unmanaged SKILL.md in synced agent directories.
	Force bool
	// Source overrides the recorded provenance string (e.g. tap name or directory path).
	Source string
}

// ManagerOption configures a local skill Manager.
type ManagerOption func(*Manager)

// WithHomeDir overrides the skrun state directory (default: $SKRUN_HOME or ~/.skrun).
func WithHomeDir(dir string) ManagerOption {
	return func(m *Manager) {
		if strings.TrimSpace(dir) != "" {
			m.homeDir = dir
		}
	}
}

// WithAgentsSkillsDir overrides the default cross-agent sync directory (~/.agents/skills).
func WithAgentsSkillsDir(dir string) ManagerOption {
	return func(m *Manager) {
		m.agentsSkillsDir = dir
	}
}

// WithSyncers replaces the default client syncer set (for testing or explicit multi-client extension).
func WithSyncers(syncers ...ClientSyncer) ManagerOption {
	return func(m *Manager) {
		m.customSyncers = true
		m.syncers = append([]ClientSyncer(nil), syncers...)
	}
}

// Manager coordinates local skill installation storage (~/.skrun/skills) and
// cross-agent SKILL.md synchronization (~/.agents/skills per ADR-0005).
type Manager struct {
	homeDir         string
	agentsSkillsDir string
	customSyncers   bool
	syncers         []ClientSyncer
}

// DefaultHomeDir returns the skrun local state directory ($SKRUN_HOME or ~/.skrun).
func DefaultHomeDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("SKRUN_HOME")); custom != "" {
		return filepath.Abs(custom)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	return filepath.Join(home, ".skrun"), nil
}

// NewManager initializes a local skill Manager defaulting to ~/.skrun for state
// and ~/.agents/skills for SKILL.md synchronization.
func NewManager(opts ...ManagerOption) (*Manager, error) {
	m := &Manager{}
	for _, opt := range opts {
		opt(m)
	}

	if strings.TrimSpace(m.homeDir) == "" {
		dir, err := DefaultHomeDir()
		if err != nil {
			return nil, err
		}
		m.homeDir = dir
	} else {
		abs, err := filepath.Abs(m.homeDir)
		if err != nil {
			return nil, fmt.Errorf("resolve skrun home dir %q: %w", m.homeDir, err)
		}
		m.homeDir = filepath.Clean(abs)
	}

	if !m.customSyncers {
		agentsSyncer, err := NewAgentsClientSyncer(m.agentsSkillsDir)
		if err != nil {
			return nil, err
		}
		m.syncers = []ClientSyncer{agentsSyncer}

		cfg, cfgErr := loadHomeConfig(m.homeDir)
		if cfgErr != nil {
			return nil, cfgErr
		}
		seen := map[ClientID]struct{}{ClientAgents: {}}
		for _, sc := range cfg.SyncClients {
			if sc.ID == "" || strings.TrimSpace(sc.SkillsDir) == "" {
				continue
			}
			if _, dup := seen[sc.ID]; dup {
				continue
			}
			syncer, serr := NewDirClientSyncer(sc.ID, sc.DisplayName, sc.SkillsDir)
			if serr != nil {
				return nil, serr
			}
			m.syncers = append(m.syncers, syncer)
			seen[sc.ID] = struct{}{}
		}
	}

	return m, nil
}

// HomeDir returns the root skrun state directory.
func (m *Manager) HomeDir() string {
	return m.homeDir
}

// SkillsStoreDir returns `<homeDir>/skills`.
func (m *Manager) SkillsStoreDir() string {
	return filepath.Join(m.homeDir, "skills")
}

// CheckClients returns diagnostic status for each configured sync target.
func (m *Manager) CheckClients() []ClientStatus {
	statuses := make([]ClientStatus, 0, len(m.syncers))
	for _, s := range m.syncers {
		statuses = append(statuses, s.Detect())
	}
	return statuses
}

// IsClientSyncEnabled reports whether the given client ID is currently configured as a SKILL.md sync target.
func (m *Manager) IsClientSyncEnabled(id ClientID) bool {
	for _, s := range m.syncers {
		if s.ID() == id {
			return true
		}
	}
	return false
}

// EnableClientSync persists an explicit client SKILL.md sync target in $SKRUN_HOME/config.json
// and immediately synchronizes all currently installed skills into it (ADR-0012).
func (m *Manager) EnableClientSync(ctx context.Context, id ClientID, displayName, skillsDir string, force bool) ([]SyncedTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id == ClientAgents {
		return nil, errors.New("default cross-agent sync target (~/.agents/skills) is already enabled")
	}

	syncer, err := NewDirClientSyncer(id, displayName, skillsDir)
	if err != nil {
		return nil, err
	}

	installed, err := m.ListInstalled(ctx)
	if err != nil {
		return nil, fmt.Errorf("list installed skills for sync: %w", err)
	}

	// Sync installed skills first so an unmanaged SKILL.md collision fails before mutating config.json.
	var synced []SyncedTarget
	var syncedNames []string
	for _, item := range installed {
		name := item.Package.Spec.Name
		syncedPath, serr := syncer.SyncSkill(name, item.Package.Workflow, item.Package.Docs, force)
		if serr != nil {
			for _, prev := range syncedNames {
				_ = syncer.UnsyncSkill(prev)
			}
			return nil, fmt.Errorf("sync skill %q to %s: %w", name, id, serr)
		}
		synced = append(synced, SyncedTarget{Client: id, Path: syncedPath})
		syncedNames = append(syncedNames, name)
	}

	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return nil, err
	}
	updated := false
	for i := range cfg.SyncClients {
		if cfg.SyncClients[i].ID == id {
			cfg.SyncClients[i].DisplayName = displayName
			cfg.SyncClients[i].SkillsDir = syncer.SkillsDir()
			updated = true
			break
		}
	}
	if !updated {
		cfg.SyncClients = append(cfg.SyncClients, SyncClientConfig{
			ID:          id,
			DisplayName: displayName,
			SkillsDir:   syncer.SkillsDir(),
		})
	}
	if err := saveHomeConfig(m.homeDir, cfg); err != nil {
		return nil, err
	}

	replaced := false
	for i := range m.syncers {
		if m.syncers[i].ID() == id {
			m.syncers[i] = syncer
			replaced = true
			break
		}
	}
	if !replaced {
		m.syncers = append(m.syncers, syncer)
	}
	return synced, nil
}

// DisableClientSync removes skrun-managed SKILL.md files from the client's sync directory
// and removes the client from $SKRUN_HOME/config.json.
func (m *Manager) DisableClientSync(ctx context.Context, id ClientID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == ClientAgents {
		return errors.New("default cross-agent sync target (~/.agents/skills) cannot be disabled")
	}

	var targetSyncer ClientSyncer
	for _, s := range m.syncers {
		if s.ID() == id {
			targetSyncer = s
			break
		}
	}

	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return err
	}
	if targetSyncer == nil {
		for _, sc := range cfg.SyncClients {
			if sc.ID == id && strings.TrimSpace(sc.SkillsDir) != "" {
				s, serr := NewDirClientSyncer(sc.ID, sc.DisplayName, sc.SkillsDir)
				if serr == nil {
					targetSyncer = s
				}
				break
			}
		}
	}

	if targetSyncer != nil {
		installed, lerr := m.ListInstalled(ctx)
		if lerr != nil {
			return fmt.Errorf("list installed skills for unsync: %w", lerr)
		}
		for _, item := range installed {
			if uerr := targetSyncer.UnsyncSkill(item.Package.Spec.Name); uerr != nil && !errors.Is(uerr, ErrUnmanagedSkillExists) {
				return fmt.Errorf("unsync skill %q from %s: %w", item.Package.Spec.Name, id, uerr)
			}
		}
	}

	filteredCfg := make([]SyncClientConfig, 0, len(cfg.SyncClients))
	for _, sc := range cfg.SyncClients {
		if sc.ID != id {
			filteredCfg = append(filteredCfg, sc)
		}
	}
	if len(filteredCfg) != len(cfg.SyncClients) {
		cfg.SyncClients = filteredCfg
		if err := saveHomeConfig(m.homeDir, cfg); err != nil {
			return err
		}
	}

	filteredSyncers := make([]ClientSyncer, 0, len(m.syncers))
	for _, s := range m.syncers {
		if s.ID() != id {
			filteredSyncers = append(filteredSyncers, s)
		}
	}
	m.syncers = filteredSyncers
	return nil
}

// InstallFromPath loads a skill package from a local directory and installs it.
func (m *Manager) InstallFromPath(ctx context.Context, dir string, opts InstallOptions) (*InstalledSkill, error) {
	pkg, err := LoadPackageFromDir(dir)
	if err != nil {
		return nil, err
	}
	if opts.Source == "" {
		opts.Source = pkg.Source
	}
	return m.Install(ctx, pkg, opts)
}

// Install validates and persists a SkillPackage into ~/.skrun/skills/<name>/
// and synchronizes its SKILL.md into configured client directories (default: ~/.agents/skills).
func (m *Manager) Install(ctx context.Context, pkg *SkillPackage, opts InstallOptions) (*InstalledSkill, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pkg == nil || pkg.Spec == nil {
		return nil, errors.New("skill package and spec are required")
	}
	if err := pkg.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("invalid skill spec: %w", err)
	}
	if strings.TrimSpace(pkg.Workflow) == "" {
		return nil, fmt.Errorf("skill %q is missing SKILL.md workflow content", pkg.Spec.Name)
	}

	name := pkg.Spec.Name
	installDir, err := m.resolveInstalledSkillDir(name)
	if err != nil {
		return nil, err
	}

	_, prevStatErr := os.Stat(installDir)
	previouslyInstalled := prevStatErr == nil
	var prevPkg *SkillPackage
	if previouslyInstalled {
		if loaded, lerr := LoadPackageFromDir(installDir); lerr == nil {
			prevPkg = loaded
		}
	}

	manifestBytes := pkg.RawSpec
	if len(manifestBytes) == 0 {
		var marshalErr error
		manifestBytes, marshalErr = yaml.Marshal(pkg.Spec)
		if marshalErr != nil {
			return nil, fmt.Errorf("marshal skill spec: %w", marshalErr)
		}
	}

	// Sync to agent directories first so unmanaged-skill collisions fail cleanly before
	// mutating local state (and roll back partial syncs on multi-target error).
	synced := make([]SyncedTarget, 0, len(m.syncers))
	syncedAdapters := make([]ClientSyncer, 0, len(m.syncers))
	for _, syncer := range m.syncers {
		syncedPath, syncErr := syncer.SyncSkill(name, pkg.Workflow, pkg.Docs, opts.Force)
		if syncErr != nil {
			rollbackSyncers(syncedAdapters, name, prevPkg)
			return nil, fmt.Errorf("sync SKILL.md to %s: %w", syncer.ID(), syncErr)
		}
		synced = append(synced, SyncedTarget{
			Client: syncer.ID(),
			Path:   syncedPath,
		})
		syncedAdapters = append(syncedAdapters, syncer)
	}

	source := opts.Source
	if source == "" {
		source = pkg.Source
	}
	meta := InstallMetadata{
		Name:          name,
		Version:       pkg.Spec.Version,
		Source:        source,
		InstalledAt:   time.Now().UTC(),
		SyncedTargets: synced,
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("marshal install metadata: %w", err)
	}

	// Stage the complete skill package in a private temp directory under m.homeDir
	// before atomically swapping it into place, ensuring failed upgrades never leave
	// split state between client sync directories and the local skill store.
	tmpRoot := filepath.Join(m.homeDir, ".tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("create staging root %q: %w", tmpRoot, err)
	}
	defer func() { _ = os.Remove(tmpRoot) }()

	stageDir, err := os.MkdirTemp(tmpRoot, "install-"+name+"-*")
	if err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	stageCommitted := false
	defer func() {
		if !stageCommitted {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if err := writeFileAtomic(filepath.Join(stageDir, ManifestFilename), manifestBytes, 0o644); err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("persist %s: %w", ManifestFilename, err)
	}
	if err := writeFileAtomic(filepath.Join(stageDir, WorkflowFilename), []byte(pkg.Workflow), 0o644); err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("persist %s: %w", WorkflowFilename, err)
	}
	if err := persistStaticDocAssets(stageDir, pkg.Docs); err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("persist static doc assets: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(stageDir, installMetaFilename), append(metaBytes, '\n'), 0o644); err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("persist %s: %w", installMetaFilename, err)
	}

	if err := os.MkdirAll(m.SkillsStoreDir(), 0o755); err != nil {
		rollbackSyncers(syncedAdapters, name, prevPkg)
		return nil, fmt.Errorf("create skills store dir: %w", err)
	}

	if previouslyInstalled {
		backupDir, berr := os.MkdirTemp(tmpRoot, "backup-"+name+"-*")
		if berr != nil {
			rollbackSyncers(syncedAdapters, name, prevPkg)
			return nil, fmt.Errorf("create backup path: %w", berr)
		}
		_ = os.RemoveAll(backupDir)
		if err := os.Rename(installDir, backupDir); err != nil {
			rollbackSyncers(syncedAdapters, name, prevPkg)
			return nil, fmt.Errorf("prepare upgrade swap for %q: %w", installDir, err)
		}
		if err := os.Rename(stageDir, installDir); err != nil {
			_ = os.Rename(backupDir, installDir)
			rollbackSyncers(syncedAdapters, name, prevPkg)
			return nil, fmt.Errorf("commit upgraded skill dir %q: %w", installDir, err)
		}
		stageCommitted = true
		_ = os.RemoveAll(backupDir)
	} else {
		if err := os.Rename(stageDir, installDir); err != nil {
			rollbackSyncers(syncedAdapters, name, prevPkg)
			return nil, fmt.Errorf("commit skill install dir %q: %w", installDir, err)
		}
		stageCommitted = true
	}

	return &InstalledSkill{
		Package: &SkillPackage{
			Spec:     pkg.Spec,
			Workflow: pkg.Workflow,
			Docs:     pkg.Docs,
			RawSpec:  manifestBytes,
			Source:   source,
		},
		Meta:       meta,
		InstallDir: installDir,
	}, nil
}

// Uninstall removes synced skrun-managed SKILL.md files and deletes the local skill state.
func (m *Manager) Uninstall(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	installDir, err := m.resolveInstalledSkillDir(name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(installDir); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %q", ErrSkillNotInstalled, name)
	}

	var firstErr error
	for _, syncer := range m.syncers {
		if err := syncer.UnsyncSkill(name); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return fmt.Errorf("clean up synced workflows for %q: %w", name, firstErr)
	}

	if err := os.RemoveAll(installDir); err != nil {
		return fmt.Errorf("remove installed skill directory %q: %w", installDir, err)
	}
	return nil
}

// GetInstalled loads an installed skill package and its metadata by name.
func (m *Manager) GetInstalled(ctx context.Context, name string) (*InstalledSkill, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	installDir, err := m.resolveInstalledSkillDir(name)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(installDir); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %q", ErrSkillNotInstalled, name)
	}

	pkg, err := LoadPackageFromDir(installDir)
	if err != nil {
		return nil, fmt.Errorf("load installed skill %q: %w", name, err)
	}

	meta := InstallMetadata{
		Name:    pkg.Spec.Name,
		Version: pkg.Spec.Version,
	}
	metaPath := filepath.Join(installDir, installMetaFilename)
	if rawMeta, err := os.ReadFile(metaPath); err == nil {
		if uerr := json.Unmarshal(rawMeta, &meta); uerr != nil {
			return nil, fmt.Errorf("parse %s for %q: %w", installMetaFilename, name, uerr)
		}
	}

	return &InstalledSkill{
		Package:    pkg,
		Meta:       meta,
		InstallDir: installDir,
	}, nil
}

// ListInstalled returns all locally installed skills sorted by name.
func (m *Manager) ListInstalled(ctx context.Context) ([]*InstalledSkill, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	storeDir := m.SkillsStoreDir()
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read installed skills directory %q: %w", storeDir, err)
	}

	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	installed := make([]*InstalledSkill, 0, len(names))
	for _, name := range names {
		item, err := m.GetInstalled(ctx, name)
		if err != nil {
			return nil, err
		}
		installed = append(installed, item)
	}
	return installed, nil
}

func (m *Manager) resolveInstalledSkillDir(name string) (string, error) {
	if err := validateSafeSkillName(name); err != nil {
		return "", err
	}
	storeDir := m.SkillsStoreDir()
	joined := filepath.Clean(filepath.Join(storeDir, name))
	rel, err := filepath.Rel(storeDir, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("skill name %q escapes skills store", name)
	}
	return joined, nil
}

func rollbackSyncers(syncers []ClientSyncer, name string, prevPkg *SkillPackage) {
	for _, s := range syncers {
		if prevPkg != nil {
			_, _ = s.SyncSkill(name, prevPkg.Workflow, prevPkg.Docs, true)
		} else {
			_ = s.UnsyncSkill(name)
		}
	}
}

func persistStaticDocAssets(installDir string, docs []SkillDocFile) error {
	for _, dirName := range allowedDocAssetDirs {
		if err := os.RemoveAll(filepath.Join(installDir, dirName)); err != nil {
			return fmt.Errorf("clean %s: %w", dirName, err)
		}
	}
	for _, doc := range docs {
		if err := validateDocRelPath(doc.RelPath); err != nil {
			return err
		}
		destPath := filepath.Join(installDir, filepath.FromSlash(doc.RelPath))
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return fmt.Errorf("create dir for %q: %w", doc.RelPath, err)
		}
		if err := writeFileAtomic(destPath, doc.Content, 0o644); err != nil {
			return fmt.Errorf("write %q: %w", doc.RelPath, err)
		}
	}
	return nil
}

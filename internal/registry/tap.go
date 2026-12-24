package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	// ErrTapNotFound is returned when operating on a tap name that is not registered.
	ErrTapNotFound = errors.New("tap is not registered")
	// ErrTapAlreadyExists is returned when adding a tap name that is already registered.
	ErrTapAlreadyExists = errors.New("tap already exists")
	// ErrSkillNotFoundInTaps is returned when no registered tap contains a requested skill.
	ErrSkillNotFoundInTaps = errors.New("skill not found in registered taps")
	// ErrAmbiguousSkill is returned when multiple taps provide the same bare skill name (ADR-0014).
	ErrAmbiguousSkill = errors.New("skill name is ambiguous across multiple taps")
)

// TapInfo summarizes a registered remote Git Tap and its local cache status.
type TapInfo struct {
	Name       string    `json:"name"`
	URL        string    `json:"url"`
	Branch     string    `json:"branch,omitempty"`
	Commit     string    `json:"commit,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitempty"`
	CacheDir   string    `json:"cache_dir"`
	SkillCount int       `json:"skill_count"`
}

// TapUpdateResult summarizes the outcome of updating a single Git Tap.
type TapUpdateResult struct {
	Name       string `json:"name"`
	OldCommit  string `json:"old_commit,omitempty"`
	NewCommit  string `json:"new_commit,omitempty"`
	SkillCount int    `json:"skill_count"`
	Changed    bool   `json:"changed"`
}

// TapSkillEntry represents a discoverable skill inside a cached remote Git Tap.
type TapSkillEntry struct {
	Tap         string   `json:"tap"`
	Name        string   `json:"name"`
	Version     string   `json:"version,omitempty"`
	Entrypoints []string `json:"entrypoints,omitempty"`
	Network     string   `json:"network"`
	Description string   `json:"description,omitempty"`
}

// TapOption configures a TapManager instance.
type TapOption func(*TapManager)

// WithTapHomeDir overrides the skrun state directory ($SKRUN_HOME or ~/.skrun).
func WithTapHomeDir(dir string) TapOption {
	return func(m *TapManager) {
		if strings.TrimSpace(dir) != "" {
			m.homeDir = dir
		}
	}
}

// WithGitClient injects a custom GitClient implementation (primarily for offline tests).
func WithGitClient(client GitClient) TapOption {
	return func(m *TapManager) {
		m.git = client
	}
}

// WithAllowLocalTapURLs permits local filesystem / file:// tap URLs (intended for tests).
func WithAllowLocalTapURLs(allow bool) TapOption {
	return func(m *TapManager) {
		m.allowLocal = allow
	}
}

// TapManager manages remote Git Tap registrations ($SKRUN_HOME/config.json) and
// their local shallow-clone caches ($SKRUN_HOME/taps/<name>/).
type TapManager struct {
	homeDir    string
	git        GitClient
	allowLocal bool
}

// NewTapManager initializes a TapManager defaulting to $SKRUN_HOME and ExecGitClient.
func NewTapManager(opts ...TapOption) (*TapManager, error) {
	m := &TapManager{}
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
			return nil, fmt.Errorf("resolve tap home dir %q: %w", m.homeDir, err)
		}
		m.homeDir = filepath.Clean(abs)
	}

	if m.git == nil {
		m.git = NewExecGitClient(m.allowLocal)
	}
	return m, nil
}

// TapsCacheDir returns `<homeDir>/taps`.
func (m *TapManager) TapsCacheDir() string {
	return filepath.Join(m.homeDir, "taps")
}

// CheckGit verifies whether the underlying git transport is available (used by `skrun doctor`).
func (m *TapManager) CheckGit(ctx context.Context) (string, error) {
	return m.git.CheckInstalled(ctx)
}

// Add clones a remote Git Tap repository into $SKRUN_HOME/taps/<name> and persists it in config.json.
func (m *TapManager) Add(ctx context.Context, name, repoURL, branch string) (*TapInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateTapName(name); err != nil {
		return nil, err
	}
	if err := ValidateTapURL(repoURL, m.allowLocal); err != nil {
		return nil, err
	}

	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return nil, err
	}
	for _, existing := range cfg.Taps {
		if existing.Name == name {
			return nil, fmt.Errorf("%w: %q (run `skrun tap update %s` to refresh or `skrun tap remove %s` first)", ErrTapAlreadyExists, name, name, name)
		}
	}

	cacheDir, err := m.resolveTapDir(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.TapsCacheDir(), 0o755); err != nil {
		return nil, fmt.Errorf("create taps cache directory: %w", err)
	}
	// Clean any stale leftover directory from an aborted prior attempt.
	_ = removeAllWritable(cacheDir)

	commit, resolvedBranch, err := m.git.Clone(ctx, strings.TrimSpace(repoURL), cacheDir, strings.TrimSpace(branch))
	if err != nil {
		_ = removeAllWritable(cacheDir)
		return nil, err
	}

	skillsRoot := resolveTapSkillsRoot(cacheDir)
	skillNames, _ := NewLocalTapRegistry(skillsRoot).List(ctx)

	now := time.Now().UTC()
	entry := TapConfig{
		Name:      name,
		URL:       strings.TrimSpace(repoURL),
		Branch:    resolvedBranch,
		Commit:    commit,
		UpdatedAt: now,
	}
	cfg.Taps = append(cfg.Taps, entry)
	if err := saveHomeConfig(m.homeDir, cfg); err != nil {
		_ = removeAllWritable(cacheDir)
		return nil, err
	}

	return &TapInfo{
		Name:       entry.Name,
		URL:        entry.URL,
		Branch:     entry.Branch,
		Commit:     entry.Commit,
		UpdatedAt:  entry.UpdatedAt,
		CacheDir:   cacheDir,
		SkillCount: len(skillNames),
	}, nil
}

// List returns sorted metadata for all registered remote Git Taps.
func (m *TapManager) List(ctx context.Context) ([]TapInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return nil, err
	}

	infos := make([]TapInfo, 0, len(cfg.Taps))
	for _, t := range cfg.Taps {
		cacheDir, derr := m.resolveTapDir(t.Name)
		if derr != nil {
			continue
		}
		skillsRoot := resolveTapSkillsRoot(cacheDir)
		names, _ := NewLocalTapRegistry(skillsRoot).List(ctx)
		infos = append(infos, TapInfo{
			Name:       t.Name,
			URL:        t.URL,
			Branch:     t.Branch,
			Commit:     t.Commit,
			UpdatedAt:  t.UpdatedAt,
			CacheDir:   cacheDir,
			SkillCount: len(names),
		})
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].Name < infos[j].Name
	})
	return infos, nil
}

// Update refreshes either a single named tap or all configured taps when name is empty.
func (m *TapManager) Update(ctx context.Context, name string) ([]TapUpdateResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return nil, err
	}

	targetName := strings.TrimSpace(name)
	if targetName != "" {
		if err := ValidateTapName(targetName); err != nil {
			return nil, err
		}
	}

	var results []TapUpdateResult
	matched := false
	for i := range cfg.Taps {
		t := &cfg.Taps[i]
		if targetName != "" && t.Name != targetName {
			continue
		}
		matched = true

		cacheDir, derr := m.resolveTapDir(t.Name)
		if derr != nil {
			return nil, derr
		}

		oldCommit := t.Commit
		var newCommit string
		if _, statErr := os.Stat(cacheDir); errors.Is(statErr, os.ErrNotExist) {
			if err := os.MkdirAll(m.TapsCacheDir(), 0o755); err != nil {
				return nil, fmt.Errorf("create taps cache dir: %w", err)
			}
			var resolvedBranch string
			newCommit, resolvedBranch, err = m.git.Clone(ctx, t.URL, cacheDir, t.Branch)
			if err != nil {
				return nil, err
			}
			if t.Branch == "" {
				t.Branch = resolvedBranch
			}
		} else {
			newCommit, err = m.git.Update(ctx, cacheDir, t.Branch)
			if err != nil {
				return nil, err
			}
		}

		t.Commit = newCommit
		t.UpdatedAt = time.Now().UTC()

		skillsRoot := resolveTapSkillsRoot(cacheDir)
		names, _ := NewLocalTapRegistry(skillsRoot).List(ctx)

		results = append(results, TapUpdateResult{
			Name:       t.Name,
			OldCommit:  oldCommit,
			NewCommit:  newCommit,
			SkillCount: len(names),
			Changed:    oldCommit != newCommit,
		})
	}

	if targetName != "" && !matched {
		return nil, fmt.Errorf("%w: %q", ErrTapNotFound, targetName)
	}
	if len(results) > 0 {
		if err := saveHomeConfig(m.homeDir, cfg); err != nil {
			return nil, err
		}
	}
	return results, nil
}

// Remove deletes a registered tap from config.json and removes its local cache directory.
// Already-installed skills in ~/.skrun/skills/ are preserved intact.
func (m *TapManager) Remove(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateTapName(name); err != nil {
		return err
	}

	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return err
	}

	kept := make([]TapConfig, 0, len(cfg.Taps))
	found := false
	for _, t := range cfg.Taps {
		if t.Name == name {
			found = true
			continue
		}
		kept = append(kept, t)
	}
	if !found {
		return fmt.Errorf("%w: %q", ErrTapNotFound, name)
	}

	cacheDir, err := m.resolveTapDir(name)
	if err != nil {
		return err
	}
	if err := removeAllWritable(cacheDir); err != nil {
		return fmt.Errorf("remove tap cache dir %q: %w", cacheDir, err)
	}

	cfg.Taps = kept
	return saveHomeConfig(m.homeDir, cfg)
}

// Search lists skills across all cached remote taps matching keyword (case-insensitive).
// Passing an empty keyword returns all available skills across all taps.
func (m *TapManager) Search(ctx context.Context, keyword string) ([]TapSkillEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return nil, err
	}

	needle := strings.ToLower(strings.TrimSpace(keyword))
	var results []TapSkillEntry

	for _, t := range cfg.Taps {
		cacheDir, derr := m.resolveTapDir(t.Name)
		if derr != nil {
			continue
		}
		skillsRoot := resolveTapSkillsRoot(cacheDir)
		reg := NewLocalTapRegistry(skillsRoot)
		names, lerr := reg.List(ctx)
		if lerr != nil {
			continue
		}
		for _, skillName := range names {
			pkg, ferr := reg.Fetch(ctx, skillName)
			if ferr != nil || pkg == nil || pkg.Spec == nil {
				continue
			}
			s := pkg.Spec
			if needle != "" {
				haystack := strings.ToLower(t.Name + "/" + s.Name + " " + s.Description + " " + strings.Join(s.Entrypoints, " "))
				if !strings.Contains(haystack, needle) {
					continue
				}
			}
			results = append(results, TapSkillEntry{
				Tap:         t.Name,
				Name:        s.Name,
				Version:     s.Version,
				Entrypoints: append([]string(nil), s.Entrypoints...),
				Network:     string(s.Permissions.Network),
				Description: s.Description,
			})
		}
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Tap != results[j].Tap {
			return results[i].Tap < results[j].Tap
		}
		return results[i].Name < results[j].Name
	})
	return results, nil
}

// ResolveSkill resolves a skill reference (`<tap>/<skill>` or bare `<skill>`, with optional
// tapNameOverride) from registered remote taps. If multiple taps contain the same bare skill
// name, it fails closed with ErrAmbiguousSkill to prevent supply-chain confusion (ADR-0014).
func (m *TapManager) ResolveSkill(ctx context.Context, target, tapNameOverride string) (*SkillPackage, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return nil, "", err
	}

	tapByName := make(map[string]TapConfig, len(cfg.Taps))
	for _, t := range cfg.Taps {
		tapByName[t.Name] = t
	}

	// 1. Explicit `<tap>/<skill>` syntax (e.g., `official/media-kit`).
	if tapName, skillName, isQualified := splitQualifiedSkillRef(target); isQualified {
		t, exists := tapByName[tapName]
		if !exists {
			return nil, "", fmt.Errorf("%w: %q (run `skrun tap add %s <git-url>` first)", ErrTapNotFound, tapName, tapName)
		}
		return m.fetchFromTap(ctx, t, skillName)
	}

	// 2. Explicit `--tap <tap-name>` matching a registered remote tap.
	if override := strings.TrimSpace(tapNameOverride); override != "" {
		if t, exists := tapByName[override]; exists {
			return m.fetchFromTap(ctx, t, target)
		}
	}

	// 3. Bare skill name lookup across all registered taps with fail-closed disambiguation.
	if err := validateSafeSkillName(target); err != nil {
		return nil, "", err
	}
	var (
		matches       []string
		matchedPkg    *SkillPackage
		matchedSource string
	)
	for _, t := range cfg.Taps {
		pkg, src, ferr := m.fetchFromTap(ctx, t, target)
		if ferr == nil {
			matches = append(matches, t.Name+"/"+target)
			matchedPkg = pkg
			matchedSource = src
		}
	}
	switch len(matches) {
	case 0:
		return nil, "", fmt.Errorf("%w: %q", ErrSkillNotFoundInTaps, target)
	case 1:
		return matchedPkg, matchedSource, nil
	default:
		sort.Strings(matches)
		return nil, "", fmt.Errorf("%w: %q found in multiple taps (%s); specify `<tap>/<skill>` explicitly",
			ErrAmbiguousSkill, target, strings.Join(matches, ", "))
	}
}

// HasTap reports whether a registered remote tap with the given name exists.
func (m *TapManager) HasTap(name string) bool {
	cfg, err := loadHomeConfig(m.homeDir)
	if err != nil {
		return false
	}
	for _, t := range cfg.Taps {
		if t.Name == name {
			return true
		}
	}
	return false
}

func (m *TapManager) fetchFromTap(ctx context.Context, t TapConfig, skillName string) (*SkillPackage, string, error) {
	if err := validateSafeSkillName(skillName); err != nil {
		return nil, "", err
	}
	cacheDir, err := m.resolveTapDir(t.Name)
	if err != nil {
		return nil, "", err
	}
	skillsRoot := resolveTapSkillsRoot(cacheDir)
	pkg, err := NewLocalTapRegistry(skillsRoot).Fetch(ctx, skillName)
	if err != nil {
		return nil, "", err
	}
	source := fmt.Sprintf("tap:%s/%s", t.Name, skillName)
	if t.Commit != "" {
		source += "@" + t.Commit
	}
	pkg.Source = source
	return pkg, source, nil
}

func (m *TapManager) resolveTapDir(name string) (string, error) {
	if err := ValidateTapName(name); err != nil {
		return "", err
	}
	root := m.TapsCacheDir()
	joined := filepath.Clean(filepath.Join(root, name))
	rel, err := filepath.Rel(root, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("tap name %q escapes taps cache directory", name)
	}
	return joined, nil
}

// resolveTapSkillsRoot prefers `<tapDir>/skills` when present, falling back to `<tapDir>`.
func resolveTapSkillsRoot(tapDir string) string {
	candidate := filepath.Join(tapDir, "skills")
	if info, err := os.Stat(candidate); err == nil && info.IsDir() {
		return candidate
	}
	return tapDir
}

// splitQualifiedSkillRef parses `<tap>/<skill>` (strictly two safe identifier segments,
// never matching relative paths like `./...`, `../...`, or Windows/absolute paths).
func splitQualifiedSkillRef(raw string) (tapName, skillName string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, `\`) {
		return "", "", false
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", "", false
	}
	if err := ValidateTapName(parts[0]); err != nil {
		return "", "", false
	}
	if err := validateSafeSkillName(parts[1]); err != nil {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// removeAllWritable clears read-only flags (such as .git/objects/* on Windows) before os.RemoveAll.
func removeAllWritable(root string) error {
	if err := os.RemoveAll(root); err == nil {
		return nil
	}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	return os.RemoveAll(root)
}

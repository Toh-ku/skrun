package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tohku/skrun/internal/spec"
)

const (
	// ManifestFilename is the declarative skill contract file inside a skill package.
	ManifestFilename = "skill.yaml"
	// WorkflowFilename is the agent workflow guide file inside a skill package.
	WorkflowFilename = "SKILL.md"
)

// SkillPackage holds a resolved skill manifest together with its SKILL.md workflow guide.
type SkillPackage struct {
	Spec     *spec.SkillSpec
	Workflow string // raw SKILL.md content
	RawSpec  []byte // original skill.yaml bytes when loaded from disk
	Source   string // originating directory or tap reference
}

// Registry fetches skill manifests from remote Git tap indexes or local directories.
type Registry interface {
	Fetch(ctx context.Context, name string) (*SkillPackage, error)
	List(ctx context.Context) ([]string, error)
}

// LoadPackageFromDir reads and validates a skill package directory containing
// skill.yaml and SKILL.md (preserving zero-loss workflows per ADR-0002).
func LoadPackageFromDir(dir string) (*SkillPackage, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("skill package directory is required")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve skill directory %q: %w", dir, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("access skill directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("skill package path %q is not a directory", dir)
	}

	manifestPath := filepath.Join(absDir, ManifestFilename)
	rawSpec, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read %s in %q: %w", ManifestFilename, dir, err)
	}
	parsedSpec, err := spec.Parse(rawSpec)
	if err != nil {
		return nil, fmt.Errorf("invalid %s in %q: %w", ManifestFilename, dir, err)
	}

	workflowPath := filepath.Join(absDir, WorkflowFilename)
	rawWorkflow, err := os.ReadFile(workflowPath)
	if err != nil {
		return nil, fmt.Errorf("read %s in %q (required for zero-loss workflow sync): %w", WorkflowFilename, dir, err)
	}
	workflow := string(rawWorkflow)
	if strings.TrimSpace(workflow) == "" {
		return nil, fmt.Errorf("%s in %q must not be empty", WorkflowFilename, dir)
	}

	return &SkillPackage{
		Spec:     parsedSpec,
		Workflow: workflow,
		RawSpec:  rawSpec,
		Source:   absDir,
	}, nil
}

// LocalTapRegistry implements Registry over a local directory of skill packages
// (such as ./examples or a locally cached Git tap repository).
type LocalTapRegistry struct {
	rootDir string
}

// NewLocalTapRegistry creates a Registry backed by local directories under rootDir.
func NewLocalTapRegistry(rootDir string) *LocalTapRegistry {
	return &LocalTapRegistry{rootDir: rootDir}
}

// Fetch resolves either a direct local skill directory path or a named skill inside rootDir.
func (r *LocalTapRegistry) Fetch(ctx context.Context, nameOrPath string) (*SkillPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target := strings.TrimSpace(nameOrPath)
	if target == "" {
		return nil, errors.New("skill name or path is required")
	}

	// Support direct directory paths (e.g. "./examples/media-kit") when present on disk.
	if looksLikePath(target) {
		return LoadPackageFromDir(target)
	}
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		if _, merr := os.Stat(filepath.Join(target, ManifestFilename)); merr == nil {
			return LoadPackageFromDir(target)
		}
	}

	if err := validateSafeSkillName(target); err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.rootDir) == "" {
		return nil, fmt.Errorf("skill %q not found (no local tap directory configured)", target)
	}

	skillDir := filepath.Join(r.rootDir, target)
	return LoadPackageFromDir(skillDir)
}

// List returns sorted names of valid skill directories inside rootDir.
func (r *LocalTapRegistry) List(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.rootDir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(r.rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read local tap directory %q: %w", r.rootDir, err)
	}

	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if err := validateSafeSkillName(name); err != nil {
			continue
		}
		manifestPath := filepath.Join(r.rootDir, name, ManifestFilename)
		if _, err := os.Stat(manifestPath); err == nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func looksLikePath(s string) bool {
	return strings.HasPrefix(s, ".") ||
		strings.ContainsAny(s, `/\`) ||
		filepath.IsAbs(s)
}

func validateSafeSkillName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("skill name is required")
	}
	if name == "." || name == ".." || strings.Contains(name, "..") || strings.ContainsAny(name, `/\:`+"\x00") {
		return fmt.Errorf("invalid skill name %q: path characters are not allowed", name)
	}
	return nil
}

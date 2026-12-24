package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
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

// allowedDocAssetDirs defines the static documentation/asset directories synchronized
// alongside SKILL.md per ADR-0017 (never syncing skill.yaml, Dockerfile, bin/, or scripts/).
var allowedDocAssetDirs = []string{"references", "assets"}

// SkillDocFile represents a static documentation or reference file bundled under
// references/ or assets/ inside a skill package (ADR-0017).
type SkillDocFile struct {
	RelPath string // Clean POSIX relative path (e.g. "references/director.md")
	Content []byte
}

// SkillPackage holds a resolved skill manifest together with its SKILL.md workflow guide
// and optional static documentation assets (references/, assets/).
type SkillPackage struct {
	Spec     *spec.SkillSpec
	Workflow string         // raw SKILL.md content
	Docs     []SkillDocFile // sorted static files under references/ and assets/
	RawSpec  []byte         // original skill.yaml bytes when loaded from disk
	Source   string         // originating directory or tap reference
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
	wfInfo, err := os.Lstat(workflowPath)
	if err != nil {
		return nil, fmt.Errorf("read %s in %q (required for zero-loss workflow sync): %w", WorkflowFilename, dir, err)
	}
	if wfInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s in %q must not be a symlink", WorkflowFilename, dir)
	}
	if !wfInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s in %q must be a regular file", WorkflowFilename, dir)
	}
	rawWorkflow, err := os.ReadFile(workflowPath)
	if err != nil {
		return nil, fmt.Errorf("read %s in %q (required for zero-loss workflow sync): %w", WorkflowFilename, dir, err)
	}
	workflow := string(rawWorkflow)
	if strings.TrimSpace(workflow) == "" {
		return nil, fmt.Errorf("%s in %q must not be empty", WorkflowFilename, dir)
	}

	docs, err := loadStaticDocAssets(absDir)
	if err != nil {
		return nil, fmt.Errorf("load static doc assets in %q: %w", dir, err)
	}

	return &SkillPackage{
		Spec:     parsedSpec,
		Workflow: workflow,
		Docs:     docs,
		RawSpec:  rawSpec,
		Source:   absDir,
	}, nil
}

func loadStaticDocAssets(skillDir string) ([]SkillDocFile, error) {
	var docs []SkillDocFile
	for _, rootName := range allowedDocAssetDirs {
		subDir := filepath.Join(skillDir, rootName)
		info, err := os.Lstat(subDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat %s: %w", rootName, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s must not be a symlink", rootName)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s must be a directory", rootName)
		}
		if err := collectStaticDocDir(subDir, rootName, &docs); err != nil {
			return nil, err
		}
	}
	sort.Slice(docs, func(i, j int) bool {
		return docs[i].RelPath < docs[j].RelPath
	})
	return docs, nil
}

func collectStaticDocDir(diskDir, relPrefix string, out *[]SkillDocFile) error {
	entries, err := os.ReadDir(diskDir)
	if err != nil {
		return fmt.Errorf("read %s: %w", relPrefix, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." || strings.ContainsAny(name, `/\`+"\x00") {
			return fmt.Errorf("invalid asset entry name %q under %s", name, relPrefix)
		}
		fullPath := filepath.Join(diskDir, name)
		info, err := os.Lstat(fullPath)
		if err != nil {
			return fmt.Errorf("stat %s/%s: %w", relPrefix, name, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not allowed in skill doc assets: %s/%s", relPrefix, name)
		}
		relPath := path.Join(relPrefix, name)
		if info.IsDir() {
			if err := collectStaticDocDir(fullPath, relPath, out); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular file is not allowed in skill doc assets: %s", relPath)
		}
		if err := validateDocRelPath(relPath); err != nil {
			return err
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", relPath, err)
		}
		*out = append(*out, SkillDocFile{
			RelPath: relPath,
			Content: data,
		})
	}
	return nil
}

// validateDocRelPath validates that a static doc asset path stays strictly under
// references/ or assets/ without traversal or control characters (ADR-0017).
func validateDocRelPath(rel string) error {
	if strings.TrimSpace(rel) == "" {
		return errors.New("doc asset path must not be empty")
	}
	if strings.ContainsRune(rel, '\x00') || strings.ContainsAny(rel, `\:`+"\r\n") {
		return fmt.Errorf("invalid doc asset path %q", rel)
	}
	if strings.HasPrefix(rel, "/") {
		return fmt.Errorf("doc asset path must be relative: %q", rel)
	}
	cleaned := path.Clean(rel)
	if cleaned != rel || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("doc asset path must be clean relative POSIX path: %q", rel)
	}
	for _, root := range allowedDocAssetDirs {
		if strings.HasPrefix(cleaned, root+"/") && len(cleaned) > len(root)+1 {
			return nil
		}
	}
	return fmt.Errorf("doc asset path %q must reside under references/ or assets/", rel)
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

package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ResolveWorkspacePath validates that a user-supplied relative file path stays strictly
// inside workspaceDir (blocking "../" traversal, absolute paths, and symlink/junction escapes)
// and returns the host path together with its POSIX container path under /workspace.
func ResolveWorkspacePath(workspaceDir, relPath string) (hostPath string, containerPath string, err error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", "", errors.New("workspace directory is required")
	}
	if strings.TrimSpace(relPath) == "" {
		return "", "", errors.New("file path is required")
	}
	if strings.ContainsRune(relPath, '\x00') || strings.ContainsAny(relPath, "\r\n") {
		return "", "", errors.New("file path contains invalid control characters")
	}
	if isAbsoluteOrDrivePath(relPath) {
		return "", "", fmt.Errorf("absolute paths are not allowed: %q", relPath)
	}

	absWorkspace, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve workspace dir: %w", err)
	}
	absWorkspace = filepath.Clean(absWorkspace)

	joined := filepath.Clean(filepath.Join(absWorkspace, relPath))
	rel, err := filepath.Rel(absWorkspace, joined)
	if err != nil {
		return "", "", fmt.Errorf("compute relative path: %w", err)
	}
	if escapesBoundary(rel) {
		return "", "", fmt.Errorf("path escapes workspace boundary: %q", relPath)
	}

	// Verify that no existing symlink or directory junction along the target path
	// resolves outside the canonical workspace root (even if leaf output files do not exist yet).
	if err := verifySymlinkContainment(absWorkspace, joined, relPath); err != nil {
		return "", "", err
	}

	containerRel := filepath.ToSlash(rel)
	if containerRel == "." {
		return joined, "/workspace", nil
	}
	return joined, "/workspace/" + containerRel, nil
}

// ValidateWorkspaceDir ensures workspaceDir exists on the host, is a directory,
// and returns its canonical absolute path suitable for container bind-mounting.
func ValidateWorkspaceDir(workspaceDir string) (string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", errors.New("workspace directory is required when skill requests workspace access")
	}
	absDir, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", fmt.Errorf("resolve workspace directory: %w", err)
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", fmt.Errorf("access workspace directory %q: %w", workspaceDir, err)
	}
	info, err := os.Stat(realDir)
	if err != nil {
		return "", fmt.Errorf("stat workspace directory %q: %w", workspaceDir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace path %q is not a directory", workspaceDir)
	}
	return filepath.Clean(realDir), nil
}

func isAbsoluteOrDrivePath(p string) bool {
	trimmed := strings.TrimSpace(p)
	if filepath.IsAbs(trimmed) || filepath.VolumeName(trimmed) != "" {
		return true
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return true
	}
	if len(trimmed) >= 2 && ((trimmed[0] >= 'a' && trimmed[0] <= 'z') || (trimmed[0] >= 'A' && trimmed[0] <= 'Z')) && trimmed[1] == ':' {
		return true
	}
	return false
}

func escapesBoundary(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// verifySymlinkContainment resolves symlinks on the workspace root and on the deepest
// existing ancestor of targetPath, ensuring symlinked directories or files cannot escape.
func verifySymlinkContainment(absWorkspace, targetPath, originalRel string) error {
	realWorkspace, err := filepath.EvalSymlinks(absWorkspace)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// If the workspace directory itself does not exist on disk yet, lexical containment was already checked.
			return nil
		}
		return fmt.Errorf("resolve workspace symlinks: %w", err)
	}
	realWorkspace = filepath.Clean(realWorkspace)

	realTarget, err := evalDeepestExistingAncestor(targetPath)
	if err != nil {
		return fmt.Errorf("resolve file symlinks for %q: %w", originalRel, err)
	}

	relCheck, err := relativePathPlatform(realWorkspace, realTarget)
	if err != nil || escapesBoundary(relCheck) {
		return fmt.Errorf("symlink escapes workspace boundary: %q", originalRel)
	}
	return nil
}

// evalDeepestExistingAncestor walks up from target until an existing filesystem entry
// is found, resolves all symlinks on that ancestor, and re-appends the non-existent suffix.
func evalDeepestExistingAncestor(target string) (string, error) {
	curr := filepath.Clean(target)
	var missingParts []string

	for {
		resolved, err := filepath.EvalSymlinks(curr)
		if err == nil {
			for i := len(missingParts) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missingParts[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			// Note: on Windows, walking through a file or broken symlink can yield non-NotExist errors;
			// check Lstat to distinguish a dangling symlink (which must be rejected) from missing parent dirs.
			if _, lerr := os.Lstat(curr); lerr == nil {
				return "", fmt.Errorf("broken or inaccessible symlink at %q: %w", curr, err)
			}
			return "", err
		}

		// Before walking up, check if curr itself is a dangling symlink!
		// os.Lstat succeeds on a dangling symlink even though EvalSymlinks returns ErrNotExist.
		if linfo, lerr := os.Lstat(curr); lerr == nil && (linfo.Mode()&os.ModeSymlink != 0) {
			linkDest, rerr := os.Readlink(curr)
			if rerr != nil {
				return "", fmt.Errorf("read dangling symlink %q: %w", curr, rerr)
			}
			if !filepath.IsAbs(linkDest) {
				linkDest = filepath.Join(filepath.Dir(curr), linkDest)
			}
			resolvedDest, derr := evalDeepestExistingAncestor(linkDest)
			if derr != nil {
				return "", derr
			}
			for i := len(missingParts) - 1; i >= 0; i-- {
				resolvedDest = filepath.Join(resolvedDest, missingParts[i])
			}
			return filepath.Clean(resolvedDest), nil
		}

		parent := filepath.Dir(curr)
		if parent == curr {
			return filepath.Clean(target), nil
		}
		missingParts = append(missingParts, filepath.Base(curr))
		curr = parent
	}
}

func relativePathPlatform(base, target string) (string, error) {
	if runtime.GOOS == "windows" {
		// Normalize drive letter / path casing on Windows before filepath.Rel comparison.
		if len(base) >= 2 && base[1] == ':' && len(target) >= 2 && target[1] == ':' {
			if strings.EqualFold(base[:2], target[:2]) {
				target = base[:2] + target[2:]
			}
		}
	}
	return filepath.Rel(base, target)
}

package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	tapNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	// scpGitPattern matches standard SCP-style SSH Git URLs like git@github.com:org/repo.git.
	scpGitPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+@[a-zA-Z0-9.-]+:[a-zA-Z0-9._/@-]+$`)
)

// GitClient abstracts Git clone/update operations so TapManager stays offline-testable
// and decoupled from the host git binary (ADR-0014).
type GitClient interface {
	CheckInstalled(ctx context.Context) (string, error)
	Clone(ctx context.Context, repoURL, destDir, branch string) (commit string, resolvedBranch string, err error)
	Update(ctx context.Context, repoDir, branch string) (commit string, err error)
}

// ValidateTapName ensures a tap alias is a safe single-segment lowercase identifier.
func ValidateTapName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("tap name is required")
	}
	if strings.Contains(trimmed, "__") {
		return fmt.Errorf("invalid tap name %q: must not contain \"__\"", name)
	}
	if !tapNamePattern.MatchString(trimmed) {
		return fmt.Errorf("invalid tap name %q: must match %s", name, tapNamePattern.String())
	}
	return nil
}

// ValidateTapURL enforces the ADR-0014 protocol allowlist for remote Git Tap URLs:
// only https://, ssh://, and SCP-style git@host:org/repo URLs are permitted by default.
// Local paths / file:// URLs are permitted only when allowLocal is true (testing).
func ValidateTapURL(rawURL string, allowLocal bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("tap repository URL is required")
	}
	if strings.ContainsAny(trimmed, " \t\r\n\x00") {
		return fmt.Errorf("invalid tap URL %q: whitespace and control characters are not allowed", rawURL)
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("invalid tap URL %q: must not start with '-'", rawURL)
	}
	// Explicitly block dangerous git remote helpers such as ext:: or fd::.
	if strings.Contains(trimmed, "::") {
		return fmt.Errorf("unsupported tap URL %q: git remote helper prefixes are forbidden", rawURL)
	}

	if scpGitPattern.MatchString(trimmed) {
		return nil
	}

	// Check local directory paths before url.Parse so Windows drive letters (e.g. C:\...)
	// are not misclassified as URL schemes when allowLocal is enabled for tests.
	if allowLocal {
		if info, serr := os.Stat(trimmed); serr == nil && info.IsDir() {
			return nil
		}
	}

	u, err := url.Parse(trimmed)
	if err == nil && u.Scheme != "" {
		switch strings.ToLower(u.Scheme) {
		case "https", "ssh":
			if strings.TrimSpace(u.Host) == "" {
				return fmt.Errorf("invalid tap URL %q: host is required", rawURL)
			}
			return nil
		case "file":
			if allowLocal {
				return nil
			}
			return fmt.Errorf("unsupported tap URL %q: file:// repositories are not allowed", rawURL)
		default:
			return fmt.Errorf("unsupported tap URL scheme %q (allowed: https, ssh, or git@host:org/repo)", u.Scheme)
		}
	}

	return fmt.Errorf("invalid tap URL %q (expected https://..., ssh://..., or git@host:org/repo.git)", rawURL)
}

// ExecGitClient implements GitClient by invoking the host `git` binary with hardened flags
// (hooks disabled, symlinks disabled, submodules disabled, protocol allowlist enforced).
type ExecGitClient struct {
	gitBin     string
	allowLocal bool
}

// NewExecGitClient constructs a hardened host-git client.
func NewExecGitClient(allowLocal bool) *ExecGitClient {
	return &ExecGitClient{
		gitBin:     "git",
		allowLocal: allowLocal,
	}
}

func (g *ExecGitClient) CheckInstalled(ctx context.Context) (string, error) {
	out, err := g.runGit(ctx, "", "--version")
	if err != nil {
		return "", fmt.Errorf("git is unavailable: %w", err)
	}
	return strings.TrimSpace(out), nil
}

func (g *ExecGitClient) Clone(ctx context.Context, repoURL, destDir, branch string) (string, string, error) {
	if err := ValidateTapURL(repoURL, g.allowLocal); err != nil {
		return "", "", err
	}
	if strings.HasPrefix(strings.TrimSpace(branch), "-") {
		return "", "", fmt.Errorf("invalid branch name %q", branch)
	}

	args := g.hardenedPrefixArgs()
	args = append(args, "clone", "--depth", "1", "--single-branch", "--no-recurse-submodules")
	if b := strings.TrimSpace(branch); b != "" {
		args = append(args, "--branch", b)
	}
	args = append(args, "--", repoURL, destDir)

	if _, err := g.runGit(ctx, "", args...); err != nil {
		return "", "", fmt.Errorf("git clone %q: %w", repoURL, err)
	}

	commit, err := g.headShortSHA(ctx, destDir)
	if err != nil {
		return "", "", err
	}
	resolvedBranch := strings.TrimSpace(branch)
	if resolvedBranch == "" {
		if b, berr := g.currentBranch(ctx, destDir); berr == nil {
			resolvedBranch = b
		}
	}
	return commit, resolvedBranch, nil
}

func (g *ExecGitClient) Update(ctx context.Context, repoDir, branch string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(branch), "-") {
		return "", fmt.Errorf("invalid branch name %q", branch)
	}
	absDir, err := filepath.Abs(repoDir)
	if err != nil {
		return "", fmt.Errorf("resolve tap repo dir: %w", err)
	}

	fetchArgs := g.hardenedPrefixArgs()
	fetchArgs = append(fetchArgs, "-C", absDir, "fetch", "--depth", "1", "--no-recurse-submodules", "origin")
	if b := strings.TrimSpace(branch); b != "" {
		fetchArgs = append(fetchArgs, "--", b)
	}
	if _, err := g.runGit(ctx, "", fetchArgs...); err != nil {
		return "", fmt.Errorf("git fetch in %q: %w", absDir, err)
	}

	resetArgs := g.hardenedPrefixArgs()
	resetArgs = append(resetArgs, "-C", absDir, "reset", "--hard", "FETCH_HEAD")
	if _, err := g.runGit(ctx, "", resetArgs...); err != nil {
		return "", fmt.Errorf("git reset FETCH_HEAD in %q: %w", absDir, err)
	}

	return g.headShortSHA(ctx, absDir)
}

func (g *ExecGitClient) headShortSHA(ctx context.Context, repoDir string) (string, error) {
	out, err := g.runGit(ctx, "", "-C", repoDir, "rev-parse", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read HEAD commit in %q: %w", repoDir, err)
	}
	return strings.TrimSpace(out), nil
}

func (g *ExecGitClient) currentBranch(ctx context.Context, repoDir string) (string, error) {
	out, err := g.runGit(ctx, "", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	b := strings.TrimSpace(out)
	if b == "" || b == "HEAD" {
		return "", nil
	}
	return b, nil
}

// hardenedPrefixArgs disables repository hooks, symlinks, and non-allowlisted transport protocols.
func (g *ExecGitClient) hardenedPrefixArgs() []string {
	args := []string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.symlinks=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "protocol.ssh.allow=always",
	}
	if g.allowLocal {
		args = append(args, "-c", "protocol.file.allow=always")
	} else {
		args = append(args, "-c", "protocol.file.allow=never")
	}
	return args
}

func (g *ExecGitClient) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	bin := g.gitBin
	if bin == "" {
		bin = "git"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// Never block waiting for interactive username/password prompts.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errDetail := strings.TrimSpace(stderr.String())
		if errDetail != "" {
			return "", fmt.Errorf("%w: %s", err, errDetail)
		}
		return "", err
	}
	return stdout.String(), nil
}

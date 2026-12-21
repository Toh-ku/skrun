package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tohku/skrun/internal/runtime"
)

const rootsLookupTimeout = 2 * time.Second

// resolveWorkspace determines the effective host workspace directory for a request
// following ADR-0007:
//   - If the client advertises MCP roots, the first valid local file:// directory is considered.
//   - If the user explicitly passed --workspace, it acts as a hard security ceiling:
//     a client root is only accepted when contained within (or equal to) that directory.
//   - Otherwise, a valid client root is adopted, falling back to the baseline workspace.
func (g *UnifiedServer) resolveWorkspace(ctx context.Context, session mcp.Session) string {
	baseline := strings.TrimSpace(g.workspaceDir)
	var canonicalBaseline string
	if baseline != "" {
		if valid, err := runtime.ValidateWorkspaceDir(baseline); err == nil {
			canonicalBaseline = valid
		}
	}

	rootDir := g.tryResolveClientRoot(ctx, session)
	if rootDir == "" {
		if canonicalBaseline != "" {
			return canonicalBaseline
		}
		return baseline
	}

	if g.workspaceExplicit {
		if canonicalBaseline == "" {
			g.logWarn("ignoring MCP client root %q because explicit --workspace %q is unavailable", rootDir, baseline)
			return baseline
		}
		if isPathWithinOrEqual(canonicalBaseline, rootDir) {
			return rootDir
		}
		g.logWarn("ignoring MCP client root %q outside explicit --workspace boundary %q", rootDir, canonicalBaseline)
		return canonicalBaseline
	}

	return rootDir
}

func (g *UnifiedServer) tryResolveClientRoot(ctx context.Context, session mcp.Session) string {
	ss, ok := session.(*mcp.ServerSession)
	if !ok || ss == nil {
		return ""
	}
	if initParams := ss.InitializeParams(); initParams != nil && initParams.Capabilities != nil {
		if !clientMaySupportRoots(initParams.Capabilities) {
			return ""
		}
	}

	rootsCtx, cancel := context.WithTimeout(ctx, rootsLookupTimeout)
	defer cancel()

	res, err := ss.ListRoots(rootsCtx, &mcp.ListRootsParams{})
	if err != nil || res == nil || len(res.Roots) == 0 {
		return ""
	}

	for _, root := range res.Roots {
		if root == nil || strings.TrimSpace(root.URI) == "" {
			continue
		}
		hostDir, err := parseLocalFileRootURI(root.URI)
		if err != nil {
			g.logWarn("ignoring invalid MCP root URI %q: %v", root.URI, err)
			continue
		}
		canonical, err := runtime.ValidateWorkspaceDir(hostDir)
		if err != nil {
			g.logWarn("ignoring inaccessible MCP root %q: %v", root.URI, err)
			continue
		}
		return canonical
	}
	return ""
}

func clientMaySupportRoots(caps *mcp.ClientCapabilities) bool {
	if caps == nil {
		return false
	}
	return caps.RootsV2 != nil || caps.Roots.ListChanged
}

// parseLocalFileRootURI converts a local file:// root URI into a clean host path,
// rejecting non-file schemes, remote hosts, and control characters.
func parseLocalFileRootURI(rawURI string) (string, error) {
	trimmed := strings.TrimSpace(rawURI)
	if trimmed == "" {
		return "", errors.New("root URI is empty")
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.ContainsAny(trimmed, "\r\n") {
		return "", errors.New("root URI contains invalid control characters")
	}
	if !strings.HasPrefix(strings.ToLower(trimmed), "file://") {
		return "", fmt.Errorf("unsupported URI %q (must start with file://)", rawURI)
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse URI: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "file") {
		return "", fmt.Errorf("unsupported URI scheme %q (expected file)", u.Scheme)
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", fmt.Errorf("remote file URI host %q is not allowed", u.Host)
	}

	p := u.Path
	if p == "" {
		return "", errors.New("file URI has empty path")
	}
	// On Windows, standard file URIs look like file:///C:/Users/... -> "/C:/Users/...".
	if goruntime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
		p = p[1:]
	}
	cleaned := filepath.Clean(filepath.FromSlash(p))
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("file URI path %q is not absolute", rawURI)
	}
	return cleaned, nil
}

func isPathWithinOrEqual(baseDir, candidateDir string) bool {
	base := filepath.Clean(baseDir)
	cand := filepath.Clean(candidateDir)
	if goruntime.GOOS == "windows" {
		if len(base) >= 2 && base[1] == ':' && len(cand) >= 2 && cand[1] == ':' {
			if strings.EqualFold(base[:2], cand[:2]) {
				cand = base[:2] + cand[2:]
			}
		}
	}
	rel, err := filepath.Rel(base, cand)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isBlockedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	blockedHints := []string{
		"escapes workspace",
		"absolute file path",
		"absolute paths are not allowed",
		"drive-qualified file path",
		"symlink",
		"workspace directory",
		"requires workspace",
		"missing required input",
		"unknown input parameter",
		"invalid input",
		"invalid file",
		"not allowed",
	}
	for _, hint := range blockedHints {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

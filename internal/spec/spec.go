package spec

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"
)

// Default sandbox resource quotas and hard safety upper bounds per ADR-0003 and ADR-0018.
const (
	DefaultMemoryMB   int64   = 512
	DefaultCPUs       float64 = 1.0
	DefaultTmpfsMB    int64   = 64
	DefaultShmMB      int64   = 64
	DefaultPidsLimit  int64   = 256
	DefaultTimeoutSec int     = 300

	MaxMemoryMB   int64   = 16384
	MaxCPUs       float64 = 16.0
	MaxTmpfsMB    int64   = 4096
	MaxShmMB      int64   = 2048
	MaxPidsLimit  int64   = 2048
	MaxTimeoutSec int     = 3600
)

// NetworkMode defines the container network isolation policy for a skill.
type NetworkMode string

const (
	NetworkNone      NetworkMode = "none"
	NetworkAllowlist NetworkMode = "allowlist"
	NetworkFull      NetworkMode = "full"
)

// WorkspaceAccess defines how the host workspace is mounted into /workspace.
type WorkspaceAccess string

const (
	WorkspaceNone      WorkspaceAccess = "none"
	WorkspaceReadOnly  WorkspaceAccess = "ro"
	WorkspaceReadWrite WorkspaceAccess = "rw"
)

var (
	// identPattern matches safe skill names (e.g. "media-kit", "huashu-motion").
	// Double underscores ("__") are separately rejected because ADR-0002/ADR-0016
	// reserve "<skill>__exec" as the unified MCP namespace separator.
	identPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

	// secretKeyPattern matches standard uppercase environment variable names.
	secretKeyPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

	// digestPattern matches canonical OCI sha256 content digests.
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

	// domainPattern matches domain names or wildcard domains (e.g. "api.github.com", "*.example.com").
	domainPattern = regexp.MustCompile(`^(\*\.)?[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)+$`)
)

// forbiddenShellEntrypoints lists raw shell binaries banned as skill entrypoints
// per ADR-0016 to prevent bypassing argv-level command injection defenses.
var forbiddenShellEntrypoints = map[string]struct{}{
	"sh":         {},
	"bash":       {},
	"ash":        {},
	"dash":       {},
	"zsh":        {},
	"ksh":        {},
	"cmd":        {},
	"powershell": {},
	"pwsh":       {},
}

// SkillSpec represents the unified declarative skill.yaml contract (ADR-0015, ADR-0016, ADR-0018).
type SkillSpec struct {
	Name        string      `yaml:"name" json:"name"`
	Version     string      `yaml:"version" json:"version"`
	Description string      `yaml:"description" json:"description"`
	Image       string      `yaml:"image" json:"image"`
	Digest      string      `yaml:"digest,omitempty" json:"digest,omitempty"`
	Entrypoints []string    `yaml:"entrypoints" json:"entrypoints"`
	Permissions Permissions `yaml:"permissions" json:"permissions"`
}

// Permissions declares least-privilege sandbox capabilities requested by a skill.
type Permissions struct {
	Network        NetworkMode     `yaml:"network" json:"network"`
	AllowedDomains []string        `yaml:"allowed_domains,omitempty" json:"allowed_domains,omitempty"`
	Workspace      WorkspaceAccess `yaml:"workspace" json:"workspace"`
	Secrets        []string        `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	MemoryMB       int64           `yaml:"memory_mb,omitempty" json:"memory_mb,omitempty"`
	CPUs           float64         `yaml:"cpus,omitempty" json:"cpus,omitempty"`
	TmpfsMB        int64           `yaml:"tmpfs_mb,omitempty" json:"tmpfs_mb,omitempty"`
	ShmMB          int64           `yaml:"shm_mb,omitempty" json:"shm_mb,omitempty"`
	PidsLimit      int64           `yaml:"pids_limit,omitempty" json:"pids_limit,omitempty"`
	TimeoutSec     int             `yaml:"timeout_sec,omitempty" json:"timeout_sec,omitempty"`
}

// ApplyDefaults populates least-privilege defaults for omitted optional fields.
func (s *SkillSpec) ApplyDefaults() {
	if s.Permissions.Network == "" {
		s.Permissions.Network = NetworkNone
	}
	if s.Permissions.Workspace == "" {
		s.Permissions.Workspace = WorkspaceNone
	}
	if s.Permissions.MemoryMB == 0 {
		s.Permissions.MemoryMB = DefaultMemoryMB
	}
	if s.Permissions.CPUs == 0 {
		s.Permissions.CPUs = DefaultCPUs
	}
	if s.Permissions.TmpfsMB == 0 {
		s.Permissions.TmpfsMB = DefaultTmpfsMB
	}
	if s.Permissions.ShmMB == 0 {
		s.Permissions.ShmMB = DefaultShmMB
	}
	if s.Permissions.PidsLimit == 0 {
		s.Permissions.PidsLimit = DefaultPidsLimit
	}
	if s.Permissions.TimeoutSec == 0 {
		s.Permissions.TimeoutSec = DefaultTimeoutSec
	}
}

// HasEntrypoint reports whether entrypoint is explicitly whitelisted in SkillSpec.Entrypoints.
func (s *SkillSpec) HasEntrypoint(entrypoint string) bool {
	if s == nil {
		return false
	}
	for _, ep := range s.Entrypoints {
		if ep == entrypoint {
			return true
		}
	}
	return false
}

// BuildExecArgv validates that entrypoint is whitelisted and args are safe raw argv
// elements (no NUL bytes), returning the complete argv slice `[entrypoint, args...]`.
func (s *SkillSpec) BuildExecArgv(entrypoint string, args []string) ([]string, error) {
	if s == nil {
		return nil, errors.New("skill spec is nil")
	}
	if strings.TrimSpace(entrypoint) == "" {
		return nil, errors.New("entrypoint is required")
	}
	if !s.HasEntrypoint(entrypoint) {
		return nil, fmt.Errorf("entrypoint %q is not allowed by skill %q (allowed: %s)",
			entrypoint, s.Name, strings.Join(s.Entrypoints, ", "))
	}
	for i, arg := range args {
		if strings.ContainsRune(arg, '\x00') {
			return nil, fmt.Errorf("args[%d] must not contain NUL byte", i)
		}
	}
	argv := make([]string, 0, 1+len(args))
	argv = append(argv, entrypoint)
	argv = append(argv, args...)
	return argv, nil
}

// Validate applies defaults and checks that the SkillSpec satisfies core structural
// and security invariants.
func (s *SkillSpec) Validate() error {
	if s == nil {
		return errors.New("skill spec is nil")
	}
	s.ApplyDefaults()

	if err := validateIdentifier("skill name", s.Name); err != nil {
		return err
	}

	image := strings.TrimSpace(s.Image)
	if image == "" {
		return errors.New("skill image is required")
	}
	if strings.ContainsAny(image, " \t\r\n") {
		return fmt.Errorf("skill image must not contain whitespace: %q", s.Image)
	}

	if s.Digest != "" && !digestPattern.MatchString(s.Digest) {
		return fmt.Errorf("invalid image digest %q: expected sha256:<64 lowercase hex chars>", s.Digest)
	}

	if err := validateEntrypoints(s.Entrypoints); err != nil {
		return err
	}

	if err := validatePermissions(&s.Permissions); err != nil {
		return err
	}

	return nil
}

func validateIdentifier(label, val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("%s is required", label)
	}
	if strings.Contains(val, "__") {
		return fmt.Errorf("%s %q must not contain double underscores (\"__\" is reserved for MCP namespacing)", label, val)
	}
	if !identPattern.MatchString(val) {
		return fmt.Errorf("invalid %s %q: must match %s", label, val, identPattern.String())
	}
	return nil
}

func validateEntrypoints(entrypoints []string) error {
	if len(entrypoints) == 0 {
		return errors.New("skill must declare at least one entrypoint")
	}
	seen := make(map[string]struct{}, len(entrypoints))
	for i, ep := range entrypoints {
		if strings.TrimSpace(ep) == "" {
			return fmt.Errorf("entrypoints[%d] must not be empty", i)
		}
		if strings.ContainsAny(ep, " \t\r\n\x00\\") {
			return fmt.Errorf("invalid entrypoint %q: must not contain whitespace, backslashes, or NUL bytes", ep)
		}
		for _, seg := range strings.Split(ep, "/") {
			if seg == ".." {
				return fmt.Errorf("invalid entrypoint %q: path traversal ('..') is forbidden", ep)
			}
		}
		if isForbiddenShellEntrypoint(ep) {
			return fmt.Errorf("entrypoint %q is forbidden: raw shell binaries cannot be declared as skill entrypoints", ep)
		}
		if _, dup := seen[ep]; dup {
			return fmt.Errorf("duplicate entrypoint %q", ep)
		}
		seen[ep] = struct{}{}
	}
	return nil
}

func isForbiddenShellEntrypoint(ep string) bool {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(ep, `\`, "/")))
	base = strings.TrimSuffix(base, ".exe")
	_, forbidden := forbiddenShellEntrypoints[base]
	return forbidden
}

func validatePermissions(p *Permissions) error {
	switch p.Network {
	case NetworkNone, NetworkAllowlist, NetworkFull:
	default:
		return fmt.Errorf("invalid network mode: %q", p.Network)
	}

	if p.Network == NetworkAllowlist {
		if len(p.AllowedDomains) == 0 {
			return errors.New("permissions.allowed_domains must not be empty when network mode is \"allowlist\"")
		}
		for _, d := range p.AllowedDomains {
			if !domainPattern.MatchString(d) {
				return fmt.Errorf("invalid allowed domain %q", d)
			}
		}
	} else if len(p.AllowedDomains) > 0 {
		return fmt.Errorf("permissions.allowed_domains is only valid when network mode is %q (got %q)", NetworkAllowlist, p.Network)
	}

	switch p.Workspace {
	case WorkspaceNone, WorkspaceReadOnly, WorkspaceReadWrite:
	default:
		return fmt.Errorf("invalid workspace access: %q", p.Workspace)
	}

	seenSecrets := make(map[string]struct{}, len(p.Secrets))
	for _, key := range p.Secrets {
		if !secretKeyPattern.MatchString(key) {
			return fmt.Errorf("invalid secret name %q: must match %s", key, secretKeyPattern.String())
		}
		if _, dup := seenSecrets[key]; dup {
			return fmt.Errorf("duplicate secret name %q", key)
		}
		seenSecrets[key] = struct{}{}
	}

	if p.MemoryMB < 0 || p.MemoryMB > MaxMemoryMB {
		return fmt.Errorf("permissions.memory_mb must be between 1 and %d, got %d", MaxMemoryMB, p.MemoryMB)
	}
	if math.IsNaN(p.CPUs) || math.IsInf(p.CPUs, 0) || p.CPUs < 0 || p.CPUs > MaxCPUs {
		return fmt.Errorf("permissions.cpus must be > 0 and <= %.0f, got %v", MaxCPUs, p.CPUs)
	}
	if p.TmpfsMB < 0 || p.TmpfsMB > MaxTmpfsMB {
		return fmt.Errorf("permissions.tmpfs_mb must be between 1 and %d, got %d", MaxTmpfsMB, p.TmpfsMB)
	}
	if p.ShmMB < 0 || p.ShmMB > MaxShmMB {
		return fmt.Errorf("permissions.shm_mb must be between 1 and %d, got %d", MaxShmMB, p.ShmMB)
	}
	if p.PidsLimit < 0 || p.PidsLimit > MaxPidsLimit {
		return fmt.Errorf("permissions.pids_limit must be between 1 and %d, got %d", MaxPidsLimit, p.PidsLimit)
	}
	if p.TimeoutSec < 0 || p.TimeoutSec > MaxTimeoutSec {
		return fmt.Errorf("permissions.timeout_sec must be between 1 and %d, got %d", MaxTimeoutSec, p.TimeoutSec)
	}

	return nil
}

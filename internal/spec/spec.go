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

// InputType defines supported parameter types for a skill tool.
type InputType string

const (
	InputString  InputType = "string"
	InputInteger InputType = "integer"
	InputBoolean InputType = "boolean"
	InputFile    InputType = "file"
)

var (
	// identPattern matches safe skill and tool names (e.g. "media-kit", "probe_video").
	// Double underscores ("__") are separately rejected because ADR-0002 reserves
	// "<skill>__<tool>" as the unified MCP namespace separator.
	identPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

	// paramNamePattern matches valid Go template identifier names for tool inputs.
	paramNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)

	// secretKeyPattern matches standard uppercase environment variable names.
	secretKeyPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

	// digestPattern matches canonical OCI sha256 content digests.
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

	// domainPattern matches domain names or wildcard domains (e.g. "api.github.com", "*.example.com").
	domainPattern = regexp.MustCompile(`^(\*\.)?[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)+$`)
)

// SkillSpec represents the declarative skill.yaml contract.
type SkillSpec struct {
	Name        string      `yaml:"name" json:"name"`
	Version     string      `yaml:"version" json:"version"`
	Description string      `yaml:"description" json:"description"`
	Image       string      `yaml:"image" json:"image"`
	Digest      string      `yaml:"digest,omitempty" json:"digest,omitempty"`
	Permissions Permissions `yaml:"permissions" json:"permissions"`
	Tools       []ToolSpec  `yaml:"tools,omitempty" json:"tools,omitempty"`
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

// ToolSpec defines a single tool exposed by a command-mode skill.
type ToolSpec struct {
	Name        string               `yaml:"name" json:"name"`
	Description string               `yaml:"description" json:"description"`
	Inputs      map[string]InputSpec `yaml:"inputs,omitempty" json:"inputs,omitempty"`
	Command     []string             `yaml:"command" json:"command"`
}

// InputSpec defines a parameter schema for a tool.
type InputSpec struct {
	Type        InputType       `yaml:"type" json:"type"`
	Description string          `yaml:"description,omitempty" json:"description,omitempty"`
	Required    bool            `yaml:"required,omitempty" json:"required,omitempty"`
	Default     any             `yaml:"default,omitempty" json:"default,omitempty"`
	Access      WorkspaceAccess `yaml:"access,omitempty" json:"access,omitempty"` // applicable when Type == InputFile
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
	for i := range s.Tools {
		for name, in := range s.Tools[i].Inputs {
			if in.Type == InputFile && in.Access == "" {
				in.Access = WorkspaceReadOnly
				s.Tools[i].Inputs[name] = in
			}
		}
	}
}

// FindTool looks up a declared tool by name.
func (s *SkillSpec) FindTool(name string) (*ToolSpec, bool) {
	for i := range s.Tools {
		if s.Tools[i].Name == name {
			return &s.Tools[i], true
		}
	}
	return nil, false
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

	if err := validatePermissions(&s.Permissions); err != nil {
		return err
	}

	if len(s.Tools) == 0 {
		return errors.New("skill must declare at least one tool")
	}

	seenTools := make(map[string]struct{}, len(s.Tools))
	for i := range s.Tools {
		tool := &s.Tools[i]
		if err := validateIdentifier("tool name", tool.Name); err != nil {
			return fmt.Errorf("tools[%d]: %w", i, err)
		}
		if _, dup := seenTools[tool.Name]; dup {
			return fmt.Errorf("duplicate tool name: %q", tool.Name)
		}
		seenTools[tool.Name] = struct{}{}

		if err := validateTool(tool, s.Permissions.Workspace); err != nil {
			return fmt.Errorf("tool %q: %w", tool.Name, err)
		}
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
		return fmt.Errorf("permissions.cpus must be between 0 and %.0f, got %v", MaxCPUs, p.CPUs)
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

func validateTool(t *ToolSpec, skillWorkspace WorkspaceAccess) error {
	dummyData := make(map[string]any, len(t.Inputs))

	for paramName, in := range t.Inputs {
		if !paramNamePattern.MatchString(paramName) {
			return fmt.Errorf("invalid input parameter name %q", paramName)
		}

		switch in.Type {
		case InputString:
			dummyData[paramName] = "sample"
		case InputInteger:
			dummyData[paramName] = int64(0)
		case InputBoolean:
			dummyData[paramName] = false
		case InputFile:
			dummyData[paramName] = "sample.dat"
			switch in.Access {
			case WorkspaceReadOnly, WorkspaceReadWrite:
			default:
				return fmt.Errorf("input %q: invalid file access %q (expected \"ro\" or \"rw\")", paramName, in.Access)
			}
			if skillWorkspace == WorkspaceNone {
				return fmt.Errorf("input %q requires workspace file access, but skill permissions.workspace is %q", paramName, WorkspaceNone)
			}
			if in.Access == WorkspaceReadWrite && skillWorkspace == WorkspaceReadOnly {
				return fmt.Errorf("input %q requests %q access, exceeding skill permissions.workspace %q", paramName, WorkspaceReadWrite, WorkspaceReadOnly)
			}
		default:
			return fmt.Errorf("input %q: invalid type %q", paramName, in.Type)
		}

		if in.Type != InputFile && in.Access != "" {
			return fmt.Errorf("input %q: access modifier is only valid for type %q", paramName, InputFile)
		}

		if in.Default != nil {
			if _, err := normalizeValue(in.Type, in.Default); err != nil {
				return fmt.Errorf("input %q has invalid default value: %w", paramName, err)
			}
		}
	}

	if len(t.Command) == 0 {
		return errors.New("command must not be empty")
	}
	if strings.TrimSpace(t.Command[0]) == "" {
		return errors.New("command executable (argv[0]) must not be empty")
	}
	if isUnsafeShellEval(t.Command) {
		return errors.New("interpolating template variables into a shell '-c' command string is forbidden; pass arguments as distinct argv elements")
	}
	for idx, rawArg := range t.Command {
		if _, err := renderSingleArg(t.Name, idx, rawArg, dummyData); err != nil {
			return fmt.Errorf("invalid command template at argv[%d]: %w", idx, err)
		}
	}

	return nil
}

// isUnsafeShellEval rejects `sh -c "...{{.input}}..."` patterns that violate
// AGENTS.md command-injection prevention rules.
func isUnsafeShellEval(cmd []string) bool {
	if len(cmd) < 3 {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(cmd[0], `\`, "/")))
	base = strings.TrimSuffix(base, ".exe")
	switch base {
	case "sh", "bash", "ash", "dash", "zsh", "ksh", "cmd", "powershell", "pwsh":
	default:
		return false
	}
	for i := 1; i < len(cmd)-1; i++ {
		flag := cmd[i]
		if flag == "-c" || flag == "/c" || flag == "/C" || strings.EqualFold(flag, "-Command") ||
			(strings.HasPrefix(flag, "-") && !strings.HasPrefix(flag, "--") && strings.Contains(flag, "c")) {
			for _, scriptPart := range cmd[i+1:] {
				if strings.Contains(scriptPart, "{{") {
					return true
				}
			}
		}
	}
	return false
}

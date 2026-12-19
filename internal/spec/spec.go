package spec

import (
	"errors"
	"fmt"
	"strings"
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

// SkillSpec represents the declarative skill.yaml contract.
type SkillSpec struct {
	Name        string      `yaml:"name" json:"name"`
	Version     string      `yaml:"version" json:"version"`
	Description string      `yaml:"description" json:"description"`
	Image       string      `yaml:"image" json:"image"`
	Digest      string      `yaml:"digest,omitempty" json:"digest,omitempty"`
	Mode        string      `yaml:"mode,omitempty" json:"mode,omitempty"` // "command" (default) or "mcp-stdio"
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

// Validate checks that the SkillSpec satisfies core structural and security invariants.
func (s *SkillSpec) Validate() error {
	if strings.TrimSpace(s.Name) == "" {
		return errors.New("skill name is required")
	}
	if strings.TrimSpace(s.Image) == "" {
		return errors.New("skill image is required")
	}
	if s.Permissions.Network == "" {
		s.Permissions.Network = NetworkNone
	}
	switch s.Permissions.Network {
	case NetworkNone, NetworkAllowlist, NetworkFull:
	default:
		return fmt.Errorf("invalid network mode: %q", s.Permissions.Network)
	}
	if s.Permissions.Workspace == "" {
		s.Permissions.Workspace = WorkspaceNone
	}
	switch s.Permissions.Workspace {
	case WorkspaceNone, WorkspaceReadOnly, WorkspaceReadWrite:
	default:
		return fmt.Errorf("invalid workspace access: %q", s.Permissions.Workspace)
	}
	if s.Mode == "" {
		s.Mode = "command"
	}
	if s.Mode == "command" && len(s.Tools) == 0 {
		return errors.New("command-mode skill must declare at least one tool")
	}
	return nil
}

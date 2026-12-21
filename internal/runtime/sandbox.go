package runtime

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/strslice"

	"github.com/tohku/skrun/internal/spec"
)

// Container labels and sandbox security defaults.
const (
	LabelManagedBy    = "managed-by"
	ManagedByValue    = "skrun"
	LabelSkillName    = "skrun.skill"
	LabelSkillVersion = "skrun.version"
	LabelSkillMode    = "skrun.mode"

	DefaultWarmPoolTTL = 5 * time.Minute
	DefaultPidsLimit   = int64(256)
	DefaultStopTimeout = 2 // seconds
	DefaultTmpfsSpec   = "rw,noexec,nosuid,size=64m"

	ContainerWorkspaceDir = "/workspace"
	ContainerFallbackDir  = "/tmp"
)

// keepAliveScript overrides custom image ENTRYPOINTs (such as `ENTRYPOINT ["ffmpeg"]`)
// so warm-pool containers stay alive with minimal overhead and exit immediately on SIGTERM.
const keepAliveScript = "trap 'exit 0' TERM INT; while :; do sleep 3600; done"

// resolveImageReference pins the image reference to sha256 digest when declared in skill.yaml.
func resolveImageReference(imageName, digest string) (string, error) {
	img := strings.TrimSpace(imageName)
	if img == "" {
		return "", fmt.Errorf("skill image is required")
	}
	if digest == "" {
		return img, nil
	}
	if atIdx := strings.Index(img, "@"); atIdx != -1 {
		existingDigest := img[atIdx+1:]
		if existingDigest != digest {
			return "", fmt.Errorf("image reference digest %q conflicts with declared digest %q", existingDigest, digest)
		}
		return img, nil
	}
	return img + "@" + digest, nil
}

type sandboxBase struct {
	netDisabled bool
	workingDir  string
	hostCfg     *container.HostConfig
	extraEnv    []string
}

func buildSandboxBase(skill *spec.SkillSpec, workspaceHostDir string, allowlist *allowlistBinding) (*sandboxBase, error) {
	var (
		netDisabled bool
		netMode     container.NetworkMode
		extraHosts  []string
		extraEnv    []string
	)
	switch skill.Permissions.Network {
	case "", spec.NetworkNone:
		netDisabled = true
		netMode = "none"
	case spec.NetworkFull:
		netDisabled = false
		netMode = "default"
	case spec.NetworkAllowlist:
		// Fail-closed: never silently downgrade domain allowlist to full network access.
		if allowlist == nil || strings.TrimSpace(allowlist.networkName) == "" {
			return nil, fmt.Errorf("skill %q requests network mode %q, which requires the outbound domain-filtering proxy (not enabled); refusing to fall back to unrestricted network", skill.Name, spec.NetworkAllowlist)
		}
		netDisabled = false
		netMode = container.NetworkMode(allowlist.networkName)
		extraHosts = []string{DefaultProxyGatewayHost + ":host-gateway"}
		extraEnv = append([]string(nil), allowlist.proxyEnv...)
	default:
		return nil, fmt.Errorf("unsupported network mode %q", skill.Permissions.Network)
	}

	var (
		mounts     []mount.Mount
		workingDir = ContainerFallbackDir
	)
	switch skill.Permissions.Workspace {
	case "", spec.WorkspaceNone:
		// No host directory mounted by default.
	case spec.WorkspaceReadOnly, spec.WorkspaceReadWrite:
		if strings.TrimSpace(workspaceHostDir) == "" {
			return nil, fmt.Errorf("skill %q requires workspace mount (%s), but no workspace directory was provided", skill.Name, skill.Permissions.Workspace)
		}
		mounts = []mount.Mount{
			{
				Type:     mount.TypeBind,
				Source:   workspaceHostDir,
				Target:   ContainerWorkspaceDir,
				ReadOnly: skill.Permissions.Workspace == spec.WorkspaceReadOnly,
			},
		}
		workingDir = ContainerWorkspaceDir
	default:
		return nil, fmt.Errorf("unsupported workspace access %q", skill.Permissions.Workspace)
	}

	memMB := skill.Permissions.MemoryMB
	if memMB <= 0 {
		memMB = spec.DefaultMemoryMB
	}
	memBytes := memMB * 1024 * 1024

	cpus := skill.Permissions.CPUs
	if cpus <= 0 {
		cpus = spec.DefaultCPUs
	}
	nanoCPUs := int64(math.Round(cpus * 1e9))

	pidsLimit := DefaultPidsLimit

	hostCfg := &container.HostConfig{
		NetworkMode:    netMode,
		ExtraHosts:     extraHosts,
		CapDrop:        strslice.StrSlice{"ALL"},
		Privileged:     false,
		ReadonlyRootfs: true,
		SecurityOpt:    []string{"no-new-privileges:true"},
		Tmpfs: map[string]string{
			"/tmp": DefaultTmpfsSpec,
		},
		Mounts: mounts,
		Resources: container.Resources{
			Memory:     memBytes,
			MemorySwap: memBytes,
			NanoCPUs:   nanoCPUs,
			PidsLimit:  &pidsLimit,
		},
	}

	return &sandboxBase{
		netDisabled: netDisabled,
		workingDir:  workingDir,
		hostCfg:     hostCfg,
		extraEnv:    extraEnv,
	}, nil
}

// buildSandboxConfigs constructs least-privilege Docker Config and HostConfig
// for mode: "command" warm-pool containers enforcing ADR-0001, ADR-0003, and ADR-0011.
func buildSandboxConfigs(skill *spec.SkillSpec, imageRef, workspaceHostDir string, allowlist *allowlistBinding) (*container.Config, *container.HostConfig, error) {
	base, err := buildSandboxBase(skill, workspaceHostDir, allowlist)
	if err != nil {
		return nil, nil, err
	}

	stopTimeout := DefaultStopTimeout
	cfg := &container.Config{
		Image:           imageRef,
		Env:             base.extraEnv,
		Entrypoint:      strslice.StrSlice{"/bin/sh", "-c"},
		Cmd:             strslice.StrSlice{keepAliveScript},
		WorkingDir:      base.workingDir,
		NetworkDisabled: base.netDisabled,
		Tty:             false,
		OpenStdin:       false,
		StopTimeout:     &stopTimeout,
		Labels: map[string]string{
			LabelManagedBy:    ManagedByValue,
			LabelSkillName:    skill.Name,
			LabelSkillVersion: skill.Version,
			LabelSkillMode:    spec.ModeCommand,
		},
	}

	return cfg, base.hostCfg, nil
}

// buildMCPStdioSandboxConfigs constructs least-privilege Docker Config and HostConfig
// for mode: "mcp-stdio" attached containers enforcing ADR-0003, ADR-0008, and ADR-0011.
func buildMCPStdioSandboxConfigs(skill *spec.SkillSpec, imageRef, workspaceHostDir string, env []string, allowlist *allowlistBinding) (*container.Config, *container.HostConfig, error) {
	base, err := buildSandboxBase(skill, workspaceHostDir, allowlist)
	if err != nil {
		return nil, nil, err
	}

	combinedEnv := make([]string, 0, len(base.extraEnv)+len(env))
	combinedEnv = append(combinedEnv, base.extraEnv...)
	combinedEnv = append(combinedEnv, env...)

	stopTimeout := DefaultStopTimeout
	cfg := &container.Config{
		Image:           imageRef,
		Env:             combinedEnv,
		WorkingDir:      base.workingDir,
		NetworkDisabled: base.netDisabled,
		Tty:             false,
		OpenStdin:       true,
		StdinOnce:       false,
		AttachStdin:     true,
		AttachStdout:    true,
		AttachStderr:    true,
		StopTimeout:     &stopTimeout,
		Labels: map[string]string{
			LabelManagedBy:    ManagedByValue,
			LabelSkillName:    skill.Name,
			LabelSkillVersion: skill.Version,
			LabelSkillMode:    spec.ModeMCPStdio,
		},
	}

	// Optional top-level command overrides image ENTRYPOINT/CMD cleanly without shell wrapping.
	if len(skill.Command) > 0 {
		cfg.Entrypoint = strslice.StrSlice{skill.Command[0]}
		if len(skill.Command) > 1 {
			cfg.Cmd = strslice.StrSlice(skill.Command[1:])
		}
	}

	return cfg, base.hostCfg, nil
}

// filterAllowedSecrets builds a sorted KEY=VALUE slice containing strictly the secrets
// explicitly whitelisted in skill.Permissions.Secrets. Never log the returned values.
func filterAllowedSecrets(skill *spec.SkillSpec, provided map[string]string) []string {
	if len(skill.Permissions.Secrets) == 0 || len(provided) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(skill.Permissions.Secrets))
	for _, k := range skill.Permissions.Secrets {
		allowed[k] = struct{}{}
	}

	var keys []string
	for k := range provided {
		if _, ok := allowed[k]; ok {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)

	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+provided[k])
	}
	return env
}

// computeSandboxFingerprint returns a deterministic key summarizing every property
// that requires recreating a warm-pool container when changed.
func computeSandboxFingerprint(skill *spec.SkillSpec, imageRef, workspaceHostDir string) string {
	domains := append([]string(nil), skill.Permissions.AllowedDomains...)
	sort.Strings(domains)
	return fmt.Sprintf(
		"img=%s|net=%s|dom=%s|ws=%s|dir=%s|mem=%d|cpu=%.4f",
		imageRef,
		skill.Permissions.Network,
		strings.Join(domains, ","),
		skill.Permissions.Workspace,
		workspaceHostDir,
		skill.Permissions.MemoryMB,
		skill.Permissions.CPUs,
	)
}

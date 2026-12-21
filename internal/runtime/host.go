package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type dockerCLIConfig struct {
	CurrentContext string `json:"currentContext"`
}

type dockerContextMeta struct {
	Endpoints map[string]struct {
		Host string `json:"Host"`
	} `json:"Endpoints"`
}

// resolveDockerHost discovers the active local container engine endpoint when DOCKER_HOST
// is not explicitly set:
//  1. Active Docker CLI context ($DOCKER_CONTEXT or ~/.docker/config.json -> contexts/meta)
//  2. Well-known platform engine endpoints (Docker Desktop, OrbStack, Colima, Podman)
func resolveDockerHost() string {
	if strings.TrimSpace(os.Getenv("DOCKER_HOST")) != "" {
		return ""
	}

	homeDir, _ := os.UserHomeDir()
	dockerCfgDir := strings.TrimSpace(os.Getenv("DOCKER_CONFIG"))
	if dockerCfgDir == "" && homeDir != "" {
		dockerCfgDir = filepath.Join(homeDir, ".docker")
	}

	if host := resolveDockerContextHost(dockerCfgDir, os.Getenv("DOCKER_CONTEXT")); host != "" {
		return host
	}

	return probeWellKnownEngineHost(runtime.GOOS, homeDir, os.Getenv("XDG_RUNTIME_DIR"))
}

// resolveDockerContextHost resolves the Docker endpoint host from Docker CLI context metadata.
func resolveDockerContextHost(dockerCfgDir, contextOverride string) string {
	if strings.TrimSpace(dockerCfgDir) == "" {
		return ""
	}

	ctxName := strings.TrimSpace(contextOverride)
	if ctxName == "" {
		rawCfg, err := os.ReadFile(filepath.Join(dockerCfgDir, "config.json"))
		if err != nil {
			return ""
		}
		var cfg dockerCLIConfig
		if err := json.Unmarshal(rawCfg, &cfg); err != nil {
			return ""
		}
		ctxName = strings.TrimSpace(cfg.CurrentContext)
	}
	if ctxName == "" || ctxName == "default" {
		return ""
	}

	sum := sha256.Sum256([]byte(ctxName))
	metaPath := filepath.Join(dockerCfgDir, "contexts", "meta", hex.EncodeToString(sum[:]), "meta.json")
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		return ""
	}
	var meta dockerContextMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return ""
	}
	if ep, ok := meta.Endpoints["docker"]; ok {
		return strings.TrimSpace(ep.Host)
	}
	return ""
}

func probeWellKnownEngineHost(goos, homeDir, xdgRuntimeDir string) string {
	switch goos {
	case "windows":
		// Prefer Docker Desktop Linux engine named pipe when default pipe is absent.
		if pathExists(`\\.\pipe\docker_engine`) {
			return "npipe:////./pipe/docker_engine"
		}
		if pathExists(`\\.\pipe\dockerDesktopLinuxEngine`) {
			return "npipe:////./pipe/dockerDesktopLinuxEngine"
		}
		return ""

	case "darwin", "linux":
		var candidates []string
		if homeDir != "" {
			candidates = append(candidates,
				filepath.Join(homeDir, ".docker", "run", "docker.sock"),
				filepath.Join(homeDir, ".orbstack", "run", "docker.sock"),
				filepath.Join(homeDir, ".colima", "default", "docker.sock"),
			)
		}
		candidates = append(candidates, "/var/run/docker.sock")
		if xdgRuntimeDir != "" {
			candidates = append(candidates, filepath.Join(xdgRuntimeDir, "podman", "podman.sock"))
		}
		for _, sock := range candidates {
			if pathExists(sock) {
				return "unix://" + sock
			}
		}
		return ""

	default:
		return ""
	}
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

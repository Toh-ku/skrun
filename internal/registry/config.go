package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const homeConfigFilename = "config.json"

// SyncClientConfig persists an explicitly enabled per-client SKILL.md sync target in $SKRUN_HOME/config.json.
type SyncClientConfig struct {
	ID          ClientID `json:"id"`
	DisplayName string   `json:"display_name,omitempty"`
	SkillsDir   string   `json:"skills_dir"`
}

// TapConfig persists metadata for a registered remote Git Tap repository in $SKRUN_HOME/config.json.
type TapConfig struct {
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	Branch    string    `json:"branch,omitempty"`
	Commit    string    `json:"commit,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// HomeConfig stores persistent user preferences under $SKRUN_HOME/config.json.
type HomeConfig struct {
	SyncClients []SyncClientConfig `json:"sync_clients,omitempty"`
	Taps        []TapConfig        `json:"taps,omitempty"`
}

func loadHomeConfig(homeDir string) (*HomeConfig, error) {
	cfgPath := filepath.Join(homeDir, homeConfigFilename)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &HomeConfig{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", cfgPath, err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return &HomeConfig{}, nil
	}
	var cfg HomeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", cfgPath, err)
	}
	return &cfg, nil
}

func saveHomeConfig(homeDir string, cfg *HomeConfig) error {
	if cfg == nil {
		cfg = &HomeConfig{}
	}
	sort.Slice(cfg.SyncClients, func(i, j int) bool {
		return cfg.SyncClients[i].ID < cfg.SyncClients[j].ID
	})
	sort.Slice(cfg.Taps, func(i, j int) bool {
		return cfg.Taps[i].Name < cfg.Taps[j].Name
	})
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		return fmt.Errorf("create skrun home dir %q: %w", homeDir, err)
	}
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal home config: %w", err)
	}
	encoded = append(encoded, '\n')
	cfgPath := filepath.Join(homeDir, homeConfigFilename)
	if err := writeFileAtomic(cfgPath, encoded, 0o644); err != nil {
		return fmt.Errorf("persist %s: %w", cfgPath, err)
	}
	return nil
}

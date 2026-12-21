package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultVaultFilename stores the AES-256-GCM encrypted vault under $SKRUN_HOME.
	DefaultVaultFilename = "secrets.enc"
	// DefaultMasterKeyFilename stores the locally generated 32-byte key under $SKRUN_HOME.
	DefaultMasterKeyFilename = "master.key"
	// EnvMasterKey optionally overrides the local master key file with a hex key or passphrase.
	EnvMasterKey = "SKRUN_MASTER_KEY"

	// ScopeGlobal indicates a global secret requiring explicit per-skill grant before injection.
	ScopeGlobal = "global"
)

var (
	// ErrSecretNotFound is returned when deleting or granting a secret key that does not exist.
	ErrSecretNotFound = errors.New("secret not found")
	// ErrInvalidVaultKey is returned when the master key or passphrase cannot authenticate the vault.
	ErrInvalidVaultKey = errors.New("invalid vault master key or corrupted vault")

	secretKeyPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	skillNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// EntryMeta summarizes a stored secret without exposing its plaintext value.
type EntryMeta struct {
	Key           string    `json:"key"`
	Scope         string    `json:"scope"` // "global" or "skill:<name>"
	GrantedSkills []string  `json:"granted_skills,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Store manages encrypted secrets and enforces per-skill least-privilege isolation (ADR-0010).
type Store interface {
	Set(ctx context.Context, key, value string) error
	SetForSkill(ctx context.Context, skillName, key, value string) error
	GetForSkill(ctx context.Context, skillName string, allowedKeys []string) (map[string]string, error)
	Grant(ctx context.Context, skillName, key string) error
	Revoke(ctx context.Context, skillName, key string) error
	Delete(ctx context.Context, key string) error
	DeleteForSkill(ctx context.Context, skillName, key string) error
	List(ctx context.Context) ([]EntryMeta, error)
}

// ValidateKey checks that key matches standard uppercase environment variable naming.
func ValidateKey(key string) error {
	if !secretKeyPattern.MatchString(key) {
		return fmt.Errorf("invalid secret key %q: must match %s", key, secretKeyPattern.String())
	}
	return nil
}

// ValidateSkillName checks that skillName is a valid skrun skill identifier.
func ValidateSkillName(name string) error {
	if strings.Contains(name, "__") || !skillNamePattern.MatchString(name) {
		return fmt.Errorf("invalid skill name %q", name)
	}
	return nil
}

// DefaultHomeDir resolves $SKRUN_HOME or ~/.skrun.
func DefaultHomeDir(override string) (string, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		if custom := strings.TrimSpace(os.Getenv("SKRUN_HOME")); custom != "" {
			dir = custom
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("resolve user home directory: %w", err)
			}
			dir = filepath.Join(home, ".skrun")
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve skrun home directory %q: %w", dir, err)
	}
	return filepath.Clean(abs), nil
}

// DefaultVaultPath returns `<homeDir>/secrets.enc`.
func DefaultVaultPath(homeDir string) (string, error) {
	dir, err := DefaultHomeDir(homeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, DefaultVaultFilename), nil
}

// ResolveSkillSecrets resolves secrets declared in skill.Permissions.Secrets by first
// querying the encrypted Secret Broker (enforcing explicit per-skill grants) and falling
// back to host environment variables for declared keys not yet stored in the vault.
// It returns the resolved secret map and the list of keys served via env fallback.
func ResolveSkillSecrets(
	ctx context.Context,
	store Store,
	skillName string,
	allowedKeys []string,
	getenv func(string) (string, bool),
) (resolved map[string]string, envFallback []string, err error) {
	if len(allowedKeys) == 0 {
		return nil, nil, nil
	}

	resolved = make(map[string]string, len(allowedKeys))
	if store != nil {
		fromVault, verr := store.GetForSkill(ctx, skillName, allowedKeys)
		if verr != nil {
			return nil, nil, verr
		}
		for k, v := range fromVault {
			if v != "" {
				resolved[k] = v
			}
		}
	}

	if getenv != nil {
		for _, k := range allowedKeys {
			if _, ok := resolved[k]; ok {
				continue
			}
			if val, ok := getenv(k); ok && val != "" {
				resolved[k] = val
				envFallback = append(envFallback, k)
			}
		}
	}

	if len(resolved) == 0 {
		return nil, envFallback, nil
	}
	return resolved, envFallback, nil
}

package secret

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	aes256KeyBytes = 32
	vaultSaltBytes = 16

	kdfRaw      = "raw"
	kdfArgon2id = "argon2id"

	// OWASP-aligned Argon2id parameters for passphrase-derived master keys.
	argon2Time    uint32 = 3
	argon2Memory  uint32 = 64 * 1024 // 64 MiB
	argon2Threads uint8  = 4
)

// MasterKeyProvider supplies a 32-byte AES-256 key to encrypt or decrypt the local vault.
type MasterKeyProvider interface {
	// ResolveKey returns a 32-byte AES-256 key and the KDF label ("raw" or "argon2id").
	// If createIfMissing is true and no local key exists yet, the provider may generate one.
	ResolveKey(ctx context.Context, salt []byte, createIfMissing bool) (key []byte, kdf string, err error)
	// Mode describes the active key provider mode for diagnostics (never containing key bytes).
	Mode() string
}

// FileMasterKeyProvider resolves the vault key from $SKRUN_MASTER_KEY when set,
// otherwise reading (or lazily generating) a 0o600 local hex key file ($SKRUN_HOME/master.key).
type FileMasterKeyProvider struct {
	keyPath string
	getenv  func(string) (string, bool)
}

// NewFileMasterKeyProvider constructs a FileMasterKeyProvider targeting keyPath.
func NewFileMasterKeyProvider(keyPath string, getenv func(string) (string, bool)) *FileMasterKeyProvider {
	if getenv == nil {
		getenv = os.LookupEnv
	}
	return &FileMasterKeyProvider{
		keyPath: filepath.Clean(keyPath),
		getenv:  getenv,
	}
}

func (p *FileMasterKeyProvider) Mode() string {
	if p.getenv != nil {
		if v, ok := p.getenv(EnvMasterKey); ok && strings.TrimSpace(v) != "" {
			return "env:" + EnvMasterKey
		}
	}
	return "local-key-file"
}

func (p *FileMasterKeyProvider) ResolveKey(ctx context.Context, salt []byte, createIfMissing bool) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}

	if p.getenv != nil {
		if rawEnv, ok := p.getenv(EnvMasterKey); ok && strings.TrimSpace(rawEnv) != "" {
			return parseOrDeriveEnvKey(strings.TrimSpace(rawEnv), salt)
		}
	}

	raw, err := os.ReadFile(p.keyPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("read master key file %q: %w", p.keyPath, err)
		}
		if !createIfMissing {
			return nil, "", fmt.Errorf("%w: master key file %q not found", ErrInvalidVaultKey, p.keyPath)
		}
		key := make([]byte, aes256KeyBytes)
		if _, rerr := io.ReadFull(rand.Reader, key); rerr != nil {
			return nil, "", fmt.Errorf("generate random master key: %w", rerr)
		}
		encoded := []byte(hex.EncodeToString(key) + "\n")
		if werr := writeFileAtomic(p.keyPath, encoded, 0o600); werr != nil {
			return nil, "", fmt.Errorf("persist master key file %q: %w", p.keyPath, werr)
		}
		return key, kdfRaw, nil
	}

	decoded, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(decoded) != aes256KeyBytes {
		return nil, "", fmt.Errorf("%w: master key file %q must contain 64 hex chars", ErrInvalidVaultKey, p.keyPath)
	}
	return decoded, kdfRaw, nil
}

// PassphraseMasterKeyProvider derives a 32-byte AES-256 key from a user passphrase using Argon2id.
type PassphraseMasterKeyProvider struct {
	passphrase string
}

// NewPassphraseMasterKeyProvider creates an Argon2id passphrase-backed MasterKeyProvider.
func NewPassphraseMasterKeyProvider(passphrase string) (*PassphraseMasterKeyProvider, error) {
	if passphrase == "" {
		return nil, errors.New("passphrase must not be empty")
	}
	return &PassphraseMasterKeyProvider{passphrase: passphrase}, nil
}

func (p *PassphraseMasterKeyProvider) Mode() string { return "passphrase-argon2id" }

func (p *PassphraseMasterKeyProvider) ResolveKey(ctx context.Context, salt []byte, _ bool) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if len(salt) < vaultSaltBytes {
		return nil, "", errors.New("argon2id salt is too short")
	}
	key := argon2.IDKey([]byte(p.passphrase), salt, argon2Time, argon2Memory, argon2Threads, aes256KeyBytes)
	return key, kdfArgon2id, nil
}

// StaticMasterKeyProvider wraps an explicit 32-byte key (primarily for testing or custom integrations).
type StaticMasterKeyProvider struct {
	key []byte
}

// NewStaticMasterKeyProvider creates a provider using an exact 32-byte AES-256 key.
func NewStaticMasterKeyProvider(key []byte) (*StaticMasterKeyProvider, error) {
	if len(key) != aes256KeyBytes {
		return nil, fmt.Errorf("static master key must be exactly %d bytes (got %d)", aes256KeyBytes, len(key))
	}
	cp := append([]byte(nil), key...)
	return &StaticMasterKeyProvider{key: cp}, nil
}

func (p *StaticMasterKeyProvider) Mode() string { return "static" }

func (p *StaticMasterKeyProvider) ResolveKey(ctx context.Context, _ []byte, _ bool) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	return append([]byte(nil), p.key...), kdfRaw, nil
}

func parseOrDeriveEnvKey(raw string, salt []byte) ([]byte, string, error) {
	if len(raw) == aes256KeyBytes*2 {
		if decoded, err := hex.DecodeString(raw); err == nil && len(decoded) == aes256KeyBytes {
			return decoded, kdfRaw, nil
		}
	}
	if len(salt) < vaultSaltBytes {
		return nil, "", errors.New("argon2id salt is too short")
	}
	key := argon2.IDKey([]byte(raw), salt, argon2Time, argon2Memory, argon2Threads, aes256KeyBytes)
	return key, kdfArgon2id, nil
}

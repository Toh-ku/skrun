package secret

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const vaultEnvelopeVersion = 1

var _ Store = (*FileVault)(nil)

// VaultOption configures a FileVault instance.
type VaultOption func(*vaultConfig)

type vaultConfig struct {
	homeDir     string
	vaultPath   string
	keyProvider MasterKeyProvider
	getenv      func(string) (string, bool)
}

// WithHomeDir overrides the skrun home directory ($SKRUN_HOME or ~/.skrun).
func WithHomeDir(dir string) VaultOption {
	return func(c *vaultConfig) {
		c.homeDir = strings.TrimSpace(dir)
	}
}

// WithVaultPath explicitly sets the encrypted vault file path.
func WithVaultPath(path string) VaultOption {
	return func(c *vaultConfig) {
		c.vaultPath = strings.TrimSpace(path)
	}
}

// WithMasterKeyProvider injects a custom MasterKeyProvider (e.g. passphrase or static test key).
func WithMasterKeyProvider(provider MasterKeyProvider) VaultOption {
	return func(c *vaultConfig) {
		c.keyProvider = provider
	}
}

// WithGetenv overrides environment lookup for the default FileMasterKeyProvider.
func WithGetenv(getenv func(string) (string, bool)) VaultOption {
	return func(c *vaultConfig) {
		c.getenv = getenv
	}
}

type encryptedEnvelope struct {
	Version    int    `json:"version"`
	Cipher     string `json:"cipher"`
	KDF        string `json:"kdf"`
	Salt       string `json:"salt"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

type secretRecord struct {
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}

type vaultData struct {
	GlobalSecrets map[string]secretRecord            `json:"global_secrets,omitempty"`
	SkillSecrets  map[string]map[string]secretRecord `json:"skill_secrets,omitempty"`
	Grants        map[string][]string                `json:"grants,omitempty"`
}

// VaultStats summarizes vault counts for diagnostics without exposing secret values.
type VaultStats struct {
	VaultPath      string
	KeyMode        string
	GlobalSecrets  int
	SkillOverrides int
	GrantBindings  int
	Exists         bool
}

// FileVault implements Store backed by an AES-256-GCM encrypted JSON file on disk.
type FileVault struct {
	path        string
	keyProvider MasterKeyProvider

	mu sync.Mutex
}

// NewFileVault initializes a FileVault defaulting to $SKRUN_HOME/secrets.enc.
func NewFileVault(opts ...VaultOption) (*FileVault, error) {
	var cfg vaultConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	vaultPath := cfg.vaultPath
	var homeDir string
	if vaultPath == "" {
		var err error
		homeDir, err = DefaultHomeDir(cfg.homeDir)
		if err != nil {
			return nil, err
		}
		vaultPath = filepath.Join(homeDir, DefaultVaultFilename)
	} else {
		abs, err := filepath.Abs(vaultPath)
		if err != nil {
			return nil, fmt.Errorf("resolve vault path %q: %w", vaultPath, err)
		}
		vaultPath = filepath.Clean(abs)
		homeDir = filepath.Dir(vaultPath)
	}

	provider := cfg.keyProvider
	if provider == nil {
		keyPath := filepath.Join(homeDir, DefaultMasterKeyFilename)
		provider = NewFileMasterKeyProvider(keyPath, cfg.getenv)
	}

	return &FileVault{
		path:        vaultPath,
		keyProvider: provider,
	}, nil
}

// Path returns the encrypted vault file path.
func (v *FileVault) Path() string {
	return v.path
}

// Stats returns non-sensitive counts and key-provider diagnostics for `skrun doctor`.
func (v *FileVault) Stats(ctx context.Context) (VaultStats, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	st := VaultStats{
		VaultPath: v.path,
		KeyMode:   v.keyProvider.Mode(),
	}
	if _, err := os.Stat(v.path); errors.Is(err, os.ErrNotExist) {
		return st, nil
	} else if err != nil {
		return st, fmt.Errorf("stat vault %q: %w", v.path, err)
	}
	st.Exists = true

	data, _, err := v.loadLocked(ctx)
	if err != nil {
		return st, err
	}
	st.GlobalSecrets = len(data.GlobalSecrets)
	for _, sm := range data.SkillSecrets {
		st.SkillOverrides += len(sm)
	}
	for _, keys := range data.Grants {
		st.GrantBindings += len(keys)
	}
	return st, nil
}

// Set stores or updates a global secret. Global secrets are not exposed to any skill
// until explicitly granted via Grant(ctx, skillName, key).
func (v *FileVault) Set(ctx context.Context, key, value string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	if value == "" {
		return errors.New("secret value must not be empty")
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	data, salt, err := v.loadOrInitLocked(ctx)
	if err != nil {
		return err
	}
	data.GlobalSecrets[key] = secretRecord{
		Value:     value,
		UpdatedAt: time.Now().UTC(),
	}
	return v.saveLocked(ctx, data, salt)
}

// SetForSkill stores or updates a skill-scoped secret accessible strictly to skillName.
func (v *FileVault) SetForSkill(ctx context.Context, skillName, key, value string) error {
	if err := ValidateSkillName(skillName); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}
	if value == "" {
		return errors.New("secret value must not be empty")
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	data, salt, err := v.loadOrInitLocked(ctx)
	if err != nil {
		return err
	}
	if data.SkillSecrets[skillName] == nil {
		data.SkillSecrets[skillName] = make(map[string]secretRecord)
	}
	data.SkillSecrets[skillName][key] = secretRecord{
		Value:     value,
		UpdatedAt: time.Now().UTC(),
	}
	return v.saveLocked(ctx, data, salt)
}

// Grant authorizes skillName to access an existing global secret key.
func (v *FileVault) Grant(ctx context.Context, skillName, key string) error {
	if err := ValidateSkillName(skillName); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	data, salt, err := v.loadOrInitLocked(ctx)
	if err != nil {
		return err
	}
	if _, exists := data.GlobalSecrets[key]; !exists {
		return fmt.Errorf("%w: global secret %q (set it first with `skrun secret set %s`)", ErrSecretNotFound, key, key)
	}

	grants := data.Grants[skillName]
	if !slices.Contains(grants, key) {
		grants = append(grants, key)
		sort.Strings(grants)
		data.Grants[skillName] = grants
	}
	return v.saveLocked(ctx, data, salt)
}

// Revoke removes skillName's authorization to access a global secret key.
func (v *FileVault) Revoke(ctx context.Context, skillName, key string) error {
	if err := ValidateSkillName(skillName); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	data, salt, err := v.loadLocked(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: no grant for %q on skill %q", ErrSecretNotFound, key, skillName)
		}
		return err
	}

	grants := data.Grants[skillName]
	idx := slices.Index(grants, key)
	if idx == -1 {
		return fmt.Errorf("%w: secret %q is not granted to skill %q", ErrSecretNotFound, key, skillName)
	}
	grants = append(grants[:idx], grants[idx+1:]...)
	if len(grants) == 0 {
		delete(data.Grants, skillName)
	} else {
		data.Grants[skillName] = grants
	}
	return v.saveLocked(ctx, data, salt)
}

// Delete removes a global secret and cleans up all grants referencing it.
func (v *FileVault) Delete(ctx context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	data, salt, err := v.loadLocked(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %q", ErrSecretNotFound, key)
		}
		return err
	}

	if _, exists := data.GlobalSecrets[key]; !exists {
		return fmt.Errorf("%w: %q", ErrSecretNotFound, key)
	}
	delete(data.GlobalSecrets, key)

	for skill, grants := range data.Grants {
		filtered := make([]string, 0, len(grants))
		for _, g := range grants {
			if g != key {
				filtered = append(filtered, g)
			}
		}
		if len(filtered) == 0 {
			delete(data.Grants, skill)
		} else {
			data.Grants[skill] = filtered
		}
	}

	return v.saveLocked(ctx, data, salt)
}

// DeleteForSkill removes a skill-scoped secret override for skillName.
func (v *FileVault) DeleteForSkill(ctx context.Context, skillName, key string) error {
	if err := ValidateSkillName(skillName); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	data, salt, err := v.loadLocked(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: skill %q secret %q", ErrSecretNotFound, skillName, key)
		}
		return err
	}

	scoped := data.SkillSecrets[skillName]
	if _, exists := scoped[key]; !exists {
		return fmt.Errorf("%w: skill %q secret %q", ErrSecretNotFound, skillName, key)
	}
	delete(scoped, key)
	if len(scoped) == 0 {
		delete(data.SkillSecrets, skillName)
	}
	return v.saveLocked(ctx, data, salt)
}

// GetForSkill enforces the ADR-0010 double whitelist: a secret is returned only when
// declared in allowedKeys AND either scoped directly to skillName or explicitly granted
// from global secrets to skillName.
func (v *FileVault) GetForSkill(ctx context.Context, skillName string, allowedKeys []string) (map[string]string, error) {
	if len(allowedKeys) == 0 {
		return nil, nil
	}
	if err := ValidateSkillName(skillName); err != nil {
		return nil, err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	data, _, err := v.loadLocked(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	grantedSet := make(map[string]struct{}, len(data.Grants[skillName]))
	for _, g := range data.Grants[skillName] {
		grantedSet[g] = struct{}{}
	}
	scoped := data.SkillSecrets[skillName]

	out := make(map[string]string, len(allowedKeys))
	for _, key := range allowedKeys {
		if rec, ok := scoped[key]; ok && rec.Value != "" {
			out[key] = rec.Value
			continue
		}
		if _, granted := grantedSet[key]; granted {
			if rec, ok := data.GlobalSecrets[key]; ok && rec.Value != "" {
				out[key] = rec.Value
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// List returns sorted metadata for all stored secrets without ever exposing plaintext values.
func (v *FileVault) List(ctx context.Context) ([]EntryMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	data, _, err := v.loadLocked(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	grantsByKey := make(map[string][]string)
	for skill, keys := range data.Grants {
		for _, k := range keys {
			grantsByKey[k] = append(grantsByKey[k], skill)
		}
	}
	for k := range grantsByKey {
		sort.Strings(grantsByKey[k])
	}

	var entries []EntryMeta
	for key, rec := range data.GlobalSecrets {
		entries = append(entries, EntryMeta{
			Key:           key,
			Scope:         ScopeGlobal,
			GrantedSkills: append([]string(nil), grantsByKey[key]...),
			UpdatedAt:     rec.UpdatedAt,
		})
	}
	for skill, scoped := range data.SkillSecrets {
		for key, rec := range scoped {
			entries = append(entries, EntryMeta{
				Key:           key,
				Scope:         "skill:" + skill,
				GrantedSkills: []string{skill},
				UpdatedAt:     rec.UpdatedAt,
			})
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Scope != entries[j].Scope {
			if entries[i].Scope == ScopeGlobal {
				return true
			}
			if entries[j].Scope == ScopeGlobal {
				return false
			}
			return entries[i].Scope < entries[j].Scope
		}
		return entries[i].Key < entries[j].Key
	})
	return entries, nil
}

func (v *FileVault) loadOrInitLocked(ctx context.Context) (*vaultData, []byte, error) {
	data, salt, err := v.loadLocked(ctx)
	if err == nil {
		return data, salt, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}

	newSalt := make([]byte, vaultSaltBytes)
	if _, rerr := io.ReadFull(rand.Reader, newSalt); rerr != nil {
		return nil, nil, fmt.Errorf("generate vault salt: %w", rerr)
	}
	return newEmptyVaultData(), newSalt, nil
}

func (v *FileVault) loadLocked(ctx context.Context) (*vaultData, []byte, error) {
	raw, err := os.ReadFile(v.path)
	if err != nil {
		return nil, nil, err
	}

	var env encryptedEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, nil, fmt.Errorf("%w: parse vault envelope: %v", ErrInvalidVaultKey, err)
	}
	if env.Version != vaultEnvelopeVersion || env.Cipher != "aes-256-gcm" {
		return nil, nil, fmt.Errorf("%w: unsupported vault format v%d (%s)", ErrInvalidVaultKey, env.Version, env.Cipher)
	}

	salt, err := base64.StdEncoding.DecodeString(env.Salt)
	if err != nil || len(salt) < vaultSaltBytes {
		return nil, nil, fmt.Errorf("%w: invalid vault salt", ErrInvalidVaultKey)
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid vault nonce", ErrInvalidVaultKey)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid vault ciphertext", ErrInvalidVaultKey)
	}

	key, _, err := v.keyProvider.ResolveKey(ctx, salt, false)
	if err != nil {
		return nil, nil, err
	}
	defer zeroBytes(key)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, fmt.Errorf("init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, fmt.Errorf("init AES-GCM: %w", err)
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, nil, fmt.Errorf("%w: invalid nonce length", ErrInvalidVaultKey)
	}

	aad := []byte(fmt.Sprintf("skrun-vault-v%d:%s", env.Version, env.KDF))
	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: authentication failed", ErrInvalidVaultKey)
	}
	defer zeroBytes(plaintext)

	data := newEmptyVaultData()
	if err := json.Unmarshal(plaintext, data); err != nil {
		return nil, nil, fmt.Errorf("decode vault payload: %w", err)
	}
	ensureVaultMaps(data)
	return data, salt, nil
}

func (v *FileVault) saveLocked(ctx context.Context, data *vaultData, salt []byte) error {
	if len(salt) < vaultSaltBytes {
		salt = make([]byte, vaultSaltBytes)
		if _, err := io.ReadFull(rand.Reader, salt); err != nil {
			return fmt.Errorf("generate vault salt: %w", err)
		}
	}

	key, kdf, err := v.keyProvider.ResolveKey(ctx, salt, true)
	if err != nil {
		return err
	}
	defer zeroBytes(key)

	plaintext, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal vault payload: %w", err)
	}
	defer zeroBytes(plaintext)

	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("init AES-GCM: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return fmt.Errorf("generate GCM nonce: %w", err)
	}

	aad := []byte(fmt.Sprintf("skrun-vault-v%d:%s", vaultEnvelopeVersion, kdf))
	ciphertext := gcm.Seal(nil, nonce, plaintext, aad)

	env := encryptedEnvelope{
		Version:    vaultEnvelopeVersion,
		Cipher:     "aes-256-gcm",
		KDF:        kdf,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	}
	encoded, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal vault envelope: %w", err)
	}
	encoded = append(encoded, '\n')

	if err := writeFileAtomic(v.path, encoded, 0o600); err != nil {
		return fmt.Errorf("write encrypted vault %q: %w", v.path, err)
	}
	return nil
}

func newEmptyVaultData() *vaultData {
	return &vaultData{
		GlobalSecrets: make(map[string]secretRecord),
		SkillSecrets:  make(map[string]map[string]secretRecord),
		Grants:        make(map[string][]string),
	}
}

func ensureVaultMaps(d *vaultData) {
	if d.GlobalSecrets == nil {
		d.GlobalSecrets = make(map[string]secretRecord)
	}
	if d.SkillSecrets == nil {
		d.SkillSecrets = make(map[string]map[string]secretRecord)
	}
	if d.Grants == nil {
		d.Grants = make(map[string][]string)
	}
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create parent directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".skrun-secret-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, path); err != nil {
		// On Windows, os.Rename may fail if destination already exists on some filesystems.
		_ = os.Remove(path)
		if rerr := os.Rename(tmpPath, path); rerr != nil {
			return fmt.Errorf("replace %q: %w", path, rerr)
		}
	}
	_ = os.Chmod(path, perm)
	cleanup = false
	return nil
}

package secret

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFileVault_EncryptionTamperDetectionAndGrants(t *testing.T) {
	ctx := context.Background()
	homeDir := filepath.Join(t.TempDir(), ".skrun")

	vault, err := NewFileVault(WithHomeDir(homeDir), WithGetenv(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatalf("NewFileVault: %v", err)
	}

	// 1. Set a global secret and verify ciphertext never contains plaintext key or value.
	const rawSecret = "ghp_superSecretTokenValue_ABC123"
	if err := vault.Set(ctx, "GITHUB_TOKEN", rawSecret); err != nil {
		t.Fatalf("Set: %v", err)
	}

	rawBytes, err := os.ReadFile(vault.Path())
	if err != nil {
		t.Fatalf("ReadFile vault: %v", err)
	}
	if strings.Contains(string(rawBytes), rawSecret) || strings.Contains(string(rawBytes), "GITHUB_TOKEN") {
		t.Fatalf("encrypted vault leaked plaintext secret or key name:\n%s", string(rawBytes))
	}

	var env1 encryptedEnvelope
	if err := json.Unmarshal(rawBytes, &env1); err != nil {
		t.Fatalf("Unmarshal envelope: %v", err)
	}

	// 2. Double whitelist: ungranted skill cannot read global secret even if allowedKeys lists it.
	gotUngranted, err := vault.GetForSkill(ctx, "skill-a", []string{"GITHUB_TOKEN"})
	if err != nil {
		t.Fatalf("GetForSkill ungranted: %v", err)
	}
	if len(gotUngranted) != 0 {
		t.Fatalf("ungranted skill must receive zero secrets, got %#v", gotUngranted)
	}

	// 3. Granting to skill-a exposes it ONLY to skill-a (not skill-b).
	if err := vault.Grant(ctx, "skill-a", "GITHUB_TOKEN"); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	gotA, err := vault.GetForSkill(ctx, "skill-a", []string{"GITHUB_TOKEN"})
	if err != nil {
		t.Fatalf("GetForSkill skill-a: %v", err)
	}
	if gotA["GITHUB_TOKEN"] != rawSecret {
		t.Errorf("skill-a GITHUB_TOKEN = %q, want %q", gotA["GITHUB_TOKEN"], rawSecret)
	}
	gotB, err := vault.GetForSkill(ctx, "skill-b", []string{"GITHUB_TOKEN"})
	if err != nil || len(gotB) != 0 {
		t.Errorf("skill-b must remain isolated, err=%v got=%#v", err, gotB)
	}

	// 4. Skill-scoped override takes precedence strictly for that skill and uses a fresh GCM nonce.
	if err := vault.SetForSkill(ctx, "skill-b", "GITHUB_TOKEN", "skill-b-only-token"); err != nil {
		t.Fatalf("SetForSkill: %v", err)
	}
	rawBytes2, _ := os.ReadFile(vault.Path())
	var env2 encryptedEnvelope
	_ = json.Unmarshal(rawBytes2, &env2)
	if env1.Nonce == env2.Nonce {
		t.Error("expected a fresh random AES-GCM nonce on every write")
	}

	gotB2, err := vault.GetForSkill(ctx, "skill-b", []string{"GITHUB_TOKEN"})
	if err != nil || gotB2["GITHUB_TOKEN"] != "skill-b-only-token" {
		t.Errorf("skill-b scoped override mismatch: err=%v got=%#v", err, gotB2)
	}

	// 5. List returns metadata only (no plaintext values).
	entries, err := vault.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2: %+v", len(entries), entries)
	}
	if entries[0].Scope != ScopeGlobal || entries[0].Key != "GITHUB_TOKEN" || !reflect.DeepEqual(entries[0].GrantedSkills, []string{"skill-a"}) {
		t.Errorf("unexpected global entry meta: %+v", entries[0])
	}
	if entries[1].Scope != "skill:skill-b" || entries[1].Key != "GITHUB_TOKEN" {
		t.Errorf("unexpected skill-scoped entry meta: %+v", entries[1])
	}

	// 6. Revoke and Delete clean up access and grants.
	if err := vault.Revoke(ctx, "skill-a", "GITHUB_TOKEN"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	gotAAfterRevoke, _ := vault.GetForSkill(ctx, "skill-a", []string{"GITHUB_TOKEN"})
	if len(gotAAfterRevoke) != 0 {
		t.Errorf("expected revoked skill-a to receive no secrets, got %#v", gotAAfterRevoke)
	}
	if err := vault.Delete(ctx, "GITHUB_TOKEN"); err != nil {
		t.Fatalf("Delete global: %v", err)
	}
	if err := vault.DeleteForSkill(ctx, "skill-b", "GITHUB_TOKEN"); err != nil {
		t.Fatalf("DeleteForSkill: %v", err)
	}

	// 7. Ciphertext tampering is detected by AES-GCM authentication tag.
	if err := vault.Set(ctx, "API_KEY", "val-1"); err != nil {
		t.Fatalf("Set API_KEY: %v", err)
	}
	tamperRaw, _ := os.ReadFile(vault.Path())
	var envTamper encryptedEnvelope
	_ = json.Unmarshal(tamperRaw, &envTamper)
	ct, _ := base64.StdEncoding.DecodeString(envTamper.Ciphertext)
	ct[0] ^= 0xff
	envTamper.Ciphertext = base64.StdEncoding.EncodeToString(ct)
	tamperedBytes, _ := json.Marshal(envTamper)
	_ = os.WriteFile(vault.Path(), tamperedBytes, 0o600)

	if _, err := vault.List(ctx); !errors.Is(err, ErrInvalidVaultKey) {
		t.Errorf("expected ErrInvalidVaultKey on tampered ciphertext, got %v", err)
	}
}

func TestFileVault_PassphraseArgon2idAndResolveFallback(t *testing.T) {
	ctx := context.Background()
	vaultPath := filepath.Join(t.TempDir(), "secrets.enc")

	goodProv, err := NewPassphraseMasterKeyProvider("correct-horse-battery-staple")
	if err != nil {
		t.Fatal(err)
	}
	vault, err := NewFileVault(WithVaultPath(vaultPath), WithMasterKeyProvider(goodProv))
	if err != nil {
		t.Fatal(err)
	}

	if err := vault.SetForSkill(ctx, "demo-skill", "VAULT_KEY", "from-vault"); err != nil {
		t.Fatalf("SetForSkill: %v", err)
	}

	// Wrong passphrase fails decryption cleanly.
	badProv, _ := NewPassphraseMasterKeyProvider("wrong-passphrase")
	badVault, _ := NewFileVault(WithVaultPath(vaultPath), WithMasterKeyProvider(badProv))
	if _, err := badVault.List(ctx); !errors.Is(err, ErrInvalidVaultKey) {
		t.Fatalf("expected ErrInvalidVaultKey for wrong passphrase, got %v", err)
	}

	// ResolveSkillSecrets prefers vault over env, falls back to env for declared keys, and ignores undeclared env vars.
	env := map[string]string{
		"VAULT_KEY":   "from-env-should-lose",
		"ENV_ONLY":    "from-env-fallback",
		"UNDECLARED":  "must-never-be-read",
	}
	resolved, fallbacks, err := ResolveSkillSecrets(ctx, vault, "demo-skill", []string{"VAULT_KEY", "ENV_ONLY"}, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("ResolveSkillSecrets: %v", err)
	}
	want := map[string]string{
		"VAULT_KEY": "from-vault",
		"ENV_ONLY":  "from-env-fallback",
	}
	if !reflect.DeepEqual(resolved, want) {
		t.Errorf("resolved = %#v, want %#v", resolved, want)
	}
	if !reflect.DeepEqual(fallbacks, []string{"ENV_ONLY"}) {
		t.Errorf("fallbacks = %#v, want [ENV_ONLY]", fallbacks)
	}
}

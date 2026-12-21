package audit

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

var sensitiveKeyFragments = []string{
	"secret",
	"token",
	"password",
	"passwd",
	"api_key",
	"apikey",
	"private_key",
	"privatekey",
	"credential",
	"authorization",
	"cookie",
}

// SecretValues extracts non-empty secret values from a secret map for in-memory
// scrubbing prior to persisting audit fields. Keys are never retained.
func SecretValues(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets))
	vals := make([]string, 0, len(secrets))
	for _, v := range secrets {
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		vals = append(vals, v)
	}
	return vals
}

// SanitizeArgs serializes invocation arguments into redacted, size-bounded JSON.
// Sensitive keys are replaced with "[REDACTED]" and any occurrence of known secret
// values is scrubbed before truncation.
func SanitizeArgs(args map[string]any, secretValues []string) string {
	if len(args) == 0 {
		return "{}"
	}
	orderedSecrets := normalizeSecretValues(secretValues)
	redacted := redactValue(args, orderedSecrets)
	b, err := json.Marshal(redacted)
	if err != nil {
		return "{}"
	}
	return truncateUTF8(scrubSecrets(string(b), orderedSecrets), MaxArgsBytes)
}

// SanitizeArgsJSON defensively redacts sensitive keys and secret values inside an
// already-serialized JSON string and enforces MaxArgsBytes.
func SanitizeArgsJSON(rawJSON string, secretValues []string) string {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return "{}"
	}
	orderedSecrets := normalizeSecretValues(secretValues)

	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		redacted := redactValue(parsed, orderedSecrets)
		if b, merr := json.Marshal(redacted); merr == nil {
			return truncateUTF8(scrubSecrets(string(b), orderedSecrets), MaxArgsBytes)
		}
	}
	return truncateUTF8(scrubSecrets(trimmed, orderedSecrets), MaxArgsBytes)
}

// SanitizeText scrubs known secret values from free-form text (such as error messages)
// and truncates it safely to maxBytes.
func SanitizeText(text string, secretValues []string, maxBytes int) string {
	if text == "" {
		return ""
	}
	scrubbed := scrubSecrets(text, normalizeSecretValues(secretValues))
	if maxBytes <= 0 {
		return scrubbed
	}
	return truncateUTF8(scrubbed, maxBytes)
}

func redactValue(val any, orderedSecrets []string) any {
	switch v := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, elem := range v {
			if isSensitiveKey(k) {
				out[k] = RedactedValue
				continue
			}
			out[k] = redactValue(elem, orderedSecrets)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, elem := range v {
			out[i] = redactValue(elem, orderedSecrets)
		}
		return out
	case string:
		return scrubSecrets(v, orderedSecrets)
	default:
		return val
	}
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	for _, frag := range sensitiveKeyFragments {
		if strings.Contains(lower, frag) {
			return true
		}
	}
	return false
}

func normalizeSecretValues(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(vals))
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	// Replace longest secrets first so shorter substrings do not leave fragments behind.
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func scrubSecrets(s string, orderedSecrets []string) string {
	if s == "" || len(orderedSecrets) == 0 {
		return s
	}
	out := s
	for _, sec := range orderedSecrets {
		if strings.Contains(out, sec) {
			out = strings.ReplaceAll(out, sec, RedactedValue)
		}
	}
	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(TruncatedSuffix) {
		return TruncatedSuffix[:maxBytes]
	}
	limit := maxBytes - len(TruncatedSuffix)
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + TruncatedSuffix
}

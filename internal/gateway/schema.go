package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/tohku/skrun/internal/spec"
)

const (
	toolNamespaceSep = "__"
	skillURIPrefix   = "skill://"
	skillURISuffix   = "/SKILL.md"
)

// FormatToolName constructs the unified MCP tool identifier `<skill>__<tool>` per ADR-0002.
func FormatToolName(skillName, toolName string) string {
	return skillName + toolNamespaceSep + toolName
}

// SplitToolName splits `<skill>__<tool>` into its skill name and tool name.
// Because internal/spec forbids "__" in skill names, the first "__" is unambiguous.
func SplitToolName(namespaced string) (skillName, toolName string, ok bool) {
	skillName, toolName, ok = strings.Cut(strings.TrimSpace(namespaced), toolNamespaceSep)
	if !ok || skillName == "" || toolName == "" {
		return "", "", false
	}
	return skillName, toolName, true
}

// SkillWorkflowURI returns the canonical MCP Resource URI `skill://<name>/SKILL.md`.
func SkillWorkflowURI(skillName string) string {
	return skillURIPrefix + skillName + skillURISuffix
}

// ParseSkillWorkflowURI extracts the skill name from `skill://<name>/SKILL.md`.
func ParseSkillWorkflowURI(uri string) (string, bool) {
	trimmed := strings.TrimSpace(uri)
	if !strings.HasPrefix(trimmed, skillURIPrefix) || !strings.HasSuffix(trimmed, skillURISuffix) {
		return "", false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(trimmed, skillURIPrefix), skillURISuffix)
	if name == "" || strings.ContainsAny(name, `/\`) {
		return "", false
	}
	return name, true
}

// BuildToolInputSchema converts a command-mode ToolSpec's inputs into a standard
// JSON Schema (draft 2020-12) object suitable for MCP tools/list.
func BuildToolInputSchema(tool *spec.ToolSpec) map[string]any {
	props := make(map[string]any, len(tool.Inputs))
	var required []string

	names := make([]string, 0, len(tool.Inputs))
	for k := range tool.Inputs {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		in := tool.Inputs[name]
		prop := make(map[string]any)
		switch in.Type {
		case spec.InputInteger:
			prop["type"] = "integer"
		case spec.InputBoolean:
			prop["type"] = "boolean"
		case spec.InputFile:
			prop["type"] = "string"
		default:
			prop["type"] = "string"
		}

		desc := strings.TrimSpace(in.Description)
		if in.Type == spec.InputFile {
			access := in.Access
			if access == "" {
				access = spec.WorkspaceReadOnly
			}
			hint := fmt.Sprintf("Relative file path inside workspace (access: %s).", access)
			if desc == "" {
				desc = hint
			} else if !strings.Contains(strings.ToLower(desc), "relative") {
				desc = desc + " " + hint
			}
		}
		if desc != "" {
			prop["description"] = desc
		}
		if in.Default != nil {
			prop["default"] = in.Default
		}

		props[name] = prop
		if in.Required {
			required = append(required, name)
		}
	}

	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// decodeToolArguments unmarshals raw JSON tool arguments while preserving numeric
// precision via json.Number (consumed directly by spec.ToolSpec.Resolve).
func decodeToolArguments(raw json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]any{}, nil
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("invalid tool arguments JSON: %w", err)
	}
	if parsed == nil {
		return map[string]any{}, nil
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, errors.New("tool arguments must be a JSON object")
	}
	return obj, nil
}

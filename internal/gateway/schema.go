package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tohku/skrun/internal/spec"
)

const (
	toolNamespaceSep = "__"
	execToolName     = "exec"
	skillURIPrefix   = "skill://"
	skillURISuffix   = "/SKILL.md"
)

// FormatExecToolName constructs the unified MCP tool identifier `<skill>__exec` per ADR-0016.
func FormatExecToolName(skillName string) string {
	return skillName + toolNamespaceSep + execToolName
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

// BuildExecToolInputSchema builds the unified JSON Schema (draft 2020-12) for
// `<skill>__exec` per ADR-0016.
func BuildExecToolInputSchema(skill *spec.SkillSpec) map[string]any {
	entrypoints := make([]any, 0, len(skill.Entrypoints))
	for _, ep := range skill.Entrypoints {
		entrypoints = append(entrypoints, ep)
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"entrypoint": map[string]any{
				"type":        "string",
				"enum":        entrypoints,
				"description": fmt.Sprintf("Allowed binary entrypoint inside skill %q.", skill.Name),
			},
			"args": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "string",
				},
				"default":     []any{},
				"description": "Raw argv arguments passed directly to the entrypoint (no shell evaluation; relative paths resolve under /workspace).",
			},
		},
		"required":             []string{"entrypoint"},
		"additionalProperties": false,
	}
}

type execToolArgs struct {
	Entrypoint string   `json:"entrypoint"`
	Args       []string `json:"args,omitempty"`
}

// decodeExecArguments strictly decodes and validates `<skill>__exec` JSON arguments.
func decodeExecArguments(raw json.RawMessage) (entrypoint string, args []string, argsMap map[string]any, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil, map[string]any{}, errors.New("missing required parameter \"entrypoint\"")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()

	var parsed execToolArgs
	if err := dec.Decode(&parsed); err != nil {
		return "", nil, nil, fmt.Errorf("invalid exec arguments JSON: %w", err)
	}
	if strings.TrimSpace(parsed.Entrypoint) == "" {
		return "", nil, nil, errors.New("missing required parameter \"entrypoint\"")
	}

	argsMap = map[string]any{
		"entrypoint": parsed.Entrypoint,
	}
	if len(parsed.Args) > 0 {
		argsMap["args"] = parsed.Args
	}
	return parsed.Entrypoint, parsed.Args, argsMap, nil
}

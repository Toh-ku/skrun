package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/template"
)

// FileArg describes a validated relative file parameter so the runtime layer
// can verify workspace boundaries and symlink safety via ResolveWorkspacePath.
type FileArg struct {
	Name    string
	RelPath string          // Clean POSIX relative path inside /workspace (e.g. "out/demo.gif")
	Access  WorkspaceAccess // "ro" or "rw"
}

// ResolvedInvocation holds validated arguments, extracted file references,
// and the rendered argv slice for a single tool invocation.
type ResolvedInvocation struct {
	ToolName string
	Args     map[string]any
	Files    []FileArg
	Command  []string
}

// ResolveInvocation validates raw arguments against the named tool's input schema,
// applies defaults, extracts file references, and renders the argv command template.
func (s *SkillSpec) ResolveInvocation(toolName string, rawArgs map[string]any) (*ResolvedInvocation, error) {
	if s == nil {
		return nil, errors.New("skill spec is nil")
	}
	if s.Mode != "" && s.Mode != ModeCommand {
		return nil, fmt.Errorf("ResolveInvocation is only supported for %q mode skills (got %q)", ModeCommand, s.Mode)
	}
	tool, ok := s.FindTool(toolName)
	if !ok {
		return nil, fmt.Errorf("tool %q not found in skill %q", toolName, s.Name)
	}
	return tool.Resolve(rawArgs)
}

// Resolve validates rawArgs against ToolSpec.Inputs and renders ToolSpec.Command
// element-by-element without shell interpolation.
func (t *ToolSpec) Resolve(rawArgs map[string]any) (*ResolvedInvocation, error) {
	if t == nil {
		return nil, errors.New("tool spec is nil")
	}
	if len(t.Command) == 0 {
		return nil, fmt.Errorf("tool %q has empty command", t.Name)
	}

	for key := range rawArgs {
		if _, declared := t.Inputs[key]; !declared {
			return nil, fmt.Errorf("tool %q: unknown input parameter %q", t.Name, key)
		}
	}

	normalized := make(map[string]any, len(t.Inputs))
	var files []FileArg

	paramNames := make([]string, 0, len(t.Inputs))
	for name := range t.Inputs {
		paramNames = append(paramNames, name)
	}
	sort.Strings(paramNames)

	for _, name := range paramNames {
		schema := t.Inputs[name]
		rawVal, provided := rawArgs[name]
		if !provided || rawVal == nil {
			if schema.Default != nil {
				rawVal = schema.Default
				provided = true
			} else if schema.Required {
				return nil, fmt.Errorf("tool %q: missing required input %q", t.Name, name)
			}
		}

		if !provided || rawVal == nil {
			normalized[name] = zeroValueForType(schema.Type)
			continue
		}

		val, err := normalizeValue(schema.Type, rawVal)
		if err != nil {
			return nil, fmt.Errorf("tool %q: invalid input %q: %w", t.Name, name, err)
		}
		normalized[name] = val

		if schema.Type == InputFile {
			access := schema.Access
			if access == "" {
				access = WorkspaceReadOnly
			}
			files = append(files, FileArg{
				Name:    name,
				RelPath: val.(string),
				Access:  access,
			})
		}
	}

	rendered := make([]string, len(t.Command))
	for i, rawArg := range t.Command {
		arg, err := renderSingleArg(t.Name, i, rawArg, normalized)
		if err != nil {
			return nil, fmt.Errorf("tool %q: render argv[%d]: %w", t.Name, i, err)
		}
		if strings.ContainsRune(arg, '\x00') {
			return nil, fmt.Errorf("tool %q: rendered argv[%d] contains NUL byte", t.Name, i)
		}
		rendered[i] = arg
	}

	if strings.TrimSpace(rendered[0]) == "" {
		return nil, fmt.Errorf("tool %q: rendered executable (argv[0]) must not be empty", t.Name)
	}

	return &ResolvedInvocation{
		ToolName: t.Name,
		Args:     normalized,
		Files:    files,
		Command:  rendered,
	}, nil
}

// RenderCommand is a convenience helper returning the rendered argv slice for rawArgs.
func (t *ToolSpec) RenderCommand(rawArgs map[string]any) ([]string, error) {
	inv, err := t.Resolve(rawArgs)
	if err != nil {
		return nil, err
	}
	return inv.Command, nil
}

// CoerceCLIArgs converts string flag values (e.g. from `skrun run --duration 10`)
// into typed values matching ToolSpec.Inputs before calling Resolve.
func (t *ToolSpec) CoerceCLIArgs(cliArgs map[string]string) (map[string]any, error) {
	if t == nil {
		return nil, errors.New("tool spec is nil")
	}
	typed := make(map[string]any, len(cliArgs))
	for name, raw := range cliArgs {
		schema, ok := t.Inputs[name]
		if !ok {
			return nil, fmt.Errorf("tool %q: unknown input parameter %q", t.Name, name)
		}
		switch schema.Type {
		case InputString, InputFile:
			typed[name] = raw
		case InputInteger:
			v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("tool %q: input %q expects integer, got %q", t.Name, name, raw)
			}
			typed[name] = v
		case InputBoolean:
			v, err := strconv.ParseBool(strings.TrimSpace(raw))
			if err != nil {
				return nil, fmt.Errorf("tool %q: input %q expects boolean, got %q", t.Name, name, raw)
			}
			typed[name] = v
		default:
			return nil, fmt.Errorf("tool %q: unsupported input type %q for %q", t.Name, schema.Type, name)
		}
	}
	return typed, nil
}

// NormalizeRelativeFilePath validates that a file argument is a safe relative path
// without absolute prefixes or ".." traversal segments, returning a clean POSIX path.
func NormalizeRelativeFilePath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("file path must not contain NUL bytes")
	}
	if strings.ContainsAny(raw, "\r\n") {
		return "", errors.New("file path must not contain newline characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("file path must not be empty")
	}

	// Reject POSIX absolute paths, UNC paths, and Windows drive-letter paths on all OSes.
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", fmt.Errorf("absolute file paths are not allowed: %q", raw)
	}
	if filepath.IsAbs(trimmed) || filepath.VolumeName(trimmed) != "" {
		return "", fmt.Errorf("absolute file paths are not allowed: %q", raw)
	}
	if len(trimmed) >= 2 && isASCIIAlpha(trimmed[0]) && trimmed[1] == ':' {
		return "", fmt.Errorf("drive-qualified file paths are not allowed: %q", raw)
	}

	slashPath := strings.ReplaceAll(trimmed, `\`, "/")
	cleaned := path.Clean(slashPath)
	if cleaned == "." || cleaned == "/" || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("file path escapes workspace boundary: %q", raw)
	}
	return cleaned, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func zeroValueForType(t InputType) any {
	switch t {
	case InputInteger:
		return int64(0)
	case InputBoolean:
		return false
	default:
		return ""
	}
}

func normalizeValue(expected InputType, raw any) (any, error) {
	switch expected {
	case InputString:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("expected string, got %T", raw)
		}
		if strings.ContainsRune(s, '\x00') {
			return nil, errors.New("string value must not contain NUL bytes")
		}
		return s, nil

	case InputFile:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("expected file path string, got %T", raw)
		}
		return NormalizeRelativeFilePath(s)

	case InputBoolean:
		b, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("expected boolean, got %T", raw)
		}
		return b, nil

	case InputInteger:
		return normalizeInt64(raw)

	default:
		return nil, fmt.Errorf("unsupported input type %q", expected)
	}
}

func normalizeInt64(raw any) (int64, error) {
	switch v := raw.(type) {
	case int:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case int64:
		return v, nil
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, fmt.Errorf("integer %d overflows int64", v)
		}
		return int64(v), nil
	case uint8:
		return int64(v), nil
	case uint16:
		return int64(v), nil
	case uint32:
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("integer %d overflows int64", v)
		}
		return int64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("expected integer, got non-integral number %v", v)
		}
		if v < float64(math.MinInt64) || v >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("integer %v out of int64 range", v)
		}
		return int64(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("expected integer, got %q", v.String())
		}
		return n, nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", raw)
	}
}

func renderSingleArg(toolName string, index int, rawTemplate string, data map[string]any) (string, error) {
	tmpl, err := template.New(fmt.Sprintf("%s_arg_%d", toolName, index)).
		Option("missingkey=error").
		Parse(rawTemplate)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

package spec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

// LoadFile reads, parses, and validates a skill.yaml file from disk.
func LoadFile(path string) (*SkillSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read skill spec %q: %w", path, err)
	}
	spec, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse skill spec %q: %w", path, err)
	}
	return spec, nil
}

// Parse decodes YAML bytes into a validated SkillSpec, rejecting unknown fields
// and trailing YAML documents to prevent silent security misconfigurations.
func Parse(data []byte) (*SkillSpec, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("skill spec YAML is empty")
	}
	return ParseReader(bytes.NewReader(data))
}

// ParseReader decodes a YAML stream into a validated SkillSpec.
func ParseReader(r io.Reader) (*SkillSpec, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)

	var s SkillSpec
	if err := dec.Decode(&s); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("skill spec YAML is empty")
		}
		return nil, fmt.Errorf("decode yaml: %w", err)
	}

	// Ensure there is no trailing second YAML document in the file.
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing YAML content: %w", err)
	} else if err == nil {
		return nil, errors.New("skill spec must contain a single YAML document")
	}

	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

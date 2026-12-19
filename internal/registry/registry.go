package registry

import (
	"context"

	"github.com/tohku/skrun/internal/spec"
)

// SkillPackage holds a resolved skill manifest together with its SKILL.md workflow guide.
type SkillPackage struct {
	Spec     *spec.SkillSpec
	Workflow string // raw SKILL.md content
}

// Registry fetches skill manifests from remote Git tap indexes or local directories.
type Registry interface {
	Fetch(ctx context.Context, name string) (*SkillPackage, error)
	List(ctx context.Context) ([]string, error)
}

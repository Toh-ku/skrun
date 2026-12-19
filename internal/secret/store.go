package secret

import "context"

// Store manages encrypted secrets and ensures per-skill least-privilege isolation.
type Store interface {
	Set(ctx context.Context, key, value string) error
	GetForSkill(ctx context.Context, skillName string, allowedKeys []string) (map[string]string, error)
	Delete(ctx context.Context, key string) error
}

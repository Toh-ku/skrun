package gateway

import "context"

// Server exposes a unified Model Context Protocol (MCP) endpoint aggregating
// Tools, Resources (SKILL.md workflows), and Prompts from all installed skills.
type Server interface {
	ServeStdio(ctx context.Context) error
	ServeHTTP(ctx context.Context, addr string) error
}

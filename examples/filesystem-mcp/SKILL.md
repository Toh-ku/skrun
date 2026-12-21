---
name: filesystem-mcp
description: Use when exploring or reading files inside the authorized workspace via a sandboxed read-only MCP filesystem server.
---

# Filesystem MCP Workflow

## Operating Procedure
1. All tools from this skill run inside an offline (`network: none`), read-only (`workspace: ro`) container mounted strictly at `/workspace`.
2. Start by listing directories under `/workspace` before reading individual files so you avoid guessing paths.
3. Never attempt to access paths outside `/workspace`; container isolation and bind-mount boundaries strictly restrict access to the authorized project directory.

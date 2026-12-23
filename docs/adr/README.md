# Architecture Decision Records (ADR)

本目录记录 `skrun` 在架构设计、协议契约、安全模型与技术选型上的关键决策，确保团队成员与 AI Coding Agent 在演进过程中保持上下文一致。

## 决策索引

| 编号 | 标题 | 状态 | 日期 |
| :--- | :--- | :--- | :--- |
| [ADR-0001](./0001-oci-container-runtime-and-pluggable-backend.md) | 采用 Go + OCI 容器引擎与可插拔 RuntimeBackend（含温池复用） | Accepted | 2026-12-19 |
| [ADR-0002](./0002-dual-track-workflow-and-mcp-exposure.md) | 双轨暴露策略：统一 MCP 网关 + CLI 与 SKILL.md 工作流保留 | Accepted | 2026-12-19 |
| [ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md) | 零拷贝大文件数据面与默认最小权限沙箱安全模型 | Accepted | 2026-12-19 |
| [ADR-0004](./0004-oci-registry-and-git-tap-distribution.md) | 复用 OCI 镜像仓库与 GitHub Tap 索引的零成本分发体系 | Accepted | 2026-12-19 |
| [ADR-0005](./0005-agents-skills-sync-target-and-ownership.md) | SKILL.md 默认同步至跨 Agent 共享目录 `~/.agents/skills` 及所有权隔离 | Accepted | 2026-12-21 |
| [ADR-0006](./0006-official-mcp-go-sdk-and-transport-security.md) | 采用官方 Go MCP SDK 构建统一网关及传输层安全边界 | Accepted | 2026-12-21 |
| [ADR-0007](./0007-gateway-dynamic-discovery-and-workspace-roots.md) | 网关动态 Skill 发现与 MCP Roots 工作区授权策略 | Accepted | 2026-12-21 |
| [ADR-0008](./0008-mcp-stdio-container-passthrough.md) | `mode: mcp-stdio` 容器透传会话模型与 `skill.yaml` 契约扩展 | Superseded by ADR-0015 | 2026-12-21 |
| [ADR-0009](./0009-sqlite-audit-log-and-redaction.md) | 纯 Go SQLite 审计日志存储 Schema 与脱敏规范 | Accepted | 2026-12-21 |
| [ADR-0010](./0010-secret-broker-encryption-and-skill-grants.md) | Secret Broker 本地加密存储与按 Skill 显式授权模型 | Accepted | 2026-12-21 |
| [ADR-0011](./0011-egress-allowlist-proxy-and-ssrf-defense.md) | 域名白名单出站代理（`network: allowlist`）与容器防绕过/防 SSRF 网络模型 | Accepted | 2026-12-21 |
| [ADR-0012](./0012-client-connect-mcp-config-injection.md) | `skrun client connect` 多客户端 MCP 配置无损注入与回滚策略 | Accepted | 2026-12-21 |
| [ADR-0013](./0013-bubble-tea-embedded-tui-architecture.md) | 基于 Bubble Tea 的单二进制内嵌 TUI 管理面板（`skrun ui`）架构边界 | Accepted | 2026-12-21 |
| [ADR-0014](./0014-remote-git-tap-client-and-security.md) | 远端 Git Tap 客户端拉取机制、本地缓存布局与供应链防混淆规则 | Accepted | 2026-12-23 |
| [ADR-0015](./0015-remove-mcp-stdio-passthrough-mode.md) | 移除 `mode: mcp-stdio` 透传模式并聚焦容器化 Agent Skills 定位 | Accepted | 2026-12-23 |
| [ADR-0016](./0016-entrypoint-allowlist-and-unified-exec-model.md) | `skill.yaml` 收敛为 `entrypoints` 白名单与原始 `argv` 统一执行模型 | Accepted | 2026-12-23 |
| [ADR-0017](./0017-full-skill-docs-sync-and-managed-manifest.md) | 完整 `agentskills.io` 纯文档资产目录同步与清单化托管清理 | Accepted | 2026-12-23 |
| [ADR-0018](./0018-configurable-sandbox-resources-and-timeout-eviction.md) | 可配置沙箱资源上限与温池执行超时自动驱逐机制 | Accepted | 2026-12-23 |

## 状态说明

- **Proposed**：提案讨论中，尚未合入实施。
- **Accepted**：已确认采纳，代码实现必须遵循。
- **Deprecated**：已过时，不再推荐但尚未被替代。
- **Superseded by ADR-XXXX**：已被更新的决策替代（保留原文件作为历史审计记录）。

## 如何新增一条 ADR

1. 复制 [template.md](./template.md) 为 `docs/adr/NNNN-short-kebab-title.md`（四位递增编号）。
2. 填写背景、备选方案对比、最终决策与正反面影响。
3. 更新本文件的「决策索引」表格，并随 PR 一同提交。

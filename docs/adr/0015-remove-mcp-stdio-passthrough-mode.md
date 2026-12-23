# ADR-0015: 移除 `mode: mcp-stdio` 透传模式并聚焦容器化 Agent Skills 定位

- **状态**：Accepted
- **日期**：2026-12-23
- **关联模块**：`internal/spec`、`internal/runtime`、`internal/gateway`、`cmd/skrun`
- **关联决策**：替代 [ADR-0008](./0008-mcp-stdio-container-passthrough.md)；修订 [ADR-0001](./0001-oci-container-runtime-and-pluggable-backend.md)

## 背景与问题（Context）

[ADR-0001](./0001-oci-container-runtime-and-pluggable-backend.md) 与 [ADR-0008](./0008-mcp-stdio-container-passthrough.md) 曾引入 `mode: mcp-stdio`，使 `skrun` 同时承担「CLI 容器执行」与「上游 MCP Server 容器透传网关」两套并行职责。经过实际演进与竞品评估，发现继续保留 `mode: mcp-stdio` 带来三方面问题：

1. **双引擎维护负担过重**：`internal/runtime`、`internal/gateway` 与 `cmd/skrun` 必须同时维护温池 `ContainerExec` 与长驻 `ContainerAttach` 两套生命周期、两套发现逻辑及两套错误恢复机制，且 CLI（`skrun run`）与 MCP 网关行为割裂。
2. **与成熟竞品正面重叠、缺乏差异化**：纯「容器化 MCP Server 安全网关」赛道已有 Docker 官方的 **Docker MCP Gateway / Toolkit** 与 Apache 2.0 开源的 **Stacklok ToolHive**，完整覆盖了容器隔离、Secret 作用域、Egress Allowlist 与统一网关聚合。
3. **偏离真实差异化生态位**：社区 `agentskills.io` 生态中绝大多数高价值 Skill（如 `huashu-motion`、`ffmpeg`、`pandoc`、`gitleaks` 等）本质上是 `SKILL.md` + CLI 工具，而非 MCP Server；强制要求开发者为它们编写并维护 MCP Server 会显著抬高迁移门槛。

## 备选方案（Options Considered）

### 方案 A：删除 CLI 执行模式，全面转向 `mode: mcp-stdio`
- 优点：运行时收敛为单一 MCP 透传模型。
- 缺点：所有 CLI Skill 均需自行编写并维护 MCP Server 与自定义镜像；首次 `tools/list` 面临多容器冷启动压力；与 Docker MCP Gateway / ToolHive 正面撞车。

### 方案 B：继续同时保留两套模式
- 优点：兼容社区现成 `mcp-stdio` 镜像。
- 缺点：核心代码长期维持双倍复杂度；维护精力分散在两个定位冲突的方向上。

### 方案 C（采纳）：移除 `mode: mcp-stdio`，收敛为单一容器化 Agent Skills 运行时
- 优点：彻底砍掉 `MCPStdioBackend`、`StdioSession`、`stdioClientPool` 及网关上游 MCP Client 代理；架构清晰度大幅提升，产品定位聚焦「面向 `SKILL.md` + CLI 技能的跨平台零信任容器运行时」。
- 缺点：不再直接托管社区现成 `mcp-stdio` 镜像（例如 `github-mcp`、`filesystem-mcp`）。

## 最终决策（Decision）

1. **移除 `mode: mcp-stdio` 契约与实现**：
   - 从 `internal/spec` 中移除 `ModeMCPStdio`、`mode` 模式切换字段及仅用于 `mcp-stdio` 的顶层 `command` 字段；
   - 从 `internal/runtime` 中移除 `MCPStdioBackend`、`StdioSession` 及 `ContainerAttach` MCP 透传实现；
   - 从 `internal/gateway` 中移除 `stdioClientPool` 及上游 MCP Client 动态发现/转发分支。
2. **产品边界清晰划分**：
   - 纯现成 MCP Server 容器托管交由 Docker MCP Gateway / Stacklok ToolHive 等专用平台；
   - `skrun` 专注服务「容器化 CLI Agent Skills」，保留统一 MCP 网关作为无 Shell 客户端的轻量暴露通道（详见 [ADR-0016](./0016-entrypoint-allowlist-and-unified-exec-model.md)）。
3. **官方 Skill 仓库演进**：
   - `skrun-skills` 中原 `github-mcp` 可演进为基于官方 `gh` CLI 镜像的容器化 Skill（`network: allowlist [api.github.com]` + `secrets: [GH_TOKEN]`），在保持单一运行模型的同时大幅降低 LLM 上下文 Token 占用。

## 影响与权衡（Consequences）

- **正面影响**：显著削减核心运行时与网关状态机复杂度；消除首次 `tools/list` 串行拉起多个上游容器的冷启动瓶颈；与主流 MCP 网关竞品形成明确错位。
- **负面影响 / 已知限制**：属于 `v0.x` 阶段破坏性变更，依赖 `mode: mcp-stdio` 的旧清单无法继续使用。
- **后续演进路径**：聚焦完善单一容器化 CLI Skill 执行模型（[ADR-0016](./0016-entrypoint-allowlist-and-unified-exec-model.md)）、全目录文档同步（[ADR-0017](./0017-full-skill-docs-sync-and-managed-manifest.md)）与重型沙箱资源支持（[ADR-0018](./0018-configurable-sandbox-resources-and-timeout-eviction.md)）。

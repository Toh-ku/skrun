# ADR-0002: 双轨暴露策略：统一 MCP 网关 + CLI 与 SKILL.md 工作流保留

- **状态**：Accepted
- **日期**：2026-12-19
- **关联模块**：`internal/gateway`、`internal/registry`、`internal/spec`

## 背景与问题（Context）

如果容器化平台只对外暴露零散的原子方法（Tools），会面临两个核心问题：
1. **工作流信息丢失**：`SKILL.md` 中沉淀的 SOP、调用顺序、边界条件与兜底策略是 Skill 的核心价值，仅暴露 Tool Schema 容易导致 AI 误调用。
2. **多客户端配置割裂**：Claude Code（`.claude/skills/`）、Cursor（`.cursor/skills/`）、Codex（`.agents/skills/`）路径不一，且传统 MCP 需要每装一个工具就手改一次配置文件。

## 备选方案（Options Considered）

### 方案 A：仅暴露 MCP Tools
- 优点：实现简单。
- 缺点：丢失 `SKILL.md` 工作流指导；过多 Tool Schema 容易撑爆上下文窗口。

### 方案 B：双轨暴露（统一 MCP Gateway + 本地 `SKILL.md` 自动同步 + 独立 CLI）
- 优点：客户端只需配置一次唯一 MCP 网关；保留完整 `SKILL.md` 工作流并支持渐进式披露；同时支持人类通过 CLI 直接调用。
- 缺点：需要维护不同 AI 客户端目录的同步适配器。

## 最终决策（Decision）

1. **统一 MCP Gateway（`skrun serve`）**：
   - 用户只需在 AI 客户端注册唯一一个 `skrun` MCP 端点（支持 `stdio` 与 `Streamable HTTP`）。
   - 网关同时利用 MCP 的三类原语：
     - `Tools`：按 `<skill>__<tool>` 命名空间聚合所有已启用 Skill 的方法；
     - `Resources` / `Prompts`：暴露 `skill://<name>/SKILL.md`，支持渐进式披露（启动仅暴露简短描述，按需读取完整工作流）。
2. **本地 `SKILL.md` 自动同步**：
   - 执行 `skrun install <skill>` 时，自动将 `SKILL.md` 同步到用户已接入的 AI 客户端目录（`.claude/skills/`、`.cursor/skills/`、`.agents/skills/` 等），消除跨工具目录碎片化。
3. **CLI 复用同一内核（`skrun run`）**：
   - CLI 与 MCP Gateway 共享同一个 `runtime.Invoke` 调用入口，脱离 AI 也能作为免配环境的通用命令行工具箱使用。

## 影响与权衡（Consequences）

- **正面影响**：工作流 0 损失、零重复配置客户端、同时覆盖 AI Agent 与纯终端两类用户群体。
- **负面影响 / 已知限制**：卸载 Skill（`skrun remove`）时必须同步清理已分发的 `SKILL.md` 文件，避免留下失效引用。

# ADR-0005: SKILL.md 默认同步至跨 Agent 共享目录 `~/.agents/skills` 及所有权隔离

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/registry`、`cmd/skrun`
- **关联决策**：细化 [ADR-0002](./0002-dual-track-workflow-and-mcp-exposure.md) 第 2 条「本地 `SKILL.md` 自动同步」

## 背景与问题（Context）

在 [ADR-0002](./0002-dual-track-workflow-and-mcp-exposure.md) 中确定了 `skrun install` 时需要同步 `SKILL.md` 到本地 AI 客户端目录以保证工作流 0 损失。但在实际落地时，开发者本机往往同时安装了多个 AI Coding Agent（Codex、DeepSeek Harness / dsh、Claude Code、Cursor、Antigravity 等），每个客户端的专属目录各不相同（如 `.claude/skills/`、`.cursor/skills/`、`.dsh/skills/`）。

同时，越来越多主流 Agent 已支持统一的跨 Agent 共享目录 **`~/.agents/skills/`**（目录包结构 `<root>/<skill-name>/SKILL.md`）。若 `skrun` 默认向所有客户端专属目录群发副本，不仅会产生多份冗余文件、增加卸载清理复杂度，还可能误覆盖用户在某个客户端中手动维护的原生 Skill。

## 备选方案（Options Considered）

### 方案 A：安装时默认同时写入所有常见客户端目录（`~/.claude/skills`、`~/.cursor/skills`、`~/.dsh/skills`、`~/.agents/skills`）
- 优点：覆盖最广，不依赖单个客户端是否支持 `~/.agents/skills`。
- 缺点：在用户未安装或未授权的客户端目录创建多余文件；同一 Skill 存在多份磁盘副本，卸载与更新容易产生残留；容易干扰其他已配置好的客户端环境。

### 方案 B：仅适配单一客户端专属目录（如 `~/.dsh/skills`）
- 优点：只影响单一客户端。
- 缺点：与 `skrun`「跨 AI 客户端统一运行时」的产品定位冲突，换用 Codex / Claude / 其他 Agent 时无法自动发现已安装的 Skill 工作流。

### 方案 C：默认仅同步至跨 Agent 共享标准目录 `~/.agents/skills/<skill>/SKILL.md` + `.skrun-managed` 所有权保护，保留可扩展客户端适配器
- 优点：一处同步即可被所有兼容 `~/.agents/skills` 标准的 Agent（Codex、DeepSeek Harness 等）自动发现，无冗余副本；通过 `.skrun-managed` 标记严格区分 `skrun` 托管技能与用户原有技能，安装防误覆盖、卸载防误删；底层保留 `ClientAdapter` 扩展点，后续按需显式对接其他客户端专属目录。
- 缺点：对于尚不扫描 `~/.agents/skills` 的旧版客户端，后续需通过显式客户端接入命令（如 `skrun client connect <client>`）额外开启对应适配器。

## 最终决策（Decision）

1. **默认同步目标**：`skrun install` 默认将 Skill 的工作流文件同步更新至跨 Agent 共享的用户级目录：
   - 路径：`~/.agents/skills/<skill-name>/SKILL.md`（支持通过配置或测试注入覆盖根目录）。
   - 默认**不写入**其他客户端私有目录（如 `~/.claude/skills`、`~/.cursor/skills`、`~/.dsh/skills`），避免未经授权污染用户其他客户端配置。
2. **本地单一事实源（SSOT）**：`skrun` 自身在 `~/.skrun/skills/<skill-name>/`（支持 `$SKRUN_HOME` 覆盖）持久化保存完整的 `skill.yaml`、`SKILL.md` 与 `install.json`（记录安装来源、时间与已同步的目标路径清单）。
3. **所有权保护与安全卸载**：
   - 每次同步至 `~/.agents/skills/<skill-name>/` 时，在同级目录写入 `.skrun-managed` 标记文件；
   - 若目标 `SKILL.md` 已存在且缺少 `.skrun-managed` 标记，说明属于用户手动维护或第三方工具安装的原生 Skill，默认拒绝覆盖（除非显式传入 `Force`）；
   - 执行 `skrun remove` 卸载时，仅清理带有 `.skrun-managed` 标记的同步文件与空目录，绝不误删用户原有技能或删除外层 `~/.agents/skills` 根目录。
4. **可扩展架构**：在 `internal/registry` 中抽象 `ClientSyncer` / `ClientTarget` 接口，默认仅启用 `agents`（`~/.agents/skills`），为后续按需支持特定客户端专属目录预留平滑扩展点。

## 影响与权衡（Consequences）

- **正面影响**：一次同步即可跨 Agent 共享工作流，磁盘状态极简干净；具备明确的所有权边界，保障用户 `~/.agents/skills` 现有技能零破坏。
- **负面影响 / 已知限制**：若某个 AI 客户端未启用 `~/.agents/skills` 扫描，用户需等待后续 `skrun client connect` 显式配置该客户端适配器或手动链接。
- **后续演进路径**：在 v0.2.0 实现统一 MCP 网关（`skrun serve`）与 `skrun client connect` 时，按用户显式选择叠加 MCP 配置注入与特定客户端目录同步。

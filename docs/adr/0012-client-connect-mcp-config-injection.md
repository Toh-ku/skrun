# ADR-0012: `skrun client connect` 多客户端 MCP 配置无损注入与回滚策略

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/registry`、`cmd/skrun`
- **关联决策**：延续 [ADR-0002](./0002-dual-track-workflow-and-mcp-exposure.md) 与 [ADR-0005](./0005-agents-skills-sync-target-and-ownership.md)

## 背景与问题（Context）

在 v0.1.0 ~ v0.2.0 中，`skrun` 已实现了统一 MCP 网关（`skrun serve`）以及默认向跨 Agent 标准目录 `~/.agents/skills` 同步 `SKILL.md`（ADR-0005）。但新用户接入 AI 客户端时仍存在两处摩擦：
1. **手工编辑配置易出错**：Claude Code、Cursor、Codex、Gemini CLI 等客户端的 MCP 配置文件路径与格式各不相同（JSON / TOML、嵌套键位不一），手动粘贴容易写错可执行路径或破坏 JSON 语法。
2. **非标准客户端目录的显式同步**：对于尚未默认扫描 `~/.agents/skills` 的客户端，需要一种由用户显式授权开启的同步与卸载机制。

同时，直接修改用户的第三方 AI 客户端配置文件属于高敏感操作——绝不能覆盖、清空或损坏用户原有的其他 MCP Server 配置。

## 备选方案（Options Considered）

### 方案 A：仅在文档或 CLI 打印配置片段，由用户手动复制粘贴
- 优点：零修改用户文件风险。
- 缺点：新手上手门槛高，Windows 路径转义与多客户端配置繁琐。

### 方案 B：全量反序列化客户端配置结构体后重新序列化写回
- 优点：代码直接。
- 缺点：会丢失目标配置文件中 `skrun` 不认识的扩展字段、注释或格式，存在破坏客户端其他设置的风险。

### 方案 C：抽象 `ClientConnector` 适配器 + 仅增量操作 `skrun` 节点 + 备份与原子写入 + 可逆 `disconnect`
- 优点：一条命令完成接入且对用户原有配置零破坏；支持 `--dry-run` 预览差异；保留 `.bak` 备份与可逆卸载；自然承接 ADR-0005 的显式客户端扩展路径。
- 缺点：需要为每个主流客户端维护准确的配置路径探测器与单测夹具。

## 最终决策（Decision）

1. **统一抽象与首批支持矩阵（`internal/registry`）**：
   - 在 `internal/registry` 新增 `ClientConnector` 接口（`ID`、`Detect`、`Status`、`Connect`、`Disconnect`），与现有 `ClientSyncer` 正交组合。
   - 首批支持主流客户端适配器：`claude`（Claude Code）、`cursor`（Cursor）、`codex`（OpenAI Codex CLI）、`gemini`（Gemini CLI），均支持测试注入配置根目录，禁止硬编码不可测的全局路径。
2. **无损、幂等的配置注入与安全写入规则**：
   - **仅修改单一受管键**：对 JSON 配置以通用 `map[string]any` 保留所有未知顶级字段与其他 `mcpServers` 条目，仅新增/更新 `mcpServers["skrun"]`（TOML 配置如 Codex 仅维护 `[mcp_servers.skrun]` 区块，保留其余内容）。
   - **默认注入内容**：默认写入 `stdio` 接入（指向当前已解析的 `skrun` 可执行路径及 `["serve"]`），支持 `--transport http --url http://127.0.0.1:8765/mcp` 显式切换为 Streamable HTTP 模式。
   - **安全落盘三步法**：
     1. 修改前在同目录写入带时间戳或 `.skrun.bak` 的原文件备份（仅在原文件存在时）；
     2. 解析原文件若存在语法损坏，**拒绝覆盖**并报错提示用户先修复原文件；
     3. 通过同目录临时文件 + 原子重命名（atomic write）落盘，避免中断导致配置文件截断。
   - **支持 `--dry-run`**：允许用户在真正写入前预览目标文件路径及即将写入的配置片段。
3. **工作流目录显式协同与干净卸载**：
   - `skrun client connect <client>` 默认只注入 MCP 端点配置；若该客户端需要专属 `SKILL.md` 目录（或用户显式传入 `--sync-skills`），将该客户端记录到 `$SKRUN_HOME/config.json` 的已启用同步目标列表，并立即同步已安装 Skill 的 `SKILL.md`（严格延续 ADR-0005 `.skrun-managed` 所有权保护）。
   - `skrun client disconnect <client>` 仅移除 `skrun` 对应的 MCP 节点（保留用户其他所有配置），并仅清理带有 `.skrun-managed` 标记的同步文件。
4. **CLI 命令集**：
   - `skrun client list`（探测本机已安装客户端及 `skrun` 接入状态）
   - `skrun client connect <client> [--transport stdio|http] [--url <url>] [--workspace <dir>] [--dry-run]`
   - `skrun client disconnect <client>`

## 影响与权衡（Consequences）

- **正面影响**：将用户接入成本降至一条命令；无损保留与备份机制把修改外部客户端配置的风险降到最低；彻底闭环 ADR-0005 预留的多客户端扩展路径。
- **负面影响 / 已知限制**：第三方客户端若未来调整默认配置文件路径，需要跟进更新对应适配器；JSON 注释（JSONC）在标准 `encoding/json` 写回时无法保留，需在遇到非标准 JSON 时给出提示或做针对性兼容。
- **后续演进路径**：后续可在 `skrun doctor` 中联动检查已连接客户端的 MCP 配置指向是否仍有效（例如二进制路径变更检测）。

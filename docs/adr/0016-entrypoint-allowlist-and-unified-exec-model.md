# ADR-0016: `skill.yaml` 收敛为 `entrypoints` 白名单与原始 `argv` 统一执行模型

- **状态**：Accepted
- **日期**：2026-12-23
- **关联模块**：`internal/spec`、`internal/gateway`、`cmd/skrun`
- **关联决策**：修订 [ADR-0002](./0002-dual-track-workflow-and-mcp-exposure.md)、[ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md)；承接 [ADR-0015](./0015-remove-mcp-stdio-passthrough-mode.md)

## 背景与问题（Context）

在移除 `mode: mcp-stdio`（[ADR-0015](./0015-remove-mcp-stdio-passthrough-mode.md)）后，原有 `mode: command` 依赖在 `skill.yaml` 中为每个子命令静态声明 `tools[]`、`inputs` 和 Go `text/template` `argv` 模板。该方式在迁移真实复杂 Skill（例如包含 25+ 子命令与大量可选 flag 组合的 `huashu-motion`）时暴露出明显痛点：

1. **模板表达力受限**：难以表达大量可选 flag 组合与变长参数，作者被迫为单一 CLI 维护上百行脆弱的 YAML 声明。
2. **上游 `SKILL.md` 迁移成本高**：社区 `SKILL.md` 原本直接描述 CLI 调用方式（如 `om render ... --blur --fps 60`），使用静态 `tools[]` 必须将整份文档改写为几十个 `<skill>__<tool>` 专有名称。
3. **路径参数过严**：`type: file` 逐字段校验拒绝传入 `.`（工作区根目录），也无法优雅适配动态子命令中的混合路径参数。

## 备选方案（Options Considered）

### 方案 A：继续扩充 `tools[]` 模板语法（支持条件 flag、数组参数等）
- 优点：保留每个子命令独立的 JSON Schema 与字段级校验。
- 缺点：等价于重新发明一套复杂的 CLI DSL；维护成本高，仍需开发者逐个翻译子命令并重写上游 `SKILL.md`。

### 方案 B：在宿主机 `~/.agents/skills/<name>/bin/` 自动生成转发垫片（Shim）
- 优点：可不改原版 `SKILL.md` 中的 `<skill-dir>/bin/<cmd>` 调用。
- 缺点：Windows（PowerShell / `.cmd` / Git Bash）与 Unix 跨平台垫片差异复杂；在宿主机技能目录放置可执行脚本违背「所有执行严格位于容器内」的纯粹边界。

### 方案 C（采纳）：`entrypoints` 二进制白名单 + 原始 `argv` 统一执行 + 零本地垫片
- 优点：`skill.yaml` 极简（约 10~15 行）；开发者迁移任意 CLI 镜像或社区 Skill 无需重写子命令模板；CLI 与 MCP 网关共享同一套极简 `Exec` 接口，零冷启动、极低上下文 Token 占用；宿主机目录零可执行文件。
- 缺点：失去 `skill.yaml` 逐字段 `type: file` 参数级校验，文件隔离收敛为容器级 `/workspace` Bind Mount 边界。

## 最终决策（Decision）

1. **`skill.yaml` 执行契约收敛（`internal/spec`）**：
   - 移除 `tools[]`、`inputs` 及 Go `text/template` 命令模板渲染；
   - 新增必填字段 `entrypoints: []string`，声明允许在容器内调用的可执行入口白名单（如 `[om, ffmpeg, ffprobe]`、`[yq]`、`[gitleaks]`）：
     ```yaml
     name: data-query
     version: 1.0.0
     description: Read-only offline querying across YAML/JSON/TOML/XML/CSV using yq v4.
     image: mikefarah/yq:4
     entrypoints:
       - yq
     permissions:
       network: none
       workspace: ro
     ```
   - **安全校验红线**：`entrypoints` 必须非空且去重，禁止空字符串、空白字符、NUL 字节或 `..` 路径穿越；**默认禁止声明裸 Shell 作为入口**（`sh`、`bash`、`ash`、`dash`、`zsh`、`ksh`、`cmd`、`powershell`、`pwsh`，含路径前缀或 `.exe` 变体），防止绕过 `argv` 防注入防线。
2. **双通道统一执行入口（零宿主机本地垫片）**：
   - 宿主机 `~/.agents/skills/<name>/` 仅存放静态文档，**不生成任何本地脚本或可执行垫片**，所有业务执行 100% 在容器内完成。
   - **CLI 入口（`skrun exec`）**：
     - 语法：`skrun exec [--workspace <dir>] [--timeout <dur>] <skill> -- <entrypoint> [args...]`
     - 校验 `<entrypoint>` 命中白名单且 `args` 不含 NUL 字节，直接通过 Docker SDK `ContainerExec` 传入 `append([]string{entrypoint}, args...)` 原始 `argv` 数组（严禁拼接 `sh -c`）。
     - 迁移上游 `SKILL.md` 时只需将顶部命令变量改为 `OM="skrun exec huashu-motion -- om"`，正文命令调用几乎无需改写。
   - **统一 MCP 网关入口（`skrun serve`）**：
     - 每个已安装 Skill 仅暴露 **1 个统一工具** `<skill>__exec`，入参 Schema 为 `{ "entrypoint": string (enum), "args": string[] }`（`additionalProperties: false`）；
     - 同时继续暴露 `skill://<name>/SKILL.md` Resource 与 `<name>` Prompt。
3. **文件隔离边界修订（修订 ADR-0003）**：
   - 文件访问安全由容器级受控 `/workspace` Bind Mount（`none` / `ro` / `rw`）+ `ReadonlyRootfs: true` + `CapDrop: ["ALL"]` + `no-new-privileges:true` 兜底；
   - 挂载工作区时容器 `WorkingDir` 固定为 `/workspace`，相对路径参数自然生效；若检测到宿主机绝对路径参数，仅在严格通过 `ResolveWorkspacePath` 边界校验后映射或直接拦截拒绝。

## 影响与权衡（Consequences）

- **正面影响**：Skill 清单与 `internal/spec` 代码大幅简化；复杂 CLI Skill 迁移顺滑，Agent 可自由使用工具的全部合法参数；MCP 网关 `tools/list` 零冷启动且上下文开销恒定极低。
- **负面影响 / 已知限制**：旧版 `skrun run <skill> <tool> --flag` 动态参数解析与 `tools[]` 清单被 `skrun exec` 与 `entrypoints` 取代；失去单字段 `access: ro` vs `access: rw` 细粒度区分（改由整个工作区 `ro`/`rw` 控制）。
- **后续演进路径**：配合 [ADR-0017](./0017-full-skill-docs-sync-and-managed-manifest.md) 补齐 `references/` 全目录同步，使 Agent 通过阅读完整文档准确构造 `<entrypoint>` 与 `args`。

# skrun 开发者文档（Developer Guide）

本文档面向参与 `skrun` 核心引擎开发、与官方 Skill 仓库 [`skrun-skills`](https://github.com/Toh-ku/skrun-skills) 联调，或基于 `skrun` 构建自定义容器化 Skill 与扩展后端的开发者。

在提交任何核心架构或安全策略修改前，请同时阅读 [`AGENTS.md`](../AGENTS.md) 与 [`docs/adr/README.md`](./adr/README.md)。

---

## 1. 架构与模块边界

`skrun` 坚持 **单二进制、零 CGO 优先、默认最小权限、控制面与数据面分离** 四大原则。各 Go 包之间严格遵循单向依赖边界：

```mermaid
flowchart TD
  CLI["cmd/skrun (CLI & DI 组装)"] --> SPEC["internal/spec (契约模型与静态校验)"]
  CLI --> REG["internal/registry (Git Tap / 本地状态 / 客户端注入 / SKILL.md 同步)"]
  CLI --> GW["internal/gateway (统一 MCP 网关: stdio & Streamable HTTP)"]
  CLI --> RT["internal/runtime (Docker SDK 温池 / mcp-stdio / 路径防线)"]
  CLI --> SEC["internal/secret (AES-256-GCM Secret Broker)"]
  CLI --> AUD["internal/audit (纯 Go SQLite 审计与脱敏)"]
  CLI --> TUI["internal/tui (Bubble Tea 管理面板)"]

  GW --> SPEC
  GW --> RT
  GW --> SEC
  GW --> AUD
  GW --> REG

  RT --> SPEC
  RT --> EGRESS["internal/runtime/egress (域名白名单代理与防 SSRF)"]
  REG --> SPEC
```

### 目录职责与边界约束

| 包路径 | 核心职责 | 边界约束 |
| :--- | :--- | :--- |
| `cmd/skrun` | CLI 子命令路由、参数解析、依赖装配、信号捕获 | **不写核心业务逻辑**；通过窄接口（`cliBackend` / `cliAuditLogger` / `cliSecretStore`）保持可离线单测 |
| `internal/spec` | `skill.yaml` 解析、默认值填充、静态安全校验、安全 `argv` 模板渲染 | **零运行时依赖**；禁止依赖 `runtime`、`gateway` 或容器 SDK |
| `internal/runtime` | `RuntimeBackend` / `MCPStdioBackend` 接口、Docker Go SDK 温池、沙箱配置构造、`ResolveWorkspacePath` 路径防线 | 禁止 `exec.Command("docker", ...)`；非 TTY 输出强制 `stdcopy.StdCopy`；容器必带 `managed-by=skrun` 标签 |
| `internal/runtime/egress` | `network: allowlist` 宿主侧出站 HTTP/CONNECT 代理、单会话凭据隔离与防 SSRF 私有 IP 拦截 | 失败即拒绝（Fail-Closed），禁止降级为无限制网络 |
| `internal/gateway` | 统一 MCP 网关（基于官方 `modelcontextprotocol/go-sdk`）、动态 Skill 发现、MCP Roots 适配、上游 `mcp-stdio` 会话池 | 仅通过 `RuntimeBackend` 与 `SkillStore` 工作；stdio 模式严禁向 `stdout` 写非 JSON-RPC 日志 |
| `internal/registry` | 远端 Git Tap 客户端（`TapManager` / `GitClient`）、本地安装管理（`Manager`）、多客户端 MCP 无损注入（`ClientConnector`）与 `SKILL.md` 同步（`ClientSyncer`） | 仅调用受控硬化 `git` 参数（禁 Hook/符号链接/子模块）；绝不覆盖或删除无 `.skrun-managed` 标记的用户 Skill |
| `internal/secret` | AES-256-GCM 密文库、主密钥管理与按 Skill 显式授权（`Store`） | 绝不在 stdout/stderr/审计库打印任何明文 Secret |
| `internal/audit` | 纯 Go SQLite（`modernc.org/sqlite`）调用审计持久化与敏感字段脱敏 | 写入采用 Fail-Open 策略，避免审计库异常阻塞网关主流程 |
| `internal/tui` | Bubble Tea 交互式管理界面（Skills / Audit / Secrets / Runtime） | 仅通过只读/受限接口消费底层服务，要求交互式 TTY |

### 本地状态与缓存布局

默认位于 `~/.skrun`（可通过 `SKRUN_HOME` 环境变量重定向），跨 Agent 同步目录默认位于 `~/.agents/skills`（可通过 `SKRUN_AGENTS_SKILLS_DIR` 重定向）：

```text
$SKRUN_HOME/
├── config.json               # 已注册的远端 Git Taps 与额外启用的客户端同步目标
├── audit.db                  # 纯 Go SQLite 全链路调用审计日志（自动脱敏）
├── secrets.enc               # AES-256-GCM 加密密钥库（含 global/skill 作用域与 grants）
├── master.key                # 本地自动生成的 32 字节主密钥（权限 0600，可由 SKRUN_MASTER_KEY 覆盖）
├── taps/
│   └── <tap-name>/           # 远端 Git Tap 的 --depth 1 浅克隆缓存（如 official/）
└── skills/
    └── <skill-name>/
        ├── skill.yaml        # 原始清单副本
        ├── SKILL.md          # 原始工作流副本
        └── install.json      # 安装溯源（如 tap:official/media-kit@2c81f7d）与同步记录

$SKRUN_AGENTS_SKILLS_DIR/
└── <skill-name>/
    ├── SKILL.md              # 同步给 AI 客户端的受管工作流
    └── .skrun-managed        # skrun 所有权标记（防止误删/覆盖用户手工编写的 Skill）
```

---

## 2. 开发环境、构建与验证

### 环境要求

- **Go**：`go.mod` 指定版本（推荐 Go 1.24+）
- **容器引擎**：Docker Desktop / Docker Engine / Podman / OrbStack / Colima（运行集成容器执行时需要；全部单元测试可完全离线无 Docker 运行）
- **Git**：运行 `skrun tap add/update` 时需要

### 常用环境变量

| 变量名 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `SKRUN_HOME` | `~/.skrun` | 覆盖 `skrun` 本地状态目录（**强烈建议联调时设为临时目录以隔离真实环境**） |
| `SKRUN_AGENTS_SKILLS_DIR` | `~/.agents/skills` | 覆盖默认跨 Agent `SKILL.md` 同步目录 |
| `SKRUN_MASTER_KEY` | 读取 `$SKRUN_HOME/master.key` | 可选，以十六进制密钥或口令覆盖本地主密钥文件 |
| `SKRUN_GATEWAY_TOKEN` | 无 | `skrun serve --transport http` 未传 `--token` 时的默认 Bearer Token |
| `DOCKER_HOST` | 自动探测 Docker CLI Context | 指定自定义容器引擎 Socket/Named Pipe 地址 |

### 构建与提交前强制验证

任何代码改动提交 PR 前，必须全部通过以下命令（与 `.github/workflows/ci.yml` 一致）：

```bash
go vet ./...
go test -race ./...
go build ./...
```

构建本地调试二进制：

```bash
# macOS / Linux
go build -o bin/skrun ./cmd/skrun

# Windows (PowerShell)
go build -o bin/skrun.exe ./cmd/skrun
```

---

## 3. 与 `skrun-skills` 跨仓库联调指南

假设两个仓库平级放置于工作目录：

```text
workspace/
├── skrun/          # 本仓库（Go 运行时与网关）
└── skrun-skills/   # 官方 Skill 仓库（https://github.com/Toh-ku/skrun-skills）
```

为避免污染宿主机真实的 `~/.skrun` 与 `~/.agents/skills`，联调前先在当前终端设置隔离环境变量：

**PowerShell（Windows）**：

```powershell
$env:SKRUN_HOME = "$PWD\.tmp-e2e\home"
$env:SKRUN_AGENTS_SKILLS_DIR = "$PWD\.tmp-e2e\agents"
go build -o bin\skrun.exe ./cmd/skrun
```

**Bash / Zsh（macOS / Linux）**：

```bash
export SKRUN_HOME="$PWD/.tmp-e2e/home"
export SKRUN_AGENTS_SKILLS_DIR="$PWD/.tmp-e2e/agents"
go build -o bin/skrun ./cmd/skrun
```

### 场景 A：本地未推送 Skill 快速联调

修改 `../skrun-skills/skills/<name>/skill.yaml` 或 `SKILL.md` 后，无需推送 Git 即可直接验证加载、权限校验与运行：

```bash
# 1. 直接按本地路径安装（验证 skill.yaml 语法、安全红线与 SKILL.md 非空）
./bin/skrun install -y ../skrun-skills/skills/media-kit
./bin/skrun install -y ../skrun-skills/skills/data-query

# 2. 或将本地 skills/ 目录作为本地 Tap 根目录
./bin/skrun install -y --tap ../skrun-skills/skills doc-convert

# 3. 检查安装列表与参数帮助
./bin/skrun list
./bin/skrun run data-query query --help

# 4. 验证路径穿越拦截与 SQLite 审计落盘（预期返回退出码 1 且审计状态为 blocked）
./bin/skrun run data-query list_keys --input ../../etc/passwd
./bin/skrun audit --limit 5
```

### 场景 B：远端 Git Tap 全链路联调（ADR-0014）

验证 `skrun` 与 GitHub 上 `skrun-skills` 的真实拉取、索引搜索、溯源记录与增量更新：

```bash
# 1. 注册官方远端 Tap（浅克隆至 $SKRUN_HOME/taps/official）
./bin/skrun tap add official https://github.com/Toh-ku/skrun-skills.git

# 2. 查看 Tap 状态与检索技能
./bin/skrun tap list
./bin/skrun tap search
./bin/skrun tap search github --json

# 3. 通过 <tap>/<skill> 显式命名空间安装（防多 Tap 供应链混淆）
./bin/skrun install -y official/media-kit
./bin/skrun install -y official/doc-convert
./bin/skrun install -y official/data-query
./bin/skrun install -y official/secret-scan
./bin/skrun install -y official/filesystem-mcp
./bin/skrun install -y official/github-mcp

# 4. 检查溯源元数据（source 应为 tap:official/<skill>@<short-sha>）
cat "$SKRUN_HOME/skills/media-kit/install.json"

# 5. 验证增量更新
./bin/skrun tap update official
```

### 场景 C：Secret Broker 与 `network: allowlist` 联调（`github-mcp`）

```bash
# 1. 通过 --stdin 或隐藏交互写入单 Skill 专属密钥
printf '%s\n' "$YOUR_TEST_PAT" | ./bin/skrun secret set GITHUB_PERSONAL_ACCESS_TOKEN --skill github-mcp --stdin

# 或者使用全局密钥 + 显式授权：
# printf '%s\n' "$YOUR_TEST_PAT" | ./bin/skrun secret set GITHUB_PERSONAL_ACCESS_TOKEN --stdin
# ./bin/skrun secret grant GITHUB_PERSONAL_ACCESS_TOKEN --skill github-mcp

# 2. 确认元数据（不显示明文）
./bin/skrun secret list --skill github-mcp
```

当 Docker 容器引擎运行时，启动 `skrun serve` 调用 `github-mcp` 工具：
- `skrun` 自动创建 `Internal: true` 的 Docker 隔离网络 `skrun-allowlist-internal`，容器无法直连公网；
- 容器仅能通过注入的 `HTTP_PROXY` / `HTTPS_PROXY` 经宿主机内建 Egress 代理访问 `api.github.com` 与 `uploads.github.com`；
- 任何访问非白名单域名、非 80/443 端口或内网/元数据的 SSRF 请求将被代理拦截并写入 `skrun audit`（`tool=egress_proxy, status=blocked`）。

### 场景 D：统一 MCP 网关协议联调

**Stdio 协议验证**：`skrun serve` 在标准输入/输出上运行 MCP JSON-RPC 2.0（所有诊断日志仅输出到 `stderr`）。依次发送：
1. `initialize` → 返回 `serverInfo: {name: "skrun"}` 与 `capabilities: {tools, resources, prompts}`
2. `notifications/initialized`
3. `tools/list` → 返回所有已安装 `command` 模式工具（`<skill>__<tool>` 命名空间）及动态拉起的 `mcp-stdio` 上游工具
4. `resources/list` / `resources/read`（`skill://<name>/SKILL.md`） → 返回完整 `SKILL.md` 工作流
5. `prompts/list` / `prompts/get`（`name: "<skill>"`） → 返回按 Skill 封装的提示词

**Streamable HTTP 验证**：

```bash
./bin/skrun serve --transport http --addr 127.0.0.1:8765 --token dev-token
```

```bash
# 注意：本机若配置了全局代理，请加 --noproxy '*' 避免回环请求走代理
curl --noproxy '*' -sS -i -X POST http://127.0.0.1:8765/mcp \
  -H 'Authorization: Bearer dev-token' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"dev","version":"1.0"}}}'
```

---

## 4. `skill.yaml` 完整契约参考

每个 Skill 目录必须同时包含 `skill.yaml` 与非空的 `SKILL.md`。

### 顶层字段

| 字段 | 类型 | 必填 | 默认值 | 说明与校验规则 |
| :--- | :--- | :--- | :--- | :--- |
| `name` | `string` | 是 | — | 匹配 `^[a-z0-9][a-z0-9_-]{0,63}$`，**禁止包含 `__`**（保留给 MCP `<skill>__<tool>` 命名空间），且需与目录名一致 |
| `version` | `string` | 否 | `""` | 推荐 SemVer（如 `1.0.0`） |
| `description` | `string` | 否 | `""` | 简明描述，用于 `tap search`、权限审阅与 MCP Tool 描述 |
| `image` | `string` | 是 | — | 标准 OCI 镜像引用（禁止含空白字符），推荐固定版本 tag |
| `digest` | `string` | 否 | `""` | 可选内容寻址摘要，格式 `sha256:<64位小写hex>`；填写后运行时自动拼接并强制校验 |
| `mode` | `string` | 否 | `command` | `command`（结构化命令模板）或 `mcp-stdio`（上游 MCP 容器 stdio 透传） |
| `command` | `[]string` | 否 | — | **仅 `mode: mcp-stdio` 允许**，用于覆盖镜像默认 `ENTRYPOINT`/`CMD`（不可含 NUL 或 `sh -c "{{...}}"`） |
| `permissions` | `object` | 否 | 最小权限 | 见下表 |
| `tools` | `[]ToolSpec` | `command` 必填 | — | `mode: command` 至少声明 1 个工具；`mode: mcp-stdio` 通常省略，由网关动态发现 |

### `permissions` 字段

| 字段 | 类型 | 默认值 | 允许值与说明 |
| :--- | :--- | :--- | :--- |
| `network` | `string` | `none` | `none`（完全断网）/ `allowlist`（仅允许 `allowed_domains`）/ `full`（放开网络，谨慎使用） |
| `allowed_domains` | `[]string` | `[]` | 仅 `network: allowlist` 时有效且必填；支持精确域名或通配子域（如 `api.github.com`、`*.example.com`） |
| `workspace` | `string` | `none` | `none`（不挂载宿主机目录）/ `ro`（只读挂载至 `/workspace`）/ `rw`（读写挂载至 `/workspace`） |
| `secrets` | `[]string` | `[]` | 环境变量名白名单，匹配 `^[A-Z_][A-Z0-9_]{0,127}$`；未声明密钥绝不注入容器 |
| `memory_mb` | `int64` | `512` | 容器内存上限（MB），同时锁定 `MemorySwap = Memory` 防止 swap 逃逸 |
| `cpus` | `float64` | `1.0` | 容器 CPU 核数上限（换算为 `NanoCPUs`） |

### `tools[]` 与 `inputs` 字段（`mode: command`）

| 字段 | 说明 |
| :--- | :--- |
| `tools[].name` | 匹配 `^[a-z0-9][a-z0-9_-]{0,63}$`，禁止包含 `__`，同一 Skill 内不可重复 |
| `tools[].description` | 暴露给 CLI `--help` 与 MCP `tools/list` |
| `tools[].command` | 非空 `[]string` 结构化 `argv` 数组，支持 Go `text/template`（`missingkey=error`），**严禁 `sh -c "...{{.var}}..."`** |
| `inputs.<param>.type` | `string` / `integer` / `boolean` / `file`；参数名匹配 `^[a-zA-Z_][a-zA-Z0-9_]{0,63}$` |
| `inputs.<param>.access` | 仅 `type: file` 允许，默认 `ro`；若声明 `rw` 则 Skill 级 `permissions.workspace` 必须为 `rw` |
| `inputs.<param>.required` | 布尔值；未提供且无 `default` 时执行前报错拦截 |
| `inputs.<param>.default` | 与 `type` 类型兼容的默认值 |

### 容器运行时兼容要求

- **`mode: command`（温池复用）**：容器启动时覆盖 `Entrypoint: ["/bin/sh", "-c"]` 保活并强制 `ReadonlyRootfs: true`（仅 `/tmp` 挂载 64MB `noexec,nosuid` tmpfs），因此镜像内**必须包含 `/bin/sh` 与 `sleep`**（推荐使用 Alpine/Debian 基础镜像，勿用 `scratch`/distroless）。每次调用通过 `docker exec` 在 `/workspace`（或 `/tmp`）直接执行渲染后的 `argv`。
- **`mode: mcp-stdio`（stdio 透传）**：以 `OpenStdin: true, Tty: false` 附着启动镜像自带的 MCP Server（或顶层 `command` 覆盖），通过 `stdcopy.StdCopy` 严格分离 `stdout`（纯 JSON-RPC）与 `stderr`（诊断缓冲），空闲超过 `--idle-ttl` 自动销毁容器。

---

## 5. 安全模型与工程红线

开发和评审 PR 时必须逐项核对以下安全不变量（详见 [`AGENTS.md`](../AGENTS.md)）：

1. **Docker SDK 规范**：禁止使用 `exec.Command("docker", ...)`；所有容器操作走官方 Docker Go SDK，并在非 TTY 模式下使用 `stdcopy.StdCopy` 解包流。
2. **容器生命周期与回收**：所有受管容器必打 `managed-by=skrun`、`skrun.skill`、`skrun.mode` 标签；后端首次运行自动清理已退出僵尸容器，`SIGINT`/`SIGTERM` 时关闭温池与 `mcp-stdio` 会话。
3. **路径安全防线**：所有 `type: file` 参数先经 `spec.NormalizeRelativeFilePath` 清洗为 POSIX 相对路径，再经 `runtime.ResolveWorkspacePath` 做宿主机目录边界与符号链接/悬空软链逃逸校验。
4. **命令防注入**：`command` 必须按 `argv` 数组逐项模板渲染；`spec.Validate()` 静态拒绝向 `sh`/`bash`/`cmd`/`powershell` 的 `-c`/`/c` 传入模板变量。
5. **密钥最小权限与脱敏**：仅向容器注入 `permissions.secrets` 显式声明且在 Secret Broker 中对该 Skill 授权（或宿主机环境回退）的密钥；审计日志通过 `audit.SanitizeArgs` 与 `audit.SanitizeText` 强制脱敏。
6. **Git Tap 供应链防线（ADR-0014）**：仅允许 `https://`、`ssh://` 与 `git@host:org/repo` 协议；调用 `git` 时强制禁用 `core.hooksPath`、`core.symlinks`、子模块与非白名单协议；多 Tap 同名短名安装 Fail-Closed 拒绝猜测。
7. **HTTP 网关防护（ADR-0006）**：`skrun serve --transport http` 默认仅绑定 `127.0.0.1:8765`，启用 `Origin` 校验防 DNS Rebinding，并支持 `--token` / `SKRUN_GATEWAY_TOKEN` Bearer 鉴权。

---

## 6. 扩展指南与 ADR 流程

### 扩展新的 `RuntimeBackend`

实现 [`internal/runtime/backend.go`](../internal/runtime/backend.go) 中的 `RuntimeBackend`（若需支持 `mode: mcp-stdio` 则同时实现 `MCPStdioBackend`）：

- `HealthCheck(ctx) error`
- `Invoke(ctx, skill, req) (*InvokeResult, error)`
- `Close() error`

随后在 `cmd/skrun/main.go` 中完成装配。任何新后端都必须保留最小权限沙箱、`ResolveWorkspacePath` 校验与 `managed-by=skrun` 垃圾回收语义。

### 扩展新的 AI 客户端连接器

在 [`internal/registry/client_connect.go`](../internal/registry/client_connect.go) 实现 `ClientConnector` 接口并注册到 `DefaultClientConnectors`：
- 必须支持 `DryRun` 预览；
- 写入前必须生成 `.skrun.bak` 备份并采用原子替换（`writeFileAtomic`）；
- 无损保留客户端配置文件中的其他 MCP Server 与无关字段。

### 新增架构决策记录（ADR）

涉及以下变更时，必须先在 `docs/adr/` 新增 ADR（复制 [`docs/adr/template.md`](./adr/template.md)）并更新 [`docs/adr/README.md`](./adr/README.md)：
- 核心接口（`RuntimeBackend`、`Gateway`、`Store` 等）变更；
- `skill.yaml` 契约格式变更；
- 安全模型、沙箱策略或网络/密钥边界调整；
- 引入新的关键第三方依赖。

---

## 7. 常见问题排查（Troubleshooting）

| 现象 / 错误 | 原因 | 处理方式 |
| :--- | :--- | :--- |
| `container engine unreachable` 或 `open //./pipe/dockerDesktopLinuxEngine: The system cannot find the file specified` | Docker Desktop / Podman / Colima 守护进程未启动，或 Docker Context 指向了离线端点 | 启动 Docker Desktop 后运行 `skrun doctor` 验证；或检查 `docker context ls` / `DOCKER_HOST` |
| `skrun run github-mcp` 提示 `uses mode "mcp-stdio"` | `github-mcp` / `filesystem-mcp` 是上游 MCP Server 容器，工具在运行时动态发现，不支持 `skrun run` 直接调用 | 使用 `skrun serve` 或 `skrun client connect <claude\|cursor\|codex\|gemini>` 接入后通过 MCP 调用 |
| `github-mcp` 提示认证失败 / 未读到 Token | 使用了 `skrun secret set GITHUB_PERSONAL_ACCESS_TOKEN`（全局密钥）但尚未授权给 `github-mcp` | 执行 `skrun secret grant GITHUB_PERSONAL_ACCESS_TOKEN --skill github-mcp`，或直接 `skrun secret set GITHUB_PERSONAL_ACCESS_TOKEN --skill github-mcp` |
| `refusing to fall back to unrestricted network` | `network: allowlist` 依赖 Docker 内部网络 `skrun-allowlist-internal` 与宿主机 Egress 代理，当前无法准备时按 Fail-Closed 策略直接阻断 | 确认 Docker 引擎正常运行，且本地不存在同名但 `Internal=false` 的旧网络 |
| `existing SKILL.md is not managed by skrun` | `~/.agents/skills/<name>/SKILL.md` 为用户手工创建（无 `.skrun-managed` 标记） | 若确认要交由 `skrun` 托管，在安装时添加 `--force` |
| Windows 本机 `curl http://127.0.0.1:8765/mcp` 连不上 | 系统环境变量或 WinINET 设置了全局 HTTP 代理，把回环地址转发到了代理端口 | 调试命令添加 `curl --noproxy '*'`，或设置 `NO_PROXY=127.0.0.1,localhost` |
| `skill name is ambiguous across multiple taps` | 多个已注册 Tap 同时存在同名 Skill，短名安装被安全策略阻断 | 使用显式 `<tap>/<skill>` 格式安装，例如 `skrun install official/media-kit` |

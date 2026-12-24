# skrun

**Containerized Agent Skill Runtime & Unified MCP Gateway in Go.**

`skrun` 是一个基于 Go 单二进制、本地优先的容器化 Agent Skill 运行时与统一 MCP 网关：让 Skill 开发者把「运行环境 + 工具契约 + `SKILL.md` 工作流」打包为标准 OCI 镜像与声明式清单；让使用者只需安装 `skrun` 一个二进制工具，即可在**免配本地依赖、大文件零拷贝、默认最小权限沙箱隔离**的前提下，一键将任意 Skill 接入 AI Agent（Claude Code / Cursor / Codex / Gemini CLI / Antigravity）或直接在命令行调用。

> **官方 Skill 仓库**：[`Toh-ku/skrun-skills`](https://github.com/Toh-ku/skrun-skills)（开箱即用的官方 Git Tap）  
> **架构决策（ADR）**：[`docs/adr/README.md`](./docs/adr/README.md) ｜ **工程规范**：[`AGENTS.md`](./AGENTS.md)

---

## 为什么做 skrun？

随着 `SKILL.md` 成为跨 AI 编程助手的通用工作流标准，真实落地中常见三个痛点：

1. **环境配置地狱**：强力工具型 Skill 往往依赖特定版本的 FFmpeg、Pandoc、yq、Gitleaks、Playwright 或 Node/Python 环境，逐个安装会严重污染宿主机。
2. **安全裸奔**：第三方 Skill 脚本若直接在宿主机运行，可能读取 `~/.ssh` / `.env` 密钥、越权修改工作区外文件或向未知域名外传数据。
3. **接入与工作流割裂**：传统 MCP 需逐个维护客户端 JSON，且容易丢失 `SKILL.md` 里的最佳实践；不同 AI 客户端的 Skill 目录与 MCP 配置格式彼此割裂。

## 核心特性

- **单一容器化 CLI 执行模型（ADR-0015 / ADR-0016）**：复用标准 OCI 镜像（Docker / Podman / OrbStack / Colima），通过 `entrypoints` 二进制白名单（禁止裸 Shell）直接以原始 `argv` 执行，无本地可执行垫片，所有执行 100% 位于容器沙箱内。
- **远端 Git Tap 生态分发**：类似 Homebrew 的轻量 Git 索引分发（`skrun tap add/list/search/update/remove`），支持官方与团队私有 Tap，强制协议白名单、禁用仓库 Hook/符号链接，并在多 Tap 同名冲突时 Fail-Closed 消歧。
- **完整文档资产 0 损失（ADR-0005 / ADR-0017）**：`skrun install` 将 `SKILL.md` 及可选静态目录 `references/`、`assets/`（强制 `0o644`、禁符号链接）同步至 `~/.agents/skills/<name>/`，并以 `.skrun-managed` 清单实现安全升级清理与无残留卸载；同时通过统一 MCP 网关暴露 `<skill>__exec` 与 `skill://<name>/SKILL.md`。
- **容器温池与超时自动驱逐（ADR-0001 / ADR-0018）**：容器按需冷启并在空闲 TTL（默认 `5m`）内保活复用，连续多步调用毫秒级响应；执行超时或取消时立即销毁被污染容器，杜绝僵尸子进程残留。
- **大文件零拷贝与路径防线**：控制面仅传路径与原始 `argv`，数据面通过受控 `Bind Mount` 挂载 `/workspace`，严禁 Base64 传大文件；Go 侧通过 `ResolveWorkspacePath` 拦截宿主机越界路径与符号链接逃逸。
- **默认最小权限沙箱与可配重型资源（ADR-0003 / ADR-0018）**：未声明即拒绝——默认 `network: none`、`workspace: none`、`CapDrop: ALL`、只读根文件系统、受上限保护的 `memory_mb` / `cpus` / `tmpfs_mb` / `shm_mb` / `pids_limit` / `timeout_sec`；`network: allowlist` 通过内建域名白名单代理与 Docker 内部网络防绕过/防 SSRF；密钥通过本地 AES-256-GCM Secret Broker 按 Skill 显式授权注入；全链路调用记录至纯 Go SQLite 审计库并自动脱敏。
- **一站式接入与运维**：`skrun client connect` 无损注入 Claude / Cursor / Codex / Gemini 客户端配置（支持 `--dry-run` 与 `.skrun.bak` 备份）；内嵌 Bubble Tea TUI 管理面板（`skrun ui`）可视化巡检 Skills、Audit、Secrets 与 Runtime。

---

## 系统架构

```text
                       [远端 Git Tap: skrun-skills / 私有 Tap]
                                          │ skrun tap add / update (浅克隆 + 禁 Hook)
                                          ▼
[AI Clients: Claude / Cursor / Codex / Gemini] ──(统一 MCP 网关 + SKILL.md/references 同步)──┐
                                                                                              ▼
[开发者终端: skrun exec / tap / secret / ui] ───────────────────────────────► [skrun Go 核心]
                                                                               ├── internal/spec      (skill.yaml entrypoints 与安全配额校验)
                                                                               ├── internal/registry  (Git Tap 索引、本地状态、客户端接入与全目录文档同步)
                                                                               ├── internal/gateway   (统一 MCP 网关: <skill>__exec / Resources / Prompts)
                                                                               ├── internal/runtime   (Docker SDK 温池、超时驱逐、路径防线、Egress 代理)
                                                                               ├── internal/secret    (AES-256-GCM Secret Broker + 按 Skill 授权)
                                                                               ├── internal/audit     (纯 Go SQLite 审计日志与敏感信息脱敏)
                                                                               └── internal/tui       (Bubble Tea 内嵌管理面板)
                                                                                     │
                    ┌────────────────────────────────────────────────────────────────┴──────────────────────────────────────────────────────────────┐
                    ▼ 控制面: Docker Socket (ContainerExec raw argv)                                                                                ▼ 数据面: Bind Mount
          [Skill 隔离容器实例群]  ◄────────────────────────────────────────── /workspace (零拷贝 :ro/:rw) ────────────────────────────────────────► [宿主机授权工作区]
   (FFmpeg / Pandoc / yq / Gitleaks / CLI)
                    │ (仅 network: allowlist 时经内部网络访问)
                    ▼
        [内建域名白名单 Egress 代理 (防 SSRF)]
```

更多架构权衡与演进记录请参阅 [`docs/adr/README.md`](./docs/adr/README.md)。

---

## 快速开始

### 前置依赖

- **容器引擎**：Docker Desktop / Docker Engine / Podman / OrbStack / Colima（运行状态）
- **Git**：用于 `skrun tap add` / `skrun tap update` 拉取远端 Skill 仓库
- **Go 1.24+**：仅从源码构建时需要

### 1. 构建并检查运行环境

```bash
# 从源码构建（Windows 下输出 bin/skrun.exe）
go build -o bin/skrun ./cmd/skrun

# 诊断容器引擎、状态目录、审计库、密钥库、客户端连接与 Git 环境
./bin/skrun doctor
```

### 2. 接入官方 Skill 仓库（`skrun-skills`）并安装 Skill

```bash
# 添加官方远端 Git Tap
./bin/skrun tap add official https://github.com/Toh-ku/skrun-skills.git

# 浏览或按关键字搜索可用 Skill
./bin/skrun tap search
./bin/skrun tap search video

# 安装 Skill（交互展示权限清单并确认，自动同步 SKILL.md 至 ~/.agents/skills）
./bin/skrun install official/media-kit
./bin/skrun install official/data-query
./bin/skrun install official/doc-convert
./bin/skrun install official/secret-scan

# 查看已安装 Skill
./bin/skrun list
```

> **离线 / 本地开发安装**：也可直接安装本仓库示例或本地 `skrun-skills` 目录：
> ```bash
> ./bin/skrun install ./examples/media-kit
> ./bin/skrun install ../skrun-skills/skills/media-kit
> ```

### 3. 命令行直接执行（`skrun exec`）

```bash
# 查看 Skill 允许的入口命令
./bin/skrun exec media-kit

# 在隔离容器中执行（--workspace 默认为当前目录，容器工作目录为 /workspace）
./bin/skrun exec media-kit -- ffprobe -v quiet -print_format json -show_format -show_streams demo.mp4
./bin/skrun exec media-kit -- ffmpeg -y -t 10 -i demo.mp4 -vf "fps=12,scale=800:-1:flags=lanczos" out/demo.gif
./bin/skrun exec data-query -- yq eval keys config.yaml
./bin/skrun exec secret-scan -- gitleaks detect --source /workspace --no-git --no-banner --redact --exit-code 0 --report-format json --report-path /dev/stdout
```

### 4. 配置加密密钥（需要凭证的 Skill）

密钥以 AES-256-GCM 加密保存于 `$SKRUN_HOME/secrets.enc`，**默认按 Skill 最小权限隔离**，未显式授权不会注入容器：

```bash
# 方式 A（推荐）：直接保存为单 Skill 专属密钥（隐藏输入，不落 shell 历史）
./bin/skrun secret set GH_TOKEN --skill github-cli

# 方式 B：保存为全局密钥后显式授权给指定 Skill
./bin/skrun secret set GH_TOKEN
./bin/skrun secret grant GH_TOKEN --skill github-cli

# 查看元数据（绝不打印明文）
./bin/skrun secret list
```

### 5. 一键接入 AI 客户端或启动统一 MCP 网关

在 AI 客户端中只需注册**唯一一个** `skrun` MCP 端点；之后任意 `skrun install` / `skrun remove` 的 Skill 都会动态生效，无需反复修改客户端配置：

```bash
# 查看本机检测到的 AI 客户端及连接状态
./bin/skrun client list

# 预览将写入的配置变更（不修改磁盘）
./bin/skrun client connect claude --dry-run

# 无损接入客户端（自动备份 .skrun.bak；加 --sync-skills 可额外同步至客户端专属目录）
./bin/skrun client connect cursor --sync-skills
```

也可手动启动或配置统一 MCP 网关：

- **方式 A：Stdio（推荐，由本地 AI 客户端自动拉起）**
  ```json
  {
    "mcpServers": {
      "skrun": {
        "command": "skrun",
        "args": ["serve"]
      }
    }
  }
  ```
  > 若需锁定宿主机工作区根目录，可传入 `"args": ["serve", "--workspace", "/path/to/project"]`；未显式指定时默认采用启动目录并自适应客户端 MCP Roots。

- **方式 B：Streamable HTTP（本地常驻网关）**
  ```bash
  ./bin/skrun serve --transport http --addr 127.0.0.1:8765 --token your-local-token
  ```
  ```json
  {
    "mcpServers": {
      "skrun": {
        "url": "http://127.0.0.1:8765/mcp",
        "headers": {
          "Authorization": "Bearer your-local-token"
        }
      }
    }
  }
  ```

### 6. 审计日志、交互式面板与日常维护

```bash
# 查看本地 SQLite 调用审计日志（自动脱敏密钥与敏感参数）
./bin/skrun audit --limit 20
./bin/skrun audit --skill media-kit --status blocked --json

# 打开内嵌 Bubble Tea 管理面板（Skills / Audit / Secrets / Runtime）
./bin/skrun ui

# 拉取远端 Tap 最新 Skill 清单并更新已安装 Skill
./bin/skrun tap update official
./bin/skrun install official/media-kit

# 干净卸载 Skill 并清理受管 SKILL.md
./bin/skrun remove media-kit
```

---

## 命令速查

| 命令 | 说明 |
| :--- | :--- |
| `skrun doctor` | 检查容器引擎、本地状态目录、审计库、密钥库、客户端连接与 Git 环境 |
| `skrun tap <add\|list\|update\|remove\|search>` | 管理远端 Git Tap 索引仓库与本地缓存 |
| `skrun install [-y] [-f] [--tap <ref>] <target>` | 校验 `skill.yaml`、审阅权限、安装 Skill 并同步 `SKILL.md` 与 `references/`/`assets/` |
| `skrun list` | 查看本机已安装的 Skill 及其入口命令、网络与工作区权限 |
| `skrun exec [--workspace <dir>] [--timeout <dur>] <skill> -- <entrypoint> [args...]` | 在沙箱容器中以原始 `argv` 执行 Skill 白名单入口命令 |
| `skrun remove <skill>` | 卸载 Skill 并按 `.skrun-managed` 清单精确清理同步文件 |
| `skrun serve [--transport stdio\|http] [options]` | 启动统一 MCP 网关，聚合所有已安装 Skill 的 `<skill>__exec` / Resources / Prompts |
| `skrun client <list\|connect\|disconnect>` | 无损接入或断开 Claude / Cursor / Codex / Gemini 客户端配置 |
| `skrun secret <set\|list\|grant\|revoke\|delete>` | 管理本地 AES-256-GCM 加密密钥库与按 Skill 授权 |
| `skrun audit [--limit N] [--skill S] [--status S] [--json]` | 查询本地 SQLite 调用审计记录 |
| `skrun ui` | 启动内嵌 Bubble Tea 交互式管理面板（需 TTY） |
| `skrun version` | 打印版本信息 |

---

## 项目目录结构

```text
skrun/
├── cmd/skrun/                  # CLI 入口、子命令分发与依赖组装（含 skrun ui）
├── internal/
│   ├── spec/                   # skill.yaml 契约模型、entrypoints 白名单与资源配额校验
│   ├── runtime/                # RuntimeBackend 接口、Docker SDK 温池、超时驱逐与路径防线
│   │   └── egress/             # network: allowlist 域名白名单出站代理与防 SSRF 拨号器
│   ├── gateway/                # 统一 MCP 网关（stdio / Streamable HTTP、<skill>__exec、MCP Roots）
│   ├── registry/               # 远端 Git Tap 客户端、本地状态管理、客户端注入与全目录文档同步
│   ├── secret/                 # Secret Broker（本地 AES-256-GCM 密文库与按 Skill 授权）
│   ├── audit/                  # 全链路调用审计日志（纯 Go SQLite + 自动脱敏）
│   └── tui/                    # Bubble Tea 内嵌交互式管理面板
├── examples/                   # 内置最小示例 Skill（media-kit）
├── docs/
│   └── adr/                    # 架构决策记录（ADR-0001 ~ ADR-0018）
├── AGENTS.md                   # AI Coding Agent 工程规范与安全红线
└── CONTRIBUTING.md             # 贡献指南
```

---

## 文档与生态导航

- **官方 Skill 索引库**：[`Toh-ku/skrun-skills`](https://github.com/Toh-ku/skrun-skills) — 官方维护的容器化 Skill 集合与 Skill 编写指南
- **架构决策记录（ADR）**：[`docs/adr/README.md`](./docs/adr/README.md) — 18 篇涵盖运行时、沙箱、MCP 网关、Secret Broker、出站代理、Git Tap 与统一入口模型的架构设计文档
- **工程协作规范**：[`AGENTS.md`](./AGENTS.md) 与 [`CONTRIBUTING.md`](./CONTRIBUTING.md)

---

## Roadmap

- [x] **v0.1.0 (MVP)**：Docker SDK 后端 + 容器温池 + `skill.yaml` 解析与安全 `argv` 执行 + `~/.agents/skills` 同步 + 基础 CLI
- [x] **v0.2.0**：统一 MCP Gateway（`stdio` / `Streamable HTTP`、动态发现与 MCP Roots）+ 纯 Go SQLite 审计日志（`skrun serve` / `skrun audit`）
- [x] **v0.3.0**：Secret Broker 本地加密密钥托管（`skrun secret`）+ 域名白名单出站代理与防 SSRF（`network: allowlist`）+ 多客户端无损接入（`skrun client connect`）+ Bubble Tea 内嵌 TUI 管理面板（`skrun ui`）
- [x] **远端 Git Tap 与统一入口模型（ADR-0014 ~ ADR-0018）**：`skrun tap` 远端索引客户端、单一 `entrypoints` + `skrun exec` / `<skill>__exec` 模型、`references/`/`assets/` 全目录静态文档同步、可配重型沙箱资源上限与温池超时驱逐

---

## 参与贡献与开源协议

欢迎通过 Issue 与 Pull Request 参与贡献，提交前请阅读 [`CONTRIBUTING.md`](./CONTRIBUTING.md) 与 [`AGENTS.md`](./AGENTS.md)。

本项目基于 [MIT License](./LICENSE) 开源。

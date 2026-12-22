# skrun

**Containerized Agent Skill Runtime & Unified MCP Gateway in Go.**

`skrun` 是一个基于 Go 的容器化 Agent Skill 运行时与统一网关：让 Skill 开发者把「运行环境 + 工具方法 + `SKILL.md` 工作流」打包为标准 OCI 镜像；让使用者只需安装这一个单二进制工具，就能在**免配本地依赖、零拷贝处理大文件、默认安全沙箱隔离**的前提下，一键把任意 Skill 接入 AI Agent（Claude Code / Cursor / Codex / Gemini CLI）或命令行使用。

---

## 为什么做 skrun？

随着 `SKILL.md` 成为跨 AI 编程助手的通用标准，实际落地时存在三个高频痛点：

1. **环境配置地狱**：许多强力 Skill 依赖特定版本的 Python、Node、Playwright、FFmpeg 或安全扫描工具，用户不想为了试用一个 Skill 污染宿主机环境。
2. **安全裸奔**：第三方 Skill 里的脚本直接在宿主机运行，存在读取 `~/.ssh` / `.env` 密钥、越权改文件或数据外传的供应链风险。
3. **接入与工作流割裂**：传统 MCP 需逐个配置客户端 JSON 且容易丢失 `SKILL.md` 的工作流经验；不同 AI 客户端的 Skill 目录（`.claude/skills/`、`.cursor/skills/`、`.agents/skills/`）彼此割裂。

## 核心特性

- **零依赖安装与复用**：复用 OCI 容器镜像（Docker / Podman / OrbStack / Colima），支持「命令模板零代码改造」与「标准 MCP stdio 透传」两种容器接入模式。
- **工作流 0 损失**：`skrun install` 时自动同步 `SKILL.md` 到本机 AI 客户端目录，并通过统一 MCP 网关的 `Resources / Prompts` 渐进式披露工作流。
- **容器温池（Warm Pool）**：容器按需冷启并在空闲 TTL（默认 5 分钟）内保活复用，连续多步调用毫秒级响应，空闲自动销毁。
- **大文件零拷贝**：控制面仅传相对路径引用，数据面本地通过受控 `Bind Mount` 直接读写 `/workspace`，严禁 Base64 传大文件，Go 侧强制拦截 `../` 路径穿越与软链逃逸。
- **默认最小权限沙箱**：默认 `network: none` 断网运行、只读/受限目录挂载、`CapDrop: ALL`、内存/CPU 限额、按 Skill 隔离的密钥托管（Secret Broker）以及纯 Go SQLite 全链路调用审计。
- **可插拔运行时架构**：通过 `RuntimeBackend` 接口解耦底层容器引擎，默认通过官方 Docker Go SDK 对接本地 Docker / Podman / OrbStack / Colima，并按需扩展更多后端形态。

---

## 系统架构

```text
[AI Agents: Claude Code / Cursor / Codex] ──(统一 MCP 网关 + SKILL.md)──┐
                                                                        ▼
[开发者终端: skrun run / skrun ui] ─────────────────────────────► [skrun Go 核心]
                                                                    ├── internal/spec      (skill.yaml 解析与权限校验)
                                                                    ├── internal/gateway   (MCP Tools/Resources 聚合)
                                                                    ├── internal/runtime   (Docker SDK 温池 + 路径防线 + 沙箱策略)
                                                                    ├── internal/secret    (按 Skill 隔离的密钥托管)
                                                                    └── internal/audit     (SQLite 调用审计日志)
                                                                        │
                             ┌──────────────────────────────────────────┴──────────────────────────────────────────┐
                             ▼ 控制面: Docker Socket (Exec / Attach)                                               ▼ 数据面: Bind Mount
                   [Skill 隔离容器实例群]  ◄─────────────────────────── /workspace (零拷贝 :ro/:rw) ──────────────► [宿主机授权工作区]
               (Playwright / FFmpeg / Semgrep)
```

更多架构权衡与演进决策请查看 [docs/adr/README.md](./docs/adr/README.md)。

---

## 快速开始

```bash
# 1. 从源码构建（Windows 下输出 bin/skrun.exe）
go build -o bin/skrun ./cmd/skrun

# 2. 检查本机容器引擎与 ~/.agents/skills 同步目录状态
./bin/skrun doctor

# 3. 安装示例 Skill（展示权限清单并确认，自动同步 SKILL.md 至 ~/.agents/skills）
./bin/skrun install ./examples/media-kit

# 4. 查看已安装的 Skill
./bin/skrun list

# 5. 在隔离容器中直接运行 Skill 工具（--workspace 默认当前目录）
./bin/skrun run media-kit probe_video --input demo.mp4
./bin/skrun run media-kit to_gif --input demo.mp4 --output out/demo.gif --duration 10

# 6. 启动统一 MCP 网关（聚合所有已安装 Skill 的 Tools / Resources / Prompts）
./bin/skrun serve                                                           # stdio 模式（供 AI 客户端拉起）
./bin/skrun serve --transport http --addr 127.0.0.1:8765 --token my-token   # Streamable HTTP 模式

# 7. 查看本地 SQLite 调用审计日志（自动脱敏密钥与敏感参数）
./bin/skrun audit --limit 20
./bin/skrun audit --skill media-kit --status blocked --json

# 8. 管理加密密钥与按 Skill 最小权限授权（AES-256-GCM，绝不打印明文）
./bin/skrun secret set GITHUB_TOKEN
./bin/skrun secret grant GITHUB_TOKEN --skill github-mcp
./bin/skrun secret list

# 9. 一键无损接入主流 AI 客户端（支持 --dry-run 预览与 .skrun.bak 自动备份）
./bin/skrun client list
./bin/skrun client connect claude --dry-run
./bin/skrun client connect cursor --sync-skills

# 10. 启动内嵌 Bubble Tea 交互式管理面板（Skills / Audit / Secrets / Runtime）
./bin/skrun ui

# 11. 干净卸载 Skill 并清理受管 SKILL.md
./bin/skrun remove media-kit
```

### 接入 AI 客户端（统一 MCP 网关）

既可通过 `skrun client connect <claude|cursor|codex|gemini>` 一键无损注入，也可以手动在 AI 客户端中注册**唯一一个** `skrun` MCP 端点；之后任意 `skrun install` / `skrun remove` 的 Skill（含 `mode: command` 与 `mode: mcp-stdio`）均动态生效，无需重启或重复改配置：

**方式 A：Stdio（推荐，本地客户端自动拉起）**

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

> 若需锁定工作区边界，可显式传入 `"args": ["serve", "--workspace", "/path/to/project"]`；未显式传入时默认使用启动目录，并自动适配客户端 MCP Roots。

**方式 B：Streamable HTTP（本地常驻网关）**

```bash
skrun serve --transport http --addr 127.0.0.1:8765 --token your-local-token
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

---

## 项目目录结构

```text
skrun/
├── cmd/skrun/             # CLI 入口与命令装配（含 skrun ui）
├── internal/
│   ├── spec/              # skill.yaml 契约模型、默认值与合法性校验
│   ├── runtime/           # RuntimeBackend 接口、容器温池、出站白名单代理、沙箱策略与路径穿越防线
│   ├── gateway/           # 统一 MCP 网关（Tools / Resources / Prompts 聚合）
│   ├── registry/          # 本地 Skill 管理、多客户端 MCP 无损接入与 SKILL.md 同步
│   ├── secret/            # Secret Broker（本地 AES-256-GCM 密文库与按 Skill 授权注入）
│   ├── audit/             # 全链路调用审计日志（纯 Go SQLite）
│   └── tui/               # Bubble Tea 内嵌交互式管理面板
├── examples/              # 官方示例 Skill（media-kit / filesystem-mcp）
├── docs/adr/              # 架构决策记录（Architecture Decision Records）
├── AGENTS.md              # AI 协作工程规范与安全红线
└── CONTRIBUTING.md        # 贡献指南
```

---

## Roadmap

- [x] 项目初始化、核心包接口设计、路径安全校验与 ADR 决策文档体系
- [x] **v0.1.0 (MVP)**：Docker SDK 后端 + 温池复用 + `skill.yaml` 解析 + 命令模板执行 + `~/.agents/skills` 同步 + CLI (`doctor` / `install` / `list` / `run` / `remove`)
- [x] **v0.2.0**：统一 MCP Gateway（`stdio` / `Streamable HTTP`，动态发现与 MCP Roots）+ `mode: mcp-stdio` 容器透传 + 纯 Go SQLite 审计日志（`skrun serve` / `skrun audit`）
- [x] **v0.3.0**：Secret Broker 本地加密密钥托管（`skrun secret`）+ 域名白名单出站代理与防 SSRF（`network: allowlist`）+ 多客户端无损接入（`skrun client connect`）+ Bubble Tea 内嵌 TUI 管理面板（`skrun ui`）

---

## 参与贡献与开源协议

欢迎通过 Issue 与 Pull Request 参与贡献，详见 [CONTRIBUTING.md](./CONTRIBUTING.md)。

本项目基于 [MIT License](./LICENSE) 开源。

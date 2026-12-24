# AGENTS.md — skrun 工程与协作指南

本文件面向参与 `skrun` 开发的 AI Coding Agent（Claude Code / Cursor / Codex / Antigravity 等）及人类协作者。开始任何修改前，请先阅读本指南与 [`docs/adr/`](./docs/adr/README.md) 中的相关架构决策。

---

## 1. 项目定位与核心原则

`skrun` 是一个 **Go 单二进制、本地优先的容器化 Agent Skill 运行时与统一 MCP 网关**。

核心设计原则（不可违背）：
1. **单二进制与零 CGO 优先**：避免引入必须依赖 CGO 的第三方库（例如 SQLite 优先选用 `modernc.org/sqlite`），确保 `GOOS=windows/darwin/linux` 交叉编译顺畅。
2. **默认最小权限（Secure by Default）**：未声明即拒绝——网络默认 `none`，工作区默认不挂载，容器默认 `CapDrop: ["ALL"]`、只读根文件系统与内存/CPU 限额。
3. **控制面与数据面分离**：绝不通过 MCP / JSON-RPC Base64 传输大文件；本地走受控 `Bind Mount`，宿主机绝对路径入参必须在 Go 侧通过 `runtime.ResolveWorkspacePath` 校验或拦截。
4. **工作流 0 损失**：不仅暴露容器内执行入口，必须保留并同步 `SKILL.md` 及 `references/`/`assets/` 静态文档资产（通过本地客户端清单化同步与 MCP Resources/Prompts）。

---

## 2. 目录边界与模块职责

- `cmd/skrun/`：仅负责命令行参数解析、TUI 启动与依赖组装，不写核心业务逻辑。
- `internal/spec/`：`skill.yaml` 数据模型、默认值填充与静态校验；**不依赖** `runtime` 或 `gateway`。
- `internal/runtime/`：定义 `RuntimeBackend` 接口、Docker/Podman SDK 封装、Warm Pool 温池、沙箱策略与路径安全防线。
- `internal/gateway/`：统一 MCP 协议聚合与路由层，通过 `RuntimeBackend` 调用底层执行。
- `internal/registry/`：远端 Git Tap 索引拉取、本地缓存与多客户端 `SKILL.md` 同步。
- `internal/secret/`：密钥加密存储与按 Skill 白名单隔离注入。
- `internal/audit/`：调用审计日志持久化与查询。
- `examples/`：可复现的示例 Skill（`skill.yaml` + `SKILL.md` + 可选 `Dockerfile`）。
- `docs/adr/`：架构决策记录（ADR）。

---

## 3. Go 开发与安全红线

### 容器与 Docker SDK 规范
- **禁止拼接 `exec.Command("docker", ...)`** 替代 SDK；统一通过 Docker Go SDK 与容器引擎 Socket 通信。
- **非 TTY 流解包**：读取容器非 TTY 输出时，必须使用 `stdcopy.StdCopy` 分离 `stdout` 与 `stderr`，禁止直接对复用流 `io.ReadAll`。
- **容器标签与垃圾回收**：所有由 `skrun` 创建的容器必须打上 `managed-by=skrun` 标签，并在 `SIGINT`/`SIGTERM` 及启动自检时清理残留僵尸容器。
- **跨平台路径**：宿主机路径使用 `filepath` 处理，映射进容器后**一律转换为 POSIX 路径**（`/workspace/...`）。

### 安全红线
- **禁止绕过路径校验**：所有传入容器的宿主机路径必须经过 `ResolveWorkspacePath`（以及符号链接越界检查）；禁止向 `~/.agents/skills/` 同步符号链接或可执行文件。
- **禁止日志打印密钥**：审计日志（`internal/audit`）与错误日志绝不能记录环境变量中的 Secret 明文。
- **命令防注入**：仅允许执行 `skill.yaml` `entrypoints` 白名单中的非 Shell 入口，并按原始 `argv` 数组直接传给 `ContainerExec`，**禁止**声明裸 Shell 入口或拼接 `sh -c "..."` 执行用户输入。

---

## 4. 架构决策（ADR）管理规范

- 涉及**核心接口变更、协议格式变更（`skill.yaml`）、安全模型调整或引入关键第三方依赖**时，必须先在 `docs/adr/` 新增一篇 ADR（使用 [`docs/adr/template.md`](./docs/adr/template.md)）并更新 [`docs/adr/README.md`](./docs/adr/README.md) 索引表。
- 已 `Accepted` 的 ADR 不可直接删除或篡改历史结论；若后续推翻，新增一篇 ADR 并将旧文档状态改为 `Superseded by ADR-XXXX`。

---

## 5. 验证命令与 Git/PR 规范

提交任何代码变更前，必须确保以下命令全部通过：

```bash
go vet ./...
go test -race ./...
go build ./...
```

- 坚持 **Issue → Feature Branch → PR → CI 通过 → Merge** 流程；
- 提交信息遵循 Conventional Commits：`feat(scope): ...`、`fix(scope): ...`、`docs(adr): ...`、`test(scope): ...`；
- 每次 PR 保持职责单一、附带单元测试，禁止拆分无意义的格式/空格 PR。

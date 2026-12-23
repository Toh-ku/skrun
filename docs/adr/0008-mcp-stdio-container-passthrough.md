# ADR-0008: `mode: mcp-stdio` 容器透传会话模型与 `skill.yaml` 契约扩展

- **状态**：Superseded by [ADR-0015](./0015-remove-mcp-stdio-passthrough-mode.md)
- **日期**：2026-12-21
- **关联模块**：`internal/spec`、`internal/runtime`、`internal/gateway`
- **关联决策**：细化 [ADR-0001](./0001-oci-container-runtime-and-pluggable-backend.md) 第 2 条「MCP 透传模式」与 [ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md)

## 背景与问题（Context）

[ADR-0001](./0001-oci-container-runtime-and-pluggable-backend.md) 确立了两种容器接入形态：
- `mode: command`（v0.1.0 已实现）：容器以 `sleep infinity` 保活，调用时通过 `ContainerExec` 执行 `argv` 模板；
- `mode: mcp-stdio`（v0.2.0 需补齐）：镜像内本身运行一个标准 MCP stdio 服务端，通过容器主进程 `stdin`/`stdout` 进行 JSON-RPC 通信。

在 v0.2.0 落地 `mode: mcp-stdio` 时，需要明确以下契约与实现边界：
1. 现有 `skill.yaml` 仅在 `tools[*].command` 定义了命令模板，对于 `mode: mcp-stdio` 的通用基础镜像（如 `node` / `python` 镜像运行某个 MCP server 入口），是否需要支持顶层可选 `command`？
2. 如何在不破坏现有 `RuntimeBackend` 接口简洁性的前提下，在 `internal/runtime` 暴露容器 stdio 流会话，并严格遵守非 TTY 流 `stdcopy.StdCopy` 解包规范？
3. `mcp-stdio` 容器的温池复用、异常恢复与 Gateway 聚合命名空间如何运作？

## 备选方案（Options Considered）

### 方案 A：直接在 `RuntimeBackend` 主接口新增 stdio 会话方法
- 优点：调用方无需类型断言。
- 缺点：破坏所有已实现的 `RuntimeBackend` 桩/mock（以及未来不支持长连接 stdio 的轻量后端），增加核心接口耦合度。

### 方案 B：扩展独立可选接口 `MCPStdioBackend` + `skill.yaml` 可选顶层 `command` + `stdcopy` 管道桥接
- 优点：保持 `RuntimeBackend` 现有签名完全向后兼容；复用 `DockerBackend` 既有沙箱配置、镜像拉取与 `managed-by=skrun` 垃圾回收逻辑；支持任意标准 MCP OCI 镜像与带参数启动的 MCP 镜像；严格分离 `stdout` JSON-RPC 协议流与 `stderr` 日志流。
- 缺点：Gateway 需对后端做能力检测（判断是否实现 `MCPStdioBackend`），并对长驻容器会话实现独立的生命周期管理。

## 最终决策（Decision）

1. **`skill.yaml` 契约扩展（向后兼容）**：
   - 在 `spec.SkillSpec` 新增可选顶层字段 `command: []string`（YAML key：`command`）：
     - 仅允许在 `mode: mcp-stdio` 下配置；若在 `mode: command` 下声明顶层 `command`，静态校验报错（避免与 `tools[*].command` 语义混淆）。
     - 在 `mode: mcp-stdio` 下省略顶层 `command` 时，直接沿用 OCI 镜像自带的 `ENTRYPOINT`/`CMD`。
     - 顶层 `command` 同样遵循安全红线：禁止空 `argv[0]`、禁止包含 NUL 字节，且执行 `isUnsafeShellEval` 检查。
2. **运行时接口与 Docker SDK 透传实现（`internal/runtime`）**：
   - 新增独立接口 `MCPStdioBackend` 与会话抽象 `StdioSession`（`Stdin() io.WriteCloser`、`Stdout() io.ReadCloser`、`Stderr() string` / 日志读取、`Done() <-chan struct{}`、`Close() error`），由 `DockerBackend` 实现。
   - **容器创建与安全沙箱**：
     - 完整复用与 `command` 模式一致的最小权限策略：`NetworkMode`（默认 `none`）、`CapDrop: ["ALL"]`、`SecurityOpt: ["no-new-privileges:true"]`、`ReadonlyRootfs: true` + 受限 `/tmp` tmpfs、Memory/CPU/PIDs 限额、受控 `/workspace` Bind Mount、白名单 `Secrets` 注入与 `managed-by=skrun` 标签。
     - 配置 `OpenStdin: true`、`AttachStdin: true`、`AttachStdout: true`、`AttachStderr: true`、`StdinOnce: false`、`Tty: false`（严禁开启 TTY，防止终端转义符破坏 JSON-RPC 帧）。
   - **非 TTY 流解包红线**：
     - 通过 Docker SDK `ContainerAttach` 获取复用连接后，启动独立 goroutine 使用 **`stdcopy.StdCopy`** 将复用流精确解包为 `stdoutPipe`（纯 JSON-RPC 字节流）与受限 `stderr` 环形缓冲区，绝不直接对复用流执行裸读。
3. **会话温池复用与网关聚合（`internal/gateway`）**：
   - 网关为 `mode: mcp-stdio` Skill 维护按 `(skillName, workspace, specFingerprint)` 索引的活跃上游 MCP Client 会话池（复用 `idleTTL` 空闲回收机制，默认 5 分钟；容器意外退出时通过 `Done()` 感知并立即驱逐，下次调用自动重建）。
   - 网关作为 MCP Client（基于官方 `go-sdk` `CommandTransport`/`IOTransport` 适配 `StdioSession`）完成上游 `initialize` 握手并调用 `tools/list`：
     - 将上游工具按 `<skill>__<tool>` 命名空间重命名后聚合到统一网关的 `tools/list`；
     - 收到对应 `<skill>__<tool>` 的 `tools/call` 时，剥离前缀转发至上游容器会话，并统一记录审计日志。
   - 在网关或 `DockerBackend.Close()` 时，强制关闭所有 `mcp-stdio` 会话并 `Stop + Remove` 对应容器，确保零僵尸容器残留。

## 影响与权衡（Consequences）

- **正面影响**：社区现成的 Dockerized MCP Server（Python/Node/Rust 编写的任意 stdio MCP 镜像）无需改造即可零代码接入 `skrun`，同时自动获得沙箱隔离、密钥白名单、温池回收与 SQLite 调用审计。
- **负面影响 / 已知限制**：
  - `mode: mcp-stdio` 的工具列表需要启动对应容器完成一次 MCP `initialize` + `tools/list` 握手才能获取，首次 `tools/list` 会有容器冷启动开销（后续在 `idleTTL` 内毫秒级命中温池）；
  - `mcp-stdio` 工具入参由上游容器自身定义，无法在 `skill.yaml` 层面逐字段识别 `type: file`，其文件安全主要依靠容器侧的 `/workspace` 受控 Bind Mount（`:ro` / `:rw` / 不挂载）与沙箱隔离保障；
  - `skrun run` CLI 仍主要面向 `mode: command` 技能（`mcp-stdio` 技能面向 `skrun serve` 统一网关）。
- **后续演进路径**：后续可支持在 `skill.yaml` 中为 `mcp-stdio` 声明工具元数据缓存或延迟激活（Lazy Discovery），进一步降低大量 `mcp-stdio` Skill 并存时的首屏列表延迟。

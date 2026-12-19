# ADR-0001: 采用 Go + OCI 容器引擎与可插拔 RuntimeBackend（含温池复用）

- **状态**：Accepted
- **日期**：2026-12-19
- **关联模块**：`internal/runtime`、`cmd/skrun`

## 背景与问题（Context）

市面上的 Agent Skill 往往依赖复杂的本地运行环境（特定版本 Python/Node、FFmpeg、Playwright、安全扫描工具等），使用者配置门槛高且易污染宿主机。同时，`skrun` 本身需要做到单二进制跨平台分发、低内存常驻，并在连续多步工具调用时保持低延迟。

## 备选方案（Options Considered）

### 方案 A：拼装 `exec.Command("docker", ...)` 调用 CLI
- 优点：初期代码量略少。
- 缺点：跨平台参数转义脆弱、难以解析结构化拉镜像进度、无法精确分离非 TTY 复用流、难以精细管理容器池生命周期。

### 方案 B：直接调用 Docker Go SDK + 抽象 `RuntimeBackend` 接口 + 内存温池
- 优点：通过本地 Socket（Unix Socket / Named Pipe）原生兼容 Docker / Podman / OrbStack / Colima；单二进制分发；通过 Warm Pool 消除高频调用的冷启动延迟；预留远端与 Wasm 扩展口。
- 缺点：MVP 阶段需要宿主机安装兼容 Docker API 的容器引擎。

### 方案 C：完全自研 OS 级沙箱（无容器）
- 优点：免装容器引擎。
- 缺点：无法解决依赖环境打包问题（宿主机缺依赖仍无法运行），且 Windows/macOS/Linux 跨平台维护成本极高。

## 最终决策（Decision）

1. 使用 **Go** 构建单二进制工具，并在 `internal/runtime` 中抽象统一的 `RuntimeBackend` 接口。
2. MVP 阶段实现 `DockerBackend`，直接调用官方 Docker Go SDK 与本地容器引擎通信（禁止拼接 `docker` CLI 命令），并支持两类容器接入形态：
   - **命令模板模式（默认）**：容器以 `sleep infinity` 保活，调用时通过 `ContainerExec` 注入 `argv` 数组执行；
   - **MCP 透传模式**：通过 `ContainerAttach` 直接转发容器主进程的 `stdin`/`stdout` JSON-RPC 流。
3. 引入 **Warm Pool（容器温池）**：以 `map[skillName]*ContainerEntry` + `time.Timer`（默认 TTL 5 分钟）复用运行中的容器，超时或进程退出时自动 `Stop + Remove`；所有容器统一打标 `managed-by=skrun` 防止僵尸残留。
4. 保持 `RuntimeBackend` 接口纯粹，为后续扩展 `RemoteBackend`（连远端 Docker，本地零依赖）与 `WasmBackend`（纯 Go `wazero` 轻量沙箱）预留路径。

## 影响与权衡（Consequences）

- **正面影响**：一次安装容器引擎即可免去后续所有 Skill 的依赖配置；连续多步调用延迟降至毫秒级；跨平台一致体验。
- **负面影响 / 已知限制**：MVP 阶段要求用户本机具备 Docker/Podman/OrbStack；需要通过 `skrun doctor` 降低环境检测与引导成本。
- **后续演进路径**：v0.4 迭代 `RemoteBackend` 与 `WasmBackend`，覆盖完全不愿安装本地容器引擎的用户场景。

# ADR-0006: 采用官方 Go MCP SDK 构建统一网关及传输层安全边界

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/gateway`、`cmd/skrun`
- **关联决策**：细化 [ADR-0002](./0002-dual-track-workflow-and-mcp-exposure.md) 第 1 条「统一 MCP Gateway（`skrun serve`）」

## 背景与问题（Context）

在 v0.2.0 中，`skrun serve` 需要作为本地统一的 Model Context Protocol (MCP) 网关，向 Claude Code、Cursor、Codex、Gemini CLI 等 AI 客户端暴露已安装 Skill 的 `Tools`、`Resources`（`SKILL.md`）与 `Prompts`，同时支持 `stdio` 与 `Streamable HTTP` 两种标准传输方式。

当前需要明确三个基础决策：
1. MCP 协议栈的依赖选型（是否引入外部 SDK、如何保证零 CGO 与规范演进兼容）；
2. `Tools`、`Resources`、`Prompts` 与 `skill.yaml` / `SKILL.md` 的标准化映射契约；
3. 本地 `stdio` 与 `Streamable HTTP` 的安全边界，防止日志污染协议流或本地端口暴露导致 CSRF / DNS Rebinding 风险。

## 备选方案（Options Considered）

### 方案 A：引入官方 Go MCP SDK（`github.com/modelcontextprotocol/go-sdk`）
- 优点：由 MCP 官方维护，纯 Go 实现（零 CGO），原生覆盖 `stdio` 与 `Streamable HTTP` 传输层，同时提供 Server 与 Client 能力（可直接复用于 `mode: mcp-stdio` 上游容器客户端）；紧跟 MCP 协议演进。
- 缺点：引入一个核心第三方协议依赖，需要在 `internal/gateway` 内通过自有类型与接口做薄封装，避免外部 SDK 类型泄漏到 `internal/spec`、`internal/runtime` 或 `internal/audit`。

### 方案 B：引入社区 SDK（如 `github.com/mark3labs/mcp-go`）
- 优点：社区早期生态较活跃、示例多。
- 缺点：非协议官方维护，后续与 MCP 新规范（如 Streamable HTTP 细节、Roots 等扩展能力）可能出现分叉或额外迁移成本。

### 方案 C：纯 Go 标准库自研 JSON-RPC 2.0 + MCP 协议层
- 优点：零第三方协议依赖。
- 缺点：需要自行实现并持续维护 MCP 握手、能力协商、Streamable HTTP 会话与 SSE 分帧、JSON Schema 编解码及上游 Client 逻辑，研发与维护成本过高且容易在多客户端兼容性上踩坑。

## 最终决策（Decision）

1. **协议栈选型**：
   - 采用官方 **`github.com/modelcontextprotocol/go-sdk`** 实现 MCP Server 与（面向 `mcp-stdio` 容器的）MCP Client，严格保持零 CGO 交叉编译能力。
   - SDK 依赖边界限定在 `internal/gateway` 包内部，对外仍以 `gateway.Server` 接口（`ServeStdio` / `ServeHTTP`）及配置结构体交互。
2. **MCP 三类原语映射契约**：
   - **Tools**：
     - 统一命名空间为 `<skill>__<tool>`（由 `internal/spec` 保证名称本身不含 `__`，无歧义反向拆分）；
     - `ToolSpec.Inputs` 映射为标准 JSON Schema：`string` → `string`、`integer` → `integer`、`boolean` → `boolean`、`file` → `string`（在描述中明确标注为工作区内相对路径与 `ro`/`rw` 访问模式）；
     - 执行结果返回标准文本内容（包含 `stdout`，必要时附带 `stderr`）；若进程退出码非 0 或执行出错，设置 `IsError: true` 并返回可读错误信息。
   - **Resources**：
     - 为每个已安装 Skill 暴露 `skill://<name>/SKILL.md`（`MIMEType: "text/markdown"`），支持渐进式披露完整工作流。
   - **Prompts**：
     - 为每个已安装 Skill 暴露同名 Prompt（`<name>`），返回其 `SKILL.md` 工作流指导内容，服务不支持 Resources 的客户端。
3. **`stdio` 传输安全与纯净性约束**：
   - `ServeStdio` 运行期间，进程 `stdout` 仅允许输出 MCP JSON-RPC 协议帧；所有诊断日志、启动提示、审计降级告警一律输出到 `stderr`。
4. **`Streamable HTTP` 本地安全边界**：
   - 默认监听地址强制为本地回环 **`127.0.0.1:8765`**（禁止默认监听 `0.0.0.0`）。
   - 启用 **`Origin` 校验**：当请求携带 `Origin` 头且非本地回环来源（`localhost` / `127.0.0.1` / `[::1]`）时默认拒绝（HTTP 403），防范浏览器跨站请求与 DNS Rebinding 攻击。
   - 支持可选 **`--token` 静态 Bearer 鉴权**（校验 `Authorization: Bearer <token>`，使用常量时间比较）；若用户显式绑定非回环地址但未配置 `--token`，需在 `stderr` 输出明确安全警告（或要求显式确认）。
   - 监听 `ctx` 取消（`SIGINT`/`SIGTERM`）并执行优雅停机（Graceful Shutdown）及底层容器温池清理。

## 影响与权衡（Consequences）

- **正面影响**：一步对齐官方 MCP 协议与主流客户端（Claude Code / Cursor / Codex / Gemini CLI）；同时复用官方 SDK Client 降低 `mcp-stdio` 透传实现复杂度；默认安全策略有效防止本地网关被恶意网页利用。
- **负面影响 / 已知限制**：引入了 `go-sdk` 依赖，需在 `go.mod` 中锁定版本并通过适配层隔离 SDK API 变动。
- **后续演进路径**：待 v0.2.1 / v0.3 实现 `skrun client connect` 时，可直接生成指向 `skrun serve`（`stdio` 或 `http`）的标准客户端配置片段。

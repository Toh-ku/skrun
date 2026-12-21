# ADR-0007: 网关动态 Skill 发现与 MCP Roots 工作区授权策略

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/gateway`、`internal/registry`、`internal/runtime`
- **关联决策**：细化 [ADR-0002](./0002-dual-track-workflow-and-mcp-exposure.md) 与 [ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md)

## 背景与问题（Context）

`skrun serve` 作为常驻进程为 AI 客户端提供统一 MCP 服务，在真实使用中存在两个高频交互问题：
1. **Skill 变更热生效**：用户在另一个终端执行 `skrun install` 或 `skrun remove` 后，如果网关只在启动时快照加载一次已安装 Skill，用户必须手动重启 AI 客户端或重连 MCP 才能看到新工具。
2. **多项目工作区定位与安全边界**：`skrun` 坚持控制面传相对路径、数据面通过受控 `Bind Mount` 挂载 `/workspace`。如果 AI 客户端在用户切换工程目录后通过 MCP `roots` 协议通告当前项目根目录，网关应如何在「无缝使用」与「防止任意目录越权挂载」之间建立明确边界？

## 备选方案（Options Considered）

### 方案 A：启动时静态加载 Skill + 严格写死单一 `--workspace`
- 优点：实现最简单，状态完全不可变。
- 缺点：每次安装/卸载 Skill 都需要重启 `skrun serve` / AI 客户端；全局配置一个 `skrun serve` 端点后，在不同项目目录中复用体验割裂。

### 方案 B：每次列表/调用动态读取已安装 Skill + `--workspace` 基线结合 MCP Roots 授权解析
- 优点：新装/卸载 Skill 立即生效，无需重启客户端；兼顾显式 `--workspace` 与支持 MCP Roots 的现代客户端；保留清晰的安全校验边界。
- 缺点：每次 `list` 需要扫描本地 `~/.skrun/skills`（本地目录文件极少，耗时在毫秒级以内）；对 `mcp-stdio` 上游容器需要区分不同工作区的会话隔离。

## 最终决策（Decision）

1. **动态 Skill 发现（No-Restart Refresh）**：
   - 网关不在启动时永久缓存 Skill 清单，而是在每次处理 `tools/list`、`resources/list`、`prompts/list`、`tools/call`、`resources/read`、`prompts/get` 时，通过 `registry.Manager` 读取当前 `$SKRUN_HOME/skills` 中的已安装 Skill。
   - 单个损坏或非法的 Skill 清单不应导致整个网关崩溃：记录告警到 `stderr` 并跳过该异常项（或在读取具体损坏 Skill 时返回明确错误）。
   - 若某 Skill 已被卸载，后续调用直接返回未安装错误，且相关 `mcp-stdio` 缓存会话需被清理或失效。
2. **工作区（Workspace）解析优先级与安全约束**：
   - **启动参数 `--workspace <dir>`**：显式指定时的默认工作区；若启动时未指定，默认取 `skrun serve` 启动时的当前工作目录（`os.Getwd()`）。
   - **MCP Roots 协同解析**：
     - 当客户端在 MCP 协议中声明支持 `roots` 能力，且当前调用未显式锁定严格单目录模式时，网关可查询当前会话的 `roots/list`，解析首个合法本地 `file://` URI 为候选工作区；
     - **越界防护**：若用户启动 `skrun serve` 时显式传入了 `--workspace <dir>`，则将其作为授权边界，仅当客户端上报的 root 位于该授权目录之内（或其本身）时才允许采用，否则回退或拒绝；若未显式传入 `--workspace`，则采纳客户端上报的合法本地目录（并经 `runtime.ValidateWorkspaceDir` 校验其存在且为真实目录），客户端无 roots 时回退至启动目录。
     - 严格拒绝非 `file://` scheme、包含 NUL 字节、指向不存在路径或非目录的 root URI。
3. **无工作区与最小权限兜底**：
   - 当 Skill 声明 `permissions.workspace: none` 时，不挂载任何宿主机目录，也不要求工作区非空。
   - 当 Skill 声明 `permissions.workspace: ro|rw` 但无法解析出合法工作区目录时，立即拒绝执行并在审计日志中记为 `blocked`。
   - 所有 `type: file` 参数依然强制经过 `spec.NormalizeRelativeFilePath` 与 `runtime.ResolveWorkspacePath`（含软链接越界检测），安全防线不因 MCP Roots 放宽。

## 影响与权衡（Consequences）

- **正面影响**：用户安装或卸载 Skill 后即可在 AI 客户端中使用最新工具与 `SKILL.md`；在显式 `--workspace` 保护与自动适配 MCP Roots 之间取得平衡，不破坏零拷贝数据面安全模型。
- **负面影响 / 已知限制**：部分老旧 MCP 客户端在未收到 `notifications/tools/list_changed` 时不会自动刷新工具缓存，需要用户手动刷新一次工具列表；若同一会话存在多个 roots，当前默认优先匹配首个合法 root。
- **后续演进路径**：后续可增加文件监听（fsnotify）自动推送 `notifications/tools/list_changed` 与 `notifications/resources/list_changed`，并支持多 Root 显式选择策略。

# ADR-0013: 基于 Bubble Tea 的单二进制内嵌 TUI 管理面板（`skrun ui`）架构边界

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/tui`、`cmd/skrun`
- **关联决策**：遵循 `AGENTS.md` 单二进制零 CGO 与模块分层原则

## 背景与问题（Context）

随着 v0.2.0 与 v0.3.0 陆续落地 Skill 管理、统一 MCP 网关、SQLite 调用审计、Secret Broker 密钥授权与出站白名单拦截，用户需要一个直观的本地管理界面来集中查看：
- 已安装 Skill 及其沙箱权限与 `SKILL.md` 工作流；
- 近期调用审计流（快速筛选 `blocked` / `error` 事件并查看脱敏参数与报错）；
- 密钥托管与按 Skill 授权状态；
- 本机容器引擎与 `managed-by=skrun` 运行中容器状态。

需要决定管理界面的形态（内嵌 TUI 还是本地 Web UI）以及其在代码库中的模块职责边界。

## 备选方案（Options Considered）

### 方案 A：内嵌本地 Web Dashboard（Go `embed` + 前端 SPA + HTTP 监听）
- 优点：富图形化交互能力强。
- 缺点：引入 Node/前端构建工具链或增大二进制体积；额外暴露本地 HTTP 端口带来 CSRF/鉴权维护面；脱离终端流，在 SSH / 纯终端开发场景使用不便。

### 方案 B：基于 Bubble Tea（`github.com/charmbracelet/bubbletea` + `lipgloss`）的纯 Go 内嵌 TUI（`skrun ui`）
- 优点：100% 纯 Go（零 CGO、零前端构建依赖），天然契合单二进制分发与开发者终端工作流；在本地终端、SSH、WSL、Windows Terminal 下均可开箱即用；不额外监听网络端口，攻击面极小。
- 缺点：受限于终端尺寸，长文本与复杂表单交互需要合理设计分页与快捷键提示。

## 最终决策（Decision）

1. **技术选型**：
   - 采用纯 Go 的 **`github.com/charmbracelet/bubbletea`** 与 **`github.com/charmbracelet/lipgloss`**（及必要的 `bubbles` 基础组件）实现 `skrun ui` 交互式管理面板，确保零 CGO 与 `GOOS=windows/darwin/linux` 交叉编译不受影响。
2. **严格的目录与职责边界（`internal/tui`）**：
   - 新增 `internal/tui` 包专门承载 TUI 的 Elm 架构状态机（Model / Update / View）与视图渲染；`cmd/skrun` 仅负责组装依赖并启动 `tui.Run(...)`。
   - **禁止跨层直连**：`internal/tui` 严禁直接访问 Docker Socket、直接操作 SQLite 文件或直接读写 `secrets.enc`，所有数据读取与操作必须通过已有的接口/管理器注入（`registry.Manager`、`audit.Logger`、`secret.Store`、`runtime.RuntimeBackend`），确保核心业务与安全逻辑单一事实源。
3. **v0.3.0 核心视图范围**：
   - **Skills 视图**：展示已安装 Skill、模式（`command`/`mcp-stdio`）、权限摘要，支持内嵌查看 `SKILL.md` 与确认卸载；
   - **Audit 视图**：分页/筛选浏览本地审计记录（按 Skill / Caller / Status 过滤，高亮 `blocked` 与 `error`），展开查看脱敏参数与错误详情；
   - **Secrets 视图**：展示密钥键名与 Skill 授权映射（支持授予/撤销授权与删除）；
   - **Runtime 视图**：展示容器引擎状态及受管容器列表，支持一键清理僵尸容器。
4. **安全与运行环境红线**：
   - **零明文展示**：TUI 任何视图与剪贴板导出均严禁展示密钥明文值，仅展示键名、掩码（如 `********`）及授权关系。
   - **非 TTY 安全退出**：若 `skrun ui` 在非交互式终端（如重定向管道、CI 环境）中启动，直接向 `stderr` 输出清晰提示并返回非零退出码，不卡死进程。
   - **可测试性**：TUI 的核心状态流转（`Update` 与关键 `View` 渲染）通过注入 mock 接口编写离线单元测试，不依赖真实终端或 Docker。

## 影响与权衡（Consequences）

- **正面影响**：零额外攻击面与零前端构建成本即可获得开箱即用的可视化运维与安全审计体验，且严格保持 Go 核心模块解耦。
- **负面影响 / 已知限制**：引入 Charmbracelet 系列 Go 依赖会略微增加编译产物尺寸；极窄终端窗口下需做好自适应截断处理。
- **后续演进路径**：后续可在 `Audit` 视图支持实时轮询刷新（Live Tail），并在 v0.4.0 扩展展示 `RemoteBackend` 远端引擎状态。

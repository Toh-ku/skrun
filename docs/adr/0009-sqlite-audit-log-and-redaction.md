# ADR-0009: 纯 Go SQLite 审计日志存储 Schema 与脱敏规范

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/audit`、`cmd/skrun`、`internal/gateway`
- **关联决策**：细化 [ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md) 第 3 条「全链路审计」

## 背景与问题（Context）

[ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md) 明确要求使用纯 Go SQLite（`modernc.org/sqlite`，零 CGO）记录每一次 Skill 调用的完整审计轨迹，同时遵循「严禁日志打印密钥」的安全红线。

随着 v0.2.0 同时具备 `skrun run`（短生命周期 CLI 进程）与 `skrun serve`（长生命周期 MCP 网关进程），两个进程可能并发写入同一本地审计库。因此需要在实现前明确：
1. SQLite 存储位置、并发配置与表结构迁移机制；
2. 审计记录的字段语义与查询过滤契约；
3. 参数与错误信息的脱敏、截断策略以及写入失败时的容错行为。

## 备选方案（Options Considered）

### 方案 A：JSONL 文本日志文件
- 优点：零第三方依赖，追加写入极简。
- 缺点：按 Skill / 状态 / 时间范围筛选统计效率低；多进程并发追加容易交错损坏行结构；违背 ADR-0003 已定案的 SQLite 架构。

### 方案 B：纯 Go SQLite（`modernc.org/sqlite`）+ WAL 并发模式 + 双重脱敏与截断管道
- 优点：零 CGO 保持 `windows/darwin/linux` 交叉编译顺畅；原生支持 ACID 并发写入与索引查询；为 v0.3.0 Bubble Tea TUI 审计视图直接提供结构化数据源。
- 缺点：引入纯 Go SQLite 驱动会适度增加单二进制体积，且需妥善处理 Windows 下的连接关闭以释放文件句柄。

## 最终决策（Decision）

1. **存储路径与并发配置**：
   - 默认数据库路径为 `$SKRUN_HOME/audit.db`（默认 `~/.skrun/audit.db`，支持构造选项覆盖用于单元测试）；目录权限 `0o700`，文件权限尽力收敛为 `0o600`（Unix）。
   - 使用 `database/sql` + `modernc.org/sqlite`，初始化时启用：
     - `PRAGMA journal_mode=WAL;`（提升 `skrun run` 与 `skrun serve` 并发读写能力）；
     - `PRAGMA busy_timeout=5000;`（避免短暂写锁竞争直接失败）；
     - `PRAGMA synchronous=NORMAL;`；
     - `SetMaxOpenConns(1)`（单进程内串行写连接，消除 SQLite `SQLITE_BUSY` 内部争用）。
   - 使用 `PRAGMA user_version` 管理轻量幂等建表与后续 Schema 迁移。
2. **表结构与查询接口**：
   - 主表 `audit_logs`：
     - `id INTEGER PRIMARY KEY AUTOINCREMENT`
     - `timestamp TEXT NOT NULL`（RFC3339Nano UTC）
     - `caller TEXT NOT NULL`（标准值：`cli`、`mcp-stdio`、`mcp-http`）
     - `skill_name TEXT NOT NULL`
     - `tool_name TEXT NOT NULL`
     - `args_json TEXT NOT NULL`
     - `status TEXT NOT NULL`（标准值：`ok`、`error`、`blocked`）
     - `exit_code INTEGER NOT NULL`
     - `duration_ms INTEGER NOT NULL`
     - `error_msg TEXT NOT NULL`
   - 索引：`idx_audit_logs_timestamp (timestamp DESC, id DESC)`、`idx_audit_logs_skill (skill_name, id DESC)`、`idx_audit_logs_status (status, id DESC)`。
   - 在保留现有 `Logger.Log` / `Logger.List` / `Logger.Close` 签名的基础上，新增结构化筛选方法 `Query(ctx context.Context, filter QueryFilter) ([]Record, error)`，支持按 `SkillName`、`Caller`、`Status`、`Limit` 查询，供 `skrun audit` 与后续 TUI 复用。
3. **敏感信息脱敏与体积上限红线**：
   - **零密钥传入原则**：`audit.Record` 绝不包含环境变量或 `Secrets` 映射字段。
   - **双重脱敏管道**：落盘前对 `args_json` 与 `error_msg` 统一执行脱敏：
     1. **键名脱敏**：对 JSON 参数树中键名命中敏感词（大小写不敏感包含 `secret`、`token`、`password`、`passwd`、`api_key`、`apikey`、`private_key`、`credential`、`authorization`、`cookie`）的值统一替换为 `"[REDACTED]"`；
     2. **已知值擦除**：调用方可将本次注入容器的 Secret 值集合作为可选擦除列表传入脱敏函数（仅用于内存匹配替换，绝不落盘），在 `args_json` 与 `error_msg` 中出现对应明文子串时一律替换为 `"[REDACTED]"`。
   - **体积截断**：单条记录的 `args_json` 上限 8 KiB、`error_msg` 上限 4 KiB，超出部分截断并追加 `"...[truncated]"`，防止异常调用写爆本地磁盘。
4. **容错与全链路覆盖**：
   - 所有调用路径（`skrun run`、`skrun serve` 中的 `command` 与 `mcp-stdio` 工具调用）以及前置拦截事件（路径越界、工作区缺失、参数校验失败）均需记账，拦截事件记为 `status="blocked"`。
   - 审计写入失败时采取 **Fail-Open + 告警**：将错误输出至 `stderr`，不中断正常工具执行（且确保绝不污染 MCP `stdio` 的 `stdout`）；同时在 `skrun doctor` 中增加审计库可用性检查。

## 影响与权衡（Consequences）

- **正面影响**：CLI 与 MCP 网关拥有统一、可检索、防密钥泄漏的本地审计账本，且零 CGO 兼容全平台分发，并为 v0.3.0 TUI 面板直接奠定数据层基础。
- **负面影响 / 已知限制**：基于关键字与已知密钥值的脱敏无法覆盖未申报且字段名无特征的自定义敏感内容；长期高频使用后数据库文件会持续增长。
- **后续演进路径**：后续版本可增加 `skrun audit prune --before <duration>` 日志轮转清理命令，以及在 v0.3.0 TUI 中提供实时审计流查看。

# ADR-0010: Secret Broker 本地加密存储与按 Skill 显式授权模型

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/secret`、`cmd/skrun`、`internal/gateway`、`internal/runtime`
- **关联决策**：细化 [ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md) 第 3 条「密钥隔离」与 [ADR-0009](./0009-sqlite-audit-log-and-redaction.md)

## 背景与问题（Context）

在 v0.1.0 与 v0.2.0 中，Skill 所需的密钥通过 `os.LookupEnv` 从宿主机环境变量中按 `permissions.secrets` 白名单读取并注入容器。这一方式存在两个明显短板：
1. **宿主机明文暴露**：用户仍需将 `GITHUB_TOKEN`、`OPENAI_API_KEY` 等长期凭证以明文写入 Shell Profile 或 `.env`，容易被宿主机其他脚本或进程意外读取。
2. **缺少细粒度按 Skill 授权**：不同第三方 Skill 若都声明了同一个常见键名（例如 `API_KEY` 或 `GITHUB_TOKEN`），仅凭环境变量无法区分「允许 Skill A 使用、禁止 Skill B 使用」，也无法为不同 Skill 绑定不同的密钥值。

同时，`skrun` 坚持单二进制与零 CGO 跨平台交叉编译（Windows / macOS / Linux），因此需要一套无 CGO 依赖、安全且对 CLI / MCP 网关均友好的本地 Secret Broker 方案。

## 备选方案（Options Considered）

### 方案 A：强依赖各平台原生 Keychain（通过 CGO 绑定 macOS Keychain / libsecret / WinCred）
- 优点：复用系统级凭据管理器。
- 缺点：在 Linux / macOS 上往往引入 CGO 或桌面 D-Bus 依赖，在无头服务器/SSH/WSL 环境下容易不可用，违背 `skrun` 零 CGO 交叉编译原则。

### 方案 B：纯 Go 本地加密 Vault（`$SKRUN_HOME/secrets.enc`）+ 显式按 Skill 授权（Grant）+ 可插拔 Master Key Provider
- 优点：100% 纯 Go（零 CGO），全平台行为一致；使用 `AES-256-GCM` 认证加密保护静态存储；通过显式 Grant 表严格隔离跨 Skill 密钥访问；支持后续无缝接入外部 Keyring / 环境变量主密钥提供器。
- 缺点：需要妥善管理主密钥（Master Key）的生成、权限与解锁体验。

## 最终决策（Decision）

1. **纯 Go 静态加密存储（`internal/secret`）**：
   - 默认密文库落盘于 `$SKRUN_HOME/secrets.enc`（文件权限 `0o600`，目录权限 `0o700`），采用标准 `AES-256-GCM` 认证加密与每次写入随机 Nonce，写入采用临时文件原子替换（atomic rename）。
   - 抽象 `MasterKeyProvider` 接口：
     - 支持通过受限本地密钥文件（`$SKRUN_HOME/master.key`，权限 `0o600`，Windows 下配合用户私有目录权限）实现默认开箱即用的无感解锁（确保 `skrun serve` 在非交互式 AI 客户端拉起时不会卡死在密码输入提示）；
     - 同步支持通过 `$SKRUN_MASTER_KEY` 环境变量或口令派生（`Argon2id`）模式供高安全场景显式启用。
2. **显式按 Skill 授权与作用域隔离（Grant Model）**：
   - 密钥库内部区分两层数据：
     - **密钥条目（Secrets）**：支持全局命名密钥（如 `GITHUB_TOKEN`）以及 Skill 专属覆盖密钥（`skill:<name>/<key>`）；
     - **授权矩阵（Grants）**：记录 `skillName -> allowedSecretKeys` 的显式授权集合。
   - **双重白名单校验**：某 Skill 要获取密钥 `K`，必须**同时满足**：
     1. 该 Skill 的 `skill.yaml` 在 `permissions.secrets` 中声明了 `K`；
     2. 用户已通过 `skrun secret grant K --skill <name>`（或 `skrun secret set K --skill <name>`）显式授权给该 Skill。
   - 未获授权的 Skill 即使在 `skill.yaml` 中声明了同名密钥，也不会获得该密钥值。
3. **CLI 管理与安全交互（`skrun secret`）**：
   - 提供 `skrun secret set <KEY> [--skill <name>]`（终端隐藏回显读取或 `--stdin` 读取，禁止鼓励通过命令行参数传明文）、`skrun secret list [--skill <name>]`（仅列键名、作用域与授权关系，**永不打印明文值**）、`skrun secret grant <KEY> --skill <name>`、`skrun secret revoke <KEY> --skill <name>`、`skrun secret delete <KEY> [--skill <name>]`。
4. **运行时解析优先级与审计联动**：
   - `skrun run` 与 `skrun serve` 统一通过 `secret.Store.GetForSkill` 解析密钥；若某声明密钥未在 Secret Broker 中配置，可按显式开关/兼容策略回退读取宿主机环境变量（并在 `skrun doctor` 中提示建议迁移至 Secret Broker）。
   - 解析出的所有密钥值必须立即送入 `audit.SecretValues` 内存擦除列表，严禁在日志、报错或审计库中出现任何明文。

## 影响与权衡（Consequences）

- **正面影响**：彻底消除长期密钥在 `.env` 中的明文散落与跨 Skill 越权共享，同时保持纯 Go 零 CGO 单二进制分发与非交互式 MCP 网关的顺畅启动。
- **负面影响 / 已知限制**：默认本地 `master.key` 模式侧重防误泄漏、防跨 Skill 隔离与防静态明文扫描，若攻击者已获得当前宿主机用户完整文件读取权限仍可读取 `master.key`（高敏用户需启用口令/外部主密钥模式）。
- **后续演进路径**：后续可在不改变 `secret.Store` 接口的前提下，新增纯 Go 平台凭据提供器（如 Windows DPAPI、macOS Security CLI / Keychain 封装）作为 `MasterKeyProvider` 实现，并在 `skrun ui` 中提供可视化的密钥授权管理面板。

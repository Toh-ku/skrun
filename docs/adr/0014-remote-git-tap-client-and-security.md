# ADR-0014: 远端 Git Tap 客户端拉取机制、本地缓存布局与供应链防混淆规则

- **状态**：Accepted
- **日期**：2026-12-23
- **关联模块**：`internal/registry`、`cmd/skrun`
- **关联决策**：细化 [ADR-0004](./0004-oci-registry-and-git-tap-distribution.md) 第 2 条「轻量 Git Tap 索引分发」

## 背景与问题（Context）

[ADR-0004](./0004-oci-registry-and-git-tap-distribution.md) 确立了「OCI 镜像仓库 + 轻量 Git Tap 索引库」的分发体系。在 v0.1.0 ~ v0.3.0 中，`internal/registry` 仅实现了针对本地目录（`./examples` 或 `--tap <dir>`）的 `LocalTapRegistry`，尚未补齐远端 Git Tap 的添加、缓存、更新、检索与按名安装能力。

在落地客户端远端 Git Tap 时，需要明确三个关键工程与安全决策：
1. Git 传输层实现选型（受控调用本机 `git` 还是引入纯 Go `go-git` 库）；
2. 本地缓存与配置目录布局（如何与现有 `$SKRUN_HOME/config.json` 及 `LocalTapRegistry` 复用衔接）；
3. 防止恶意 Tap 仓库在 `clone/update` 阶段触发 Hook/协议 RCE，以及防止多 Tap 同名 Skill 抢注（Dependency Confusion）。

## 备选方案（Options Considered）

### 方案 A：受控调用本机 `git` 可执行文件（封装在 `GitClient` 接口之后）
- 优点：零新增第三方 Go 依赖，不膨胀单二进制体积；天然继承开发者已配置的 `~/.ssh/config`、`~/.gitconfig` 代理、镜像源（`url.insteadOf`）及企业私有库凭据管理器（如 Windows Git Credential Manager）；浅克隆与增量拉取稳定成熟。
- 缺点：要求宿主机已安装 `git`（对目标开发者群体几乎普遍满足，且可通过 `skrun doctor` 检测提示）。

### 方案 B：引入纯 Go `github.com/go-git/go-git/v5`
- 优点：不依赖宿主机 `git` 二进制。
- 缺点：引入庞大的第三方依赖树；对企业 HTTPS 代理、Windows Credential Manager、SSH Agent 与 `insteadOf` 镜像配置兼容性远不如原生 `git`。

## 最终决策（Decision）

1. **Git 传输层选型与接口抽象（`internal/registry`）**：
   - 采用**方案 A**：在 `internal/registry` 中抽象 `GitClient` 接口，默认实现 `ExecGitClient` 受控调用本机 `git`（仅作用于 Git Tap 索引同步，严格区别于 `AGENTS.md` 禁止 `exec.Command("docker", ...)` 的容器引擎红线）。
   - `GitClient` 接口支持测试替身注入，确保单元测试可离线确定性执行。
2. **安全拉取与防 RCE 红线**：
   - **协议白名单**：远端 Tap URL 仅允许 `https://`、`ssh://` 与标准 SCP 形式 `git@host:org/repo`；拒绝 `ext::`、`fd::`、`http://`、`file://`（测试专用选项除外）以及以 `-` 开头的参数注入字符串。
   - **禁用 Hooks / 子模块 / 危险符号链接**：每次调用 `git` 时显式注入命令行覆盖参数与环境变量：
     - `GIT_TERMINAL_PROMPT=0`（避免非交互场景阻塞卡死）；
     - `-c core.hooksPath=<os.DevNull>`（彻底禁用恶意仓库 Hook 执行）；
     - `-c core.symlinks=false`（防止仓库内恶意符号链接越界）；
     - `-c protocol.allow=never -c protocol.https.allow=always -c protocol.ssh.allow=always`（在 Git 内核层再次锁死允许协议）；
     - 克隆固定使用 `--depth 1 --single-branch --no-recurse-submodules -- <url> <dest>`，更新使用 `fetch --depth 1 --no-recurse-submodules` + `reset --hard FETCH_HEAD`。
3. **本地缓存布局与 Tap 仓库结构约定**：
   - Tap 元数据持久化于 `$SKRUN_HOME/config.json` 的 `taps` 数组（记录 `name`、`url`、`branch`、`commit`、`updated_at`）；
   - 本地浅克隆缓存统一存放在 `$SKRUN_HOME/taps/<tap-name>/`（`name` 强制匹配 `^[a-z0-9][a-z0-9_-]{0,63}$` 且禁止 `__`）；
   - 扫描 Tap 仓库时，优先读取 `<cache>/skills/<skill>/`，若不存在 `skills/` 目录则回退读取 `<cache>/<skill>/`，直接复用既有 `LocalTapRegistry` 解析 `skill.yaml` 与 `SKILL.md`。
4. **`skrun install` 解析优先级与防供应链混淆**：
   - 支持本地路径、`skrun install <tap>/<skill>`、显式 `--tap <tap-name-or-dir>` 以及短名 `skrun install <skill>`；
   - **Fail-Closed 消歧**：当多个已注册 Tap 同时包含同名 Skill 且用户仅传入短名时，拒绝静默挑选首个命中项，直接报错并列出全部 `<tap>/<skill>` 候选项要求显式指定；
   - 安装成功后，在 `install.json` 的 `source` 字段记录精确溯源（如 `tap:<tap>/<skill>@<commit>`）。
5. **CLI 命令集**：
   - `skrun tap add <name> <git-url> [--branch <branch>]`
   - `skrun tap list [--json]`
   - `skrun tap update [name]`
   - `skrun tap remove <name>`
   - `skrun tap search [keyword] [--json]`

## 影响与权衡（Consequences）

- **正面影响**：补齐了 ADR-0004 规划的远端社区/团队 Skill 分发闭环，用户无需手动 `git clone` 即可像 Homebrew 一样添加、搜索、更新和安装远端 Skill；零新增 Go 依赖且天然兼容私有库与代理环境。
- **负面影响 / 已知限制**：依赖本机安装 `git`；若企业内网使用纯 `http://`（非 TLS）Git 地址当前会被默认拒绝。
- **后续演进路径**：后续如有无 `git` 环境或内网 HTTP 镜像需求，可在不改动 `TapManager` 的前提下新增实现 `GitClient` 接口的纯 Go HTTP tarball 拉取器。

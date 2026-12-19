# ADR-0003: 零拷贝大文件数据面与默认最小权限沙箱安全模型

- **状态**：Accepted
- **日期**：2026-12-19
- **关联模块**：`internal/runtime`、`internal/secret`、`internal/audit`、`internal/spec`

## 背景与问题（Context）

1. **大文件传输瓶颈**：音视频、PDF、代码仓库等动辄数百 MB 甚至数 GB，若通过 MCP / JSON-RPC Base64 传输会导致内存溢出（OOM）与 LLM 上下文爆炸。
2. **第三方 Skill 安全风险**：社区 Skill 可能包含恶意代码或被 Prompt Injection 诱导，若裸跑在宿主机上会直接威胁 `~/.ssh`、`.env` 密钥及本地文件安全。

## 备选方案（Options Considered）

### 方案 A：通过 MCP 消息体 Base64 传递文件 + 默认开放容器网络与全盘挂载
- 优点：无需处理路径映射与权限模型。
- 缺点：大文件直接崩溃；安全边界形同虚设，完全违背「开源安全」核心价值。

### 方案 B：控制面传引用 + 本地零拷贝 Bind Mount + 默认最小权限沙箱 + 密钥托管与审计
- 优点：GB 级文件零拷贝处理；从网络、文件系统、Linux Capabilities、凭证与审计 5 个维度建立纵深防御。
- 缺点：需要在 Go 侧实现严格的路径穿越校验，且安装前增加一次权限确认交互。

## 最终决策（Decision）

1. **控制面与数据面彻底分离**：
   - 在 `skill.yaml` 中显式支持 `type: file` 参数；控制面 JSON 仅传相对路径引用。
   - **本地模式（MVP）**：通过 Docker `Bind Mount` 将用户授权的工作区直接映射为容器内 `/workspace`（按需 `:ro` 或 `:rw`）；跨目录单文件仅做单文件只读挂载。
   - **路径安全防线**：所有文件入参必须经过 `runtime.ResolveWorkspacePath` 校验（禁止绝对路径、拦截 `../` 路径穿越及软链接逃逸）。
   - **远端扩展预留**：未来接入 `RemoteBackend` 时采用 Claim Check 模式（预签名直传 S3/MinIO + `artifact_id` 引用），对 Skill 声明透明。
2. **默认最小权限沙箱（Secure by Default）**：
   - **网络**：默认 `NetworkMode: "none"`；仅当 `skill.yaml` 显式声明且经用户安装确认后放行（进阶通过 Go 轻量 HTTP 代理实现域名白名单）。
   - **容器加固**：默认 `CapDrop: ["ALL"]`、`ReadonlyRootfs: true`、非 root 用户运行，并限制 Memory / CPU / PIDs。
   - **命令防注入**：命令模板按 `argv` 数组渲染，严禁拼接 `sh -c`。
3. **密钥隔离与全链路审计**：
   - **Secret Broker**：密钥加密存储在本地，按 Skill 授权清单最小化注入环境变量，跨 Skill 完全隔离。
   - **审计日志**：采用纯 Go SQLite（`modernc.org/sqlite`，免 CGO）记录每次调用的时间、来源、Skill、方法、脱敏参数、状态与耗时。

## 影响与权衡（Consequences）

- **正面影响**：性能与安全兼得，直接构建面向 AI Agent 供应链的纵深防御体系。
- **负面影响 / 已知限制**：需要确保审计日志对敏感参数做脱敏，绝不落盘明文 Secret。

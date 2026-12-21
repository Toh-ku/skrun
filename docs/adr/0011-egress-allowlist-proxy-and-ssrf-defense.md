# ADR-0011: 域名白名单出站代理（`network: allowlist`）与容器防绕过/防 SSRF 网络模型

- **状态**：Accepted
- **日期**：2026-12-21
- **关联模块**：`internal/runtime`、`internal/audit`
- **关联决策**：细化 [ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md) 第 2 条「网络默认最小权限与域名白名单」

## 背景与问题（Context）

在 v0.1.0 ~ v0.2.0 中，为了贯彻「安全优先、绝不静默降级」，[internal/runtime/sandbox.go](../../internal/runtime/sandbox.go) 对 `permissions.network: allowlist` 采取了 Fail-Closed 直接拒绝策略。但现实中大量高价值 Skill（如 GitHub、企业 IM、文档检索、外部 API 工具）必须访问有限的外部域名；如果只能二选一（`none` 或 `full`），一旦开启 `full`，容器内被 Prompt Injection 诱导或夹带恶意代码的脚本就可以把工作区文件或密钥外传到任意攻击者服务器，甚至扫描宿主机内网服务（SSRF）。

因此，v0.3.0 需要落地真正可信的 `network: allowlist` 能力，核心难点在于同时解决三个安全问题：
1. **防代理绕过**：不能只塞一个 `HTTP_PROXY` 环境变量却让容器仍能直连公网；
2. **防 SSRF 与 DNS Rebinding**：白名单域名若解析到 `127.0.0.1`、局域网私网段或 `169.254.169.254`，必须被强拦截；
3. **跨 Skill 策略隔离与可审计**：不同 Skill 的 `allowed_domains` 彼此独立，且拦截事件必须可观测。

## 备选方案（Options Considered）

### 方案 A：容器使用 `NetworkMode: default` + 仅注入 `HTTP_PROXY`/`HTTPS_PROXY` 环境变量
- 优点：实现简单，不涉及 Docker 网络配置。
- 缺点：**极易绕过**——容器内任意脚本只需忽略代理环境变量或直接 `curl --noproxy '*'` 即可直连公网，白名单形同虚设，违背最小权限安全承诺。

### 方案 B：容器内注入 iptables/eBPF 规则限制出站 IP
- 优点：工作在 L3/L4 层。
- 缺点：要求容器具备 `NET_ADMIN` 能力（违背 `CapDrop: ["ALL"]` 安全红线）；难以处理 CDN 域名动态 IP 变化，且在 Docker Desktop（Windows / macOS VM）中维护复杂度极高。

### 方案 C：Go 内置 HTTP/HTTPS `CONNECT` 白名单代理 + 隔离容器网络（防直连绕过）+ 解析后 IP 级 SSRF 防护
- 优点：纯 Go 实现、零外部依赖，无需放宽容器 `CapDrop: ["ALL"]`；容器无直连公网路由，所有外联强制经由 `skrun` 代理并按域名白名单与目标 IP 双重校验；拦截事件天然可写入本地 SQLite 审计日志。
- 缺点：仅覆盖标准 HTTP/HTTPS（及基于 `CONNECT` 的 TCP 代理协议），不支持原始 UDP 或不走代理协议的自定义二进制直连（符合绝大多数 API/Web Skill 场景）。

## 最终决策（Decision）

1. **Go 内置轻量出站代理（`internal/runtime/egress`）**：
   - 仅在有 `network: allowlist` Skill 运行时按需启动，支持标准 HTTP 代理转发与 HTTPS `CONNECT` 隧道（仅做 SNI/Host 级透传，不做 TLS MITM 解密，避免向容器注入自签 CA 证书带来额外风险）。
   - 为每个 `allowlist` Skill 会话签发独立随机一次性的 `Proxy-Authorization` 凭据（`Basic` 随机 token），在代理入口严格按凭据映射到该 Skill 专属的 `allowed_domains` 策略，防止不同 Skill 混用代理规则。
2. **容器防绕过网络拓扑**：
   - `allowlist` 模式容器**绝不**直接接入可直连公网的默认桥接网络：
     - 由 `DockerBackend` 按需创建/复用带 `managed-by=skrun` 标签的隔离网络（`Internal: true`，彻底禁止容器直接路由到公网），仅打通容器到 `skrun` 代理端点的受控通道（通过受控网桥网关或专用轻量转发入口，确保容器除代理端口外无法访问宿主机其他端口及公网）；
     - 容器注入 `HTTP_PROXY`、`HTTPS_PROXY`、`http_proxy`、`https_proxy`（带会话级随机凭据）与 `NO_PROXY=localhost,127.0.0.1`。
   - 延续 **Fail-Closed 红线**：若代理初始化或隔离网络创建失败，直接报错中止，**绝不降级**为 `NetworkMode: default`。
3. **严格域名匹配与连接前 IP 级 SSRF 防护**：
   - **域名匹配**：统一小写并去除末尾点号后校验——精确域名（`api.github.com`）仅匹配自身；通配符（`*.githubusercontent.com`）仅匹配至少一级子域名（不匹配裸域本身，且禁止 `*` 全通配）；仅允许 `443` / `80` 端口（或显式配置的合法端口）。
   - **防 DNS Rebinding / SSRF**：代理在 `net.Dialer.Control` / 自定义 `DialContext` 阶段先解析目标域名，并对**最终即将建立 TCP 连接的每一个 IP** 强制拦截以下网段：
     - 回环地址（`127.0.0.0/8`、`::1/128`）
     - 私有内网（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`fc00::/7`）
     - 链路本地与云元数据（`169.254.0.0/16`、`fe80::/10`）
     - CGNAT / 未指定 / 组播地址（`100.64.0.0/10`、`0.0.0.0/8`、`::/128`、`224.0.0.0/4`、`ff00::/8`）
   - 校验通过后直接连接已校验的字面量 IP，杜绝 TOCTOU DNS Rebinding 绕过。
4. **审计联动与优雅回收**：
   - 所有被代理拒绝的外联尝试（非白名单域名、非法端口、命中 SSRF 私有 IP）返回 HTTP `403 Forbidden`，并通过回调异步/非阻塞写入 `audit.Logger`（`skill_name`、`tool_name="egress_proxy"`、`status="blocked"`、记录被拦截目标域名，绝不记录代理凭据或请求敏感头）。
   - `DockerBackend.Close()` 时关闭代理监听器并清理不再使用的受管资源。

## 影响与权衡（Consequences）

- **正面影响**：真正填补了「完全断网」与「完全联网」之间的关键安全空白，在保持 `CapDrop: ["ALL"]` 的前提下同时防住数据外传、代理绕过与内网 SSRF。
- **负面影响 / 已知限制**：
  - 不读取 `HTTP_PROXY`/`HTTPS_PROXY` 环境变量的冷门底层二进制在 `allowlist` 模式下会因无直连路由而失败（这是预期的 Fail-Closed 行为）；
  - Docker Desktop（Windows / macOS）中隔离网络到宿主机代理端口的可达性需要在实现阶段通过跨平台集成测试重点验证（必要时借助受控 sidecar/socket 桥接保证跨 OS 一致性）。
- **后续演进路径**：后续可按需支持 `skill.yaml` 声明允许端口、出站速率限制及在 `skrun ui` 中实时展示被拦截的域名列表。

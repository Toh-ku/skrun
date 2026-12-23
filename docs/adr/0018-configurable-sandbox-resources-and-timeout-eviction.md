# ADR-0018: 可配置沙箱资源上限与温池执行超时自动驱逐机制

- **状态**：Accepted
- **日期**：2026-12-23
- **关联模块**：`internal/spec`、`internal/runtime`
- **关联决策**：修订并加固 [ADR-0001](./0001-oci-container-runtime-and-pluggable-backend.md)、[ADR-0003](./0003-zero-copy-data-plane-and-sandbox-security.md)

## 背景与问题（Context）

现有沙箱配置（`internal/runtime/sandbox.go`）与温池执行实现（`internal/runtime/docker.go`）针对轻量 CLI 工具（如 `yq`、`gitleaks`）设计，在承载浏览器渲染、音视频编码等重型容器化 Skill（例如基于 Chromium + FFmpeg 的 `huashu-motion`）时存在三个硬伤：

1. **硬编码 `/tmp` 仅 `64m`**：`DefaultTmpfsSpec = "rw,noexec,nosuid,size=64m"` 会导致在 `/tmp` 写入渲染中间视频或浏览器 Profile 的工具直接报 `ENOSPC` 崩溃。
2. **硬编码 `PidsLimit = 256` 与默认 64MB `/dev/shm`**：Chromium 等多进程/多线程运行时在容器内默认 `/dev/shm` 过小或并发子进程略高时极易发生标签页崩溃或 `pthread_create` 失败。
3. **执行超时未清理容器内进程**：`execInContainer` 在 `ctx` 超时时仅关闭了 `hijacked` 流连接，并未终止容器内仍在运行的 `docker exec` 子进程；温池容器继续存活时，僵尸 Chromium/FFmpeg 会持续占用 CPU、内存与 PID 配额，导致后续调用全部雪崩失败。

## 备选方案（Options Considered）

### 方案 A：保持运行时硬编码，要求每个 Skill 在 Dockerfile 中自行绕过
- 优点：`skrun` 运行时无需改动。
- 缺点：无法解决 `/dev/shm` 与 `PidsLimit` 限制；且僵尸进程残留属于 `skrun` 温池自身缺陷，镜像侧无法彻底根治。

### 方案 B：直接放开全部 Docker `HostConfig` 任意透传
- 优点：灵活性最高。
- 缺点：破坏最小权限安全模型，恶意 `skill.yaml` 可能耗尽宿主机内存或绕过安全隔离。

### 方案 C（采纳）：在 `permissions` 中开放带硬安全上限的资源配置 + 超时强制驱逐温池容器
- 优点：默认保持原有保守最小权限，仅对显式声明并经用户安装确认的重型 Skill 按需扩容；超时直接销毁受污染容器，彻底消除僵尸进程隐患。
- 缺点：超时后的下一次调用需重新冷启动温池容器（可接受，属于异常恢复路径）。

## 最终决策（Decision）

1. **扩展 `permissions` 资源配置字段与硬安全上限（`internal/spec`）**：
   - 在 `skill.yaml` 的 `permissions` 中保留既有 `memory_mb`、`cpus`，并新增 4 个可选字段（省略时全部采用原有保守默认值）：
     | 字段 | 默认值 | 静态校验硬上限 | 作用 |
     | :--- | :--- | :--- | :--- |
     | `memory_mb` | `512` | `16384`（16 GB） | 容器内存上限（保持 `MemorySwap == Memory`） |
     | `cpus` | `1.0` | `16.0` | 容器 CPU 配额 |
     | `tmpfs_mb` | `64` | `4096`（4 GB） | `/tmp` tmpfs 大小（保持 `rw,noexec,nosuid`） |
     | `shm_mb` | `64` | `2048`（2 GB） | `/dev/shm` 共享内存大小（对应 `HostConfig.ShmSize`） |
     | `pids_limit` | `256` | `2048` | 容器进程/线程数上限 |
     | `timeout_sec` | `300` | `3600`（60 分钟） | 单次 `Exec` 默认执行超时上限（CLI `--timeout` 可进一步收紧） |
   - 安装审查展示：`skrun install` 权限确认摘要须明确展示所有非默认资源配额，便于用户评估重型 Skill 的资源消耗；同时将新增资源字段纳入 `computeSandboxFingerprint`，确保变更配置时自动重建温池容器。
2. **温池执行超时自动驱逐（`internal/runtime`）**：
   - 当 `DockerBackend.Exec` 因 `ctx.Err() != nil`（超时或调用方主动取消）中断返回时，**立即标记该温池条目失效并驱逐**，在释放引用后调用 `stopAndRemoveContainer` 强制终止并删除该容器；
   - 确保异常中断绝不遗留僵尸子进程污染同一 Skill 的后续温池复用。
3. **不可放宽的安全底线**：
   - 无论资源配额如何配置，`CapDrop: ["ALL"]`、`Privileged: false`、`SecurityOpt: ["no-new-privileges:true"]`、`ReadonlyRootfs: true`、`noexec,nosuid` tmpfs 与 `managed-by=skrun` 标签均保持强制开启，不允许 `skill.yaml` 关闭。

## 影响与权衡（Consequences）

- **正面影响**：使 `skrun` 具备稳定承载 Chromium、FFmpeg、重型编译/分析工具的工程能力；彻底根治温池超时后的僵尸进程残留问题，同时保持默认最小权限与用户审查可见性。
- **负面影响 / 已知限制**：发生超时的调用会触发下一次调用的温池重建开销；若重型 Skill 需要本机浏览器访问容器内 Web 端口（如交互式编辑器），仍需等待未来单独评估受控端口转发方案。
- **后续演进路径**：结合 [ADR-0016](./0016-entrypoint-allowlist-and-unified-exec-model.md) 与 [ADR-0017](./0017-full-skill-docs-sync-and-managed-manifest.md) 完成 `skrun` 核心改造后，以 `huashu-motion` 作为首个重型 Skill 进行端到端压测与验收。

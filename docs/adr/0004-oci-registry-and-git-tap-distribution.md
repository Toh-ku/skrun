# ADR-0004: 复用 OCI 镜像仓库与 GitHub Tap 索引的零成本分发体系

- **状态**：Accepted
- **日期**：2026-12-19
- **关联模块**：`internal/registry`、`.github/workflows`

## 背景与问题（Context）

作为一个由个人发起并面向开源社区协作的项目，`skrun` 不适合在初期自建并运维昂贵的镜像存储服务器和中心化后端，同时需要尽可能降低社区开发者上架 Skill 的门槛并保障镜像供应链可信。

## 备选方案（Options Considered）

### 方案 A：自建中心化 Skill 市场后端与私有对象存储
- 优点：控制力最强。
- 缺点：服务器与带宽成本高、单点故障风险、社区协作门槛高。

### 方案 B：复用 GHCR / Docker Hub + GitHub Tap 索引库 + Actions 可信构建
- 优点：零服务器运维成本；复用全球 CDN 与 OCI 分层缓存；社区开发者提 PR 即可上架新 Skill，天然契合开源协作。
- 缺点：强依赖 GitHub / Docker Hub 网络可达性（可通过配置镜像源缓解）。

## 最终决策（Decision）

1. **镜像存储**：直接复用标准 OCI Registry（GHCR / Docker Hub / 企业内网 Harbor），并支持在 `skill.yaml` 中锁定镜像 `sha256` Digest 防止供应链篡改。
2. **索引分发**：采用类 Homebrew Tap 的轻量 Git 仓库模式维护 Skill 清单（每个 Skill 目录包含 `skill.yaml`、`SKILL.md` 及可选 `Dockerfile`）。
3. **开发者上架支持三级路径**：
   - 零打包：直接在 `skill.yaml` 引用现有官方镜像；
   - 本地构建：编写精简 `Dockerfile` 并通过 `docker buildx` 构建 `linux/amd64` + `linux/arm64` 双架构镜像；
   - CI 自动构建：向索引库提 PR，由 GitHub Actions 自动执行双架构构建、Trivy 漏洞扫描与推送。

## 影响与权衡（Consequences）

- **正面影响**：零运维成本起步，且能通过 PR 机制快速吸引社区贡献者共建 Skill 生态。
- **负面影响 / 已知限制**：国内网络拉取 GHCR/Docker Hub 偶尔波动，后续需在配置中支持自定义 Registry Mirror。

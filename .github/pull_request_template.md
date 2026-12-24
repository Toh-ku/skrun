## 改动概述

<!-- 请简述本次 PR 的背景、解决的问题以及核心实现方案 -->

## 关联 Issue / ADR

<!-- 如有关联 Issue，请使用 Closes #123 或 Refs #123；若涉及架构决策，请附上对应 ADR 链接 -->

- Issue: #
- ADR: 无 / `docs/adr/XXXX-...`

## 变更类型

- [ ] `feat`: 新功能
- [ ] `fix`: Bug 修复
- [ ] `docs`: 文档或 ADR 更新
- [ ] `refactor`: 代码重构（不改变外部行为）
- [ ] `test`: 补充或调整测试
- [ ] `chore` / `ci`: 构建、依赖或 CI 配置调整
- [ ] `breaking`: 破坏性变更（`skill.yaml` 契约、CLI 行为或协议不兼容）

## 影响模块

<!-- 勾选本次改动涉及的主要目录 -->

- [ ] `cmd/skrun`
- [ ] `internal/spec`
- [ ] `internal/runtime`（含 `egress`）
- [ ] `internal/gateway`
- [ ] `internal/registry`
- [ ] `internal/secret`
- [ ] `internal/audit`
- [ ] `internal/tui`
- [ ] `examples/`
- [ ] `docs/` / `.github/`

## 测试与验证

<!-- 请说明如何验证本次改动（例如新增/覆盖的测试场景、Docker 联调命令、TUI/客户端验证等） -->

- 本地已执行：
  - [ ] `go vet ./...`
  - [ ] `go test -race ./...`
  - [ ] `go build ./...`
- 手工 / 集成验证说明（可选）：

## 工程与安全自查清单

提交前请对照 `AGENTS.md` 与 `CONTRIBUTING.md` 确认以下事项：

- [ ] PR 职责单一，提交信息遵循 Conventional Commits 规范，并附带必要的单元测试
- [ ] 遵守单二进制与零 CGO 优先原则（未引入必须依赖 CGO 的第三方库），宿主机与容器内 POSIX 路径处理符合跨平台规范
- [ ] 遵守安全红线：
  - 未绕过 `ResolveWorkspacePath` 路径安全校验，未向客户端目录同步符号链接或可执行文件
  - 未将裸 Shell 声明为 `entrypoints` 或将用户输入拼接至 `sh -c` 执行（按原始 `argv` 数组传参）
  - 未在错误日志或审计日志中输出任何 Secret 明文
  - 容器操作统一通过 Docker Go SDK（未拼接 `exec.Command("docker", ...)`），非 TTY 流使用 `stdcopy.StdCopy` 解包，容器均带 `managed-by=skrun` 标签
- [ ] 若涉及核心接口、`skill.yaml` 契约、安全模型调整或关键第三方依赖引入，已在 `docs/adr/` 新增 ADR 并更新 `docs/adr/README.md`
- [ ] 若涉及用户可见的命令、权限或行为变更，已同步更新 `README.md` / `docs/developer-guide.md`

## 补充说明 / 截图（可选）

<!-- 如 TUI 变更截图、兼容性说明或希望 Reviewer 重点关注的部分 -->

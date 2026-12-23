# Contributing to skrun

感谢你对 `skrun` 的关注与贡献！无论是修复 Bug、完善核心引擎，还是封装一个新的容器化 Skill，我们都非常欢迎。

开始前请先阅读：
- 开发者文档：[`docs/developer-guide.md`](./docs/developer-guide.md)（模块边界、与 `skrun-skills` 联调指南、扩展说明）
- 工程规范与安全红线：[`AGENTS.md`](./AGENTS.md)
- 架构决策记录：[`docs/adr/README.md`](./docs/adr/README.md)

## 开发工作流

1. **先建 Issue / 认领 Issue**：在动手前先确认对应 Issue，重大架构改动需先在 `docs/adr/` 提交 ADR 提案。
2. **Fork 并切分支**：从 `main` 切出语义化分支，例如 `feat/docker-warm-pool`、`fix/path-traversal`、`skill/add-semgrep`。
3. **保持提交原子化**：遵循 Conventional Commits（如 `feat(runtime): add container warm pool`）。
4. **本地验证**：提交 PR 前确保通过：
   ```bash
   go vet ./...
   go test -race ./...
   go build ./...
   ```
5. **提交 Pull Request**：清晰描述改动动机、测试方法及关联 Issue。

## 适合新手的贡献方向（Good First Issues）

- 在 `examples/` 中贡献新的容器化 Skill（`skill.yaml` + `SKILL.md` + 可选 `Dockerfile`）；
- 为 `internal/spec` 和 `internal/runtime` 补充边界条件与安全测试用例；
- 完善不同 AI 客户端（Claude Code / Cursor / Codex / Gemini CLI）的路径同步适配器。

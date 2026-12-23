# ADR-0017: 完整 `agentskills.io` 纯文档资产目录同步与清单化托管清理

- **状态**：Accepted
- **日期**：2026-12-23
- **关联模块**：`internal/registry`
- **关联决策**：修订并细化 [ADR-0005](./0005-agents-skills-sync-target-and-ownership.md)

## 背景与问题（Context）

[ADR-0005](./0005-agents-skills-sync-target-and-ownership.md) 确立了将 `SKILL.md` 默认同步至 `~/.agents/skills/<skill-name>/SKILL.md` 并以 `.skrun-managed` 标记所有权的机制。但在实际迁移 `agentskills.io` 生态中的复杂 Skill（如 `huashu-motion`）时，仅同步单个 `SKILL.md` 存在明显缺口：

- 许多高质量 Skill 采用「精简入口 `SKILL.md` + 渐进式查阅 `references/*.md`（方法论、语法库、示范谱等）与静态 `assets/`」的目录结构；
- 当前 `LoadPackageFromDir` 与 `DirClientSyncer.SyncSkill` 只读取和同步单个 `SKILL.md`，导致 Agent 按照 `SKILL.md` 指引读取 `references/director.md` 时找不到文件，核心工作流知识大量丢失。

## 备选方案（Options Considered）

### 方案 A：保持仅同步 `SKILL.md`，要求作者将所有参考文档合并进单文件或暴露额外读取工具
- 优点：`internal/registry` 无需改动。
- 缺点：几十 KB 到上百 KB 的参考文档塞进单个 `SKILL.md` 会破坏渐进式披露、撑爆上下文；改用专用读取工具则会迫使重写上游 `SKILL.md` 全部相对链接。

### 方案 B：整包无差别拷贝 Skill 目录（包含脚本、配置等）
- 优点：实现简单。
- 缺点：会把 `skill.yaml`、`Dockerfile` 或未知可执行脚本同步到宿主机 `~/.agents/skills/`，引入安全风险与升级残留问题。

### 方案 C（采纳）：受控白名单目录的纯静态文档同步 + `.skrun-managed` 文件清单化托管
- 优点：完整保留 `SKILL.md` + `references/` + `assets/` 知识库并支持渐进式披露；严格限制为纯静态非可执行文件，不污染宿主机；升级增量替换与卸载清理均精确可控。
- 缺点：需要升级 `SkillPackage` 数据结构与 `.skrun-managed` 元数据格式（需兼容旧版单文件标记）。

## 最终决策（Decision）

1. **受控同步范围**：
   - `skrun install` 默认将 Skill 包中的 `SKILL.md`（必填）以及可选目录 `references/`、`assets/` 同步至 `~/.agents/skills/<skill-name>/`（保持原相对目录结构）；
   - `skill.yaml`、`Dockerfile`、`bin/`、`scripts/` 等运行时/构建文件**绝不同步**至客户端目录（仍仅保存在 `$SKRUN_HOME/skills/<skill-name>/` 作为本地事实源）。
2. **同步安全红线**：
   - 遍历源目录与写入目标目录时，**拒绝任何符号链接**（通过 `os.Lstat` 校验，防止越界读取或写入宿主机敏感文件）；
   - 严格校验每个相对路径不含 `..`、`\`、绝对前缀或 NUL 字节，确保始终落在 `<skillsDir>/<skill-name>/` 边界内；
   - 所有同步文件一律以只读/非执行权限 **`0o644`** 原子写入，剥离任何可执行权限位。
3. **`.skrun-managed` 升级为托管文件清单**：
   - `.skrun-managed` 扩展为结构化清单（记录 `managed-by=skrun`、`skill=<name>` 及已同步的相对文件路径列表），并向后兼容旧版无文件列表的标记（默认视为仅托管 `SKILL.md`）；
   - **所有权保护**：目标目录若已存在 `SKILL.md`（或冲突目标文件）且缺少 `.skrun-managed`，默认拒绝覆盖（除非显式 `--force`）；
   - **精确升级与卸载**：再次安装/升级时，对比旧清单自动清理已删除的过期参考文档；`skrun remove` 仅删除清单内记录的文件与由此变空的子目录，绝不误删用户额外放置的文件或外层根目录。

## 影响与权衡（Consequences）

- **正面影响**：彻底实现「工作流 0 损失」，原生兼容 `agentskills.io` 多文档渐进式 Skill 包，无需合并文档或破坏相对链接；宿主机同步目录保持零可执行脚本与精确生命周期管理。
- **负面影响 / 已知限制**：若上游 Skill 把参考文档放在非标准目录名（非 `references/`、`assets/`），迁移时需归位至标准目录。
- **后续演进路径**：后续如需在 MCP 网关中通过 `resources/read` 读取 `skill://<name>/references/<path>`，可直接复用 `SkillPackage` 已加载的受控静态文档清单。

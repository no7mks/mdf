# MDF v5 开发指令

本文件仅约束 `no7mks/mdf` 的 `v5` 开发。

1. 开工前读 [PROJECT.md](PROJECT.md)。查术语时用 [GLOSSARY.md](GLOSSARY.md)。
2. 以[总计划](https://github.com/no7mks/mdf/issues/231) §1 的八份 Final 为需求依据。
3. 只实施总计划顶部已获 Owner 授权的步骤。先核对前置决策和已有 PR。

## 本仓边界

- 直接用 `git` 和 `gh`。禁止在本仓运行 v3/v4 的 `$mdf`。
- 本仓 PR 不跑 GitHub CI。普通 PR 转 Ready 即自动合入。
- 这些做法不适用于下游项目、试验仓或候选包发布。不要将它们写入 `skills/`。
- 将产品 Skill 放在 `skills/`。
- 将本仓维护工具和自检入口放在 `scripts/`。
- 将本仓自动化测试放在 `tests/`。
- 分发 Skill 时排除 `scripts/` 和 `tests/`。
- 不改 `master`、`v4` 或仓库级设置。
- `S18` 前不推 Tag、不建 Release。`D3` 批准切换前不得抢占 GitHub `Latest`。

## Git 与 PR

- 从最新 `origin/v5` 建临时分支和独立 worktree。
- 禁止直接 Push `v5`。管理员和 Agent 也必须走 PR。
- 禁用 rebase。非同名分支禁用 ff-only merge。
- 要集成新提交时，在临时分支执行 `git merge --no-ff origin/v5`。
- 用 Conventional Commits。用中文写描述。
- 引用 Issue 只用 `Refs #...`。禁用关闭关键词和界面关联。
- 推送首个实质 Commit 后，立即用 `--draft --base v5` 建 PR。
- 不为建 PR 创建空 Commit。将后续实现和修复追加到原分支。
- 在 PR 上记录独立 Review 结论。
- 本地自检和独立 Review 都通过后，核对远端 PR Head。
- 仅当远端 Head 等于已审 `HEAD_SHA` 时才转 Ready。

## 验证

- 将完整 stdout、stderr 和退出码存入 `.logs/`。先落盘再截取。
- 失败时先读日志。保留每次结果。
- 用简单的检查核实事实。新增检查时同时验证正常流程。

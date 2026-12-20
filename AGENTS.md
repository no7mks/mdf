# AGENTS.md

本文件仅面向在本仓库中工作的 Agent。维护工作所需的项目资料见
[`PROJECT.md`](PROJECT.md)。

## Agent 行为

- 开始工作前读取 `README.md`；维护工作再读取 `PROJECT.md`，遇到领域术语时查阅
  `GLOSSARY.md`。
- 按 `PROJECT.md` 中的验证要求执行检查。
- 执行的每条命令都要留下完整日志或报告：
  - 优先读工具或系统自己写的日志与报告，不另 tee。
  - 测试读 `.test-reports/` 的 JUnit 报告。
  - 没有任何落盘产物时，才把 stdout 与 stderr tee 进
    `.test-reports/<时间戳>-<名称>.log`；落盘去掉终端控制符。
  - 用 grep、head、tail 等截断时先完整落盘再截取，并以 `pipefail` 保留原命令退出码。
  - ⚠️ 失败时先读日志与报告，不为查看输出而重跑。
- MDF 的检查应便于核实事实。设计、实现和 Review 时都应避免堆叠阻断条件。
  - 新增或修改检查时，也要验证正常流程能走通，防止因遗漏合法情形而误拦。
- 遵守当前 MDF 契约，不得引入旧版兼容、迁移、识别或运行时分支。
- 未经用户明确要求，不得删除目标仓库的 `.mdf/` 或 `docs/` 产出物。

## 本仓库开发与合入

MDF 自身开发直接使用 Git 和 GitHub，通过 PR 合入 `master`，不对本仓执行 `$mdf start` / `$mdf close-out` 的 Gitflow。

1. 可在独立 worktree 的临时分支上开发与提交。禁用 `rebase`，异名分支禁用 `ff-only` merge。
2. 为避免自动合入未经验证或审查的改动，创建或更新 PR 前须按 `PROJECT.md` 完成验证并通过 review。
3. 发起 PR 后持续跟进 checks、review 和合并冲突。在临时分支修复问题，复测、复审后更新 PR，继续跟进至自动合入。禁止手动合入。
4. 确认 GitHub 上 PR 已合入 `master` 后，在主 worktree 核对当前分支为 `master`、工作区干净且可快进。
   - 满足条件时执行 `git pull --ff-only origin master`。
   - 无法安全同步时保留现场并报告，不擅自 stash、覆盖或丢弃本地改动。
5. 核实本地 `master` 和 `origin/master` 都包含 GitHub 记录的 PR 合入 commit。

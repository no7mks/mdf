# MDF Core 的职责边界

本页说明 `skills/mdf/scripts/mdf_core/` 的 package 划分与命令组装入口。

## Package 职责

每个 package 按当前承担的职责组织，子 package 独立计数。

| package | 职责 | 关键模块 |
| --- | --- | --- |
| 根 | CLI 参数、命令组装与公共命令适配 | `cli`、`commands_misc` |
| `foundation` | 共享类型、错误、路径、文本与 YAML | `errors`、`paths`、`yamlutil` |
| `documents` | Proposal、Bug、文档搬迁及对象操作 | `proposals`、`prp_split`、`moves` |
| `inspection` | 仓库、事实、evidence、体积与结构检查 | `check --profile entry`、`audit`、`code_size` |
| `lifecycle` | 交付身份、roster、阶段、版本收口与发布 | `delivery_state`、`roster`、`closeout_stage` |
| `reconciliation` | 混合流程发布来源、历史快照、外部证据与发布接入 | `context`、`history`、`records`、`finish` |
| `execution` | module 验证配置、命令执行与测试报告 | `modules`、`module_verify`、`verify_run`、`reports` |
| `workspace` | Git、worktree、初始化、同步、hook 与仓外切换 | `gitflow`、`gitutil`、`squash`、`init_repo`、`detach` |
| `integrations` | 跨工作区联调通道 | `integrate` |
| `hub` | 同机 Worker 派发、占用、交卷与交接核验 | `routing`、`store`、`envelope`、`operations`、`join`、`maintenance`、`deadline`、`approval`、`pause` |
| `reviewing` | 审查分片、边界、回执与事实审阅 | `planning`、`local_context`、`context`、`report`、`fact_context`、`fact_report` |

## 入口与依赖

命令入口负责组合各领域能力，领域模块通过明确的 import 引用实际定义。

- 用户命令入口仍为 `skills/mdf/scripts/mdf.py`，由 `mdf_core.cli` 组装命令。
- `inspection.fast_lane` 分级并复用 `entry_upgrade` 的受信对象核验。`lifecycle.fast_lane_flow` 调度独立轻审、module 验证和升舱。
- `inspection.evidence_anchors` 负责声明与规范投影，`evidence_snapshot` 从固定 Git tree、index 或受跟踪工作区视图取值。
  `scan_context` 共享增量影响集，fact-audit 与 fast-lane 复用相同的指纹。
- `lifecycle.release_commits` 对账版本区间；历史补账共用其完备互斥覆盖检查。
- `lifecycle.adhoc_context` 统一真实 source、材料目录与固定范围；`adhoc_finish` 管理本地合并及有限恢复。
  无账本使用 Change，已有账本仍核原阶段。
- `squash_execute.py` 执行分析后的分段计划；`workspace.squash` 提供共享边界检查与 PR 动作前门禁。
- `workspace.sync_pull` 管理 sync 的 PR 计划与持久化恢复；复用 Forge 和 PR merge 核验，同名 ff 后返回同步预览。
  契约见 [Squash](../../../skills/mdf/references/squash.md)。
- 共享类型与解析工具位于 `foundation`；跨 package 调用使用完整模块路径。
- 已迁移模块不在根目录保留 facade 或 re-export；测试的 import 与 monkeypatch 指向实际定义。
- 模板读取从 Skill 根的 `assets/templates/` 定位；不依赖调用方 cwd。
- package 大小按 [仓库契约](../../../skills/mdf/references/repository-contract.md) 检查。
  - 实现与测试分别计数，默认每类最多 50；超限默认拆至各结果每类最多 35。
  - module `size_limits` 可 override 源代码及 package 的上限与比例，所有适用配置共同生效。
  - 子 package 独立计数，module ignore 命中的源文件排除。

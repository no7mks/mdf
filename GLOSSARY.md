# MDF v5 术语

来源编号对应[总计划](https://github.com/no7mks/mdf/issues/231) §1 的 Final。

| Term | 定义 | 来源 |
| --- | --- | --- |
| `$mdf` | 用户调用 MDF 的统一 Skill 入口。 | Epic「目标与 Non-goals」 |
| Intent | Agent 按任务选择并加载的操作说明。 | Epic「目标与 Non-goals」 |
| Reference | Intent 按需引用的操作资料。 | Epic「目标与 Non-goals」 |
| Guideline | MDF 为不同项目提供的通用要求。 | RFC-01 §2 |
| Owner | 对正式 Design 和重大分歧有决定权的项目负责人。 | RFC-02 §2 |
| Module | 项目按路径划分的工程单元。 | RFC-01 §2 |
| Capability placeholder | 项目对尚未建立的能力所作的显式占位声明。 | RFC-01 §2 |
| RFC | 团队在 Issue 中澄清、评审和确认常规需求的过程。 | RFC-02 §2 |
| FINAL | 经有权人员确认后在 Issue Comment 中发布的完整需求定稿。 | RFC-02 §2 |
| Implementation authorization | 有权授权的人对具体实施范围作出的独立开工许可。 | RFC-02 §2 |
| Design | 描述实现方案、风险和验证方式的设计材料。 | RFC-02 §3–4 |
| Delivery Context | 每个普通 PR 用一条持续更新的 Comment 记录的交付上下文。 | RFC-03 §2 |
| `--yolo` | 允许 Agent 在满足条件后转 Ready 并跟进至清理的自动推进选项。 | RFC-03 §1 |
| `merge_managed_externally` | 指定由外部还是 MDF 管理合入的项目设置。 | RFC-06 §1 |
| CR | 未参与编写的 Reviewer 对代码改动及其影响所作的独立审查。 | RFC-04 §1 |
| Fact | 关于当前行为、接口、约束、运行或维护方式的可核实事实。 | RFC-04 §5 |
| IG | 依据指定 Base 和固定 Candidate 独立核查交付内容的外部系统。 | RFC-04 §4 |
| Capture | 保全验证全程 stdout、stderr 和实际退出结果的操作。 | RFC-05 §5 |
| Git Scope | 由 Git 对象或工作区状态确定的变更范围。 | RFC-06 §3 |
| `H` / `T` | `H` 指已核实的最终 PR Head，`T` 指目标仓和目标分支的最新远端 tip。 | RFC-06 §2 |
| `R` | 发布 Tag 应指向的最终候选 Commit。 | RFC-07 §3、§6 |
| Consolidate | 按本次净变化归集 CHANGELOG 和离线 HTML 发布材料的过程。 | RFC-07 §5 |
| `support` | 承接指定历史版本系列 Hotfix 的维护线。 | RFC-07 §4 |
| `--quick` | 需 Owner 当次授权的轻量 Hotfix 选项。 | RFC-07 §1、§4 |

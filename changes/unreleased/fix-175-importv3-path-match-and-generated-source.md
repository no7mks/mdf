---
category: Fixed
issues:
  - "#175"
summary: "迁移时按 v3 字段语义分别报告路径匹配变化，复用候选索引披露不可达 generated.source，补报 logo 与 closeout.trivial_paths 并精简 SKILL.md"
---

- `mdf init --from-v3` 按真实 v3 字段语义分别对照 `contracts`（单段 `*` 复用 `factindex.MatchSegmentGlob`，不再截断为父目录）、`sourceset` 与 `extra_inputs`（`*` 跨目录匹配），通过现有 `adaptation_diffs` 与 `unmapped_items` 披露扩大/遗漏/归属变化、未来新增文件不会自动匹配说明及最小修正。
- 复用预检阶段唯一候选 `factindex` 核验 `generated.source` 写入 `tracks:` 后是否确实能触发对应事实页 `fa` 审查；不可达时说明原因并给出纳入 `contracts:` 或模块的选项，不自动扩大 `contracts`。
- 复用 `check_findings`、`warnings`（`[blocking]`/`[preexisting]`）、`unmapped_items`、`adaptation_diffs` 与 `followup_args`/`followup_command` 区分新增阻断、存量问题与未等价配置，给出源路径修正提示和可重试命令；补报旧 `manifest.logo` 与 `manifest.closeout.trivial_paths`。
- 删除 `skills/mdf/SKILL.md` SLOT 3.3 中重复的内部索引算法说明，收紧总纲迁移排障指引至 CLI 确定性输出，净减少文档字节数。

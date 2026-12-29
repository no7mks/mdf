---
category: Changed
---

- 减少 `fa`、`fu`、`check` 与 `pr --dry-run` 在单次命令内的重复索引扫描和串行等待：
  - 在配置不变且仅发生原地常规文件修改时，双视图事实分析复用同一份树分类索引；仅在没有 Markdown 文件变更时复用解析边，存在 Markdown 变更时保持基线与候选视图独立解析。
  - `fa --quick`、`fa --record-clean` 和 `fu` 可复用同次检查的树分类及已解析文档。最终 HEAD 检查只复用树分类，保留跨模块和根导航入链检查。
  - 分支 `check` 并发预取基线 Markdown，预取错误保持优先返回。未受管 ADR 的修改不会单独触发预取，受管 ADR 与 `changes/**` 的检查保持不变。

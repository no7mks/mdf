---
category: Changed
---

- 减少 `fa`、`fu`、`check` 与 `pr --dry-run` 在单次命令内的重复索引扫描和串行等待：
  - 在配置不变且仅发生原地常规文件修改时，双视图事实分析复用同一份树分类索引；仅在没有 Markdown 文件变更时复用解析边，存在 Markdown 变更时保持基线与候选视图独立解析。
  - 在 `fa --quick`、`fa --record-clean`、`fu` 与缓存命中后的最终 HEAD `check` 之间仅复用单次命令内的树分类索引（`check` 分支模式保留未解析文档的跨模块与根导航入链扫描）。
  - `check` 分支模式并发预取基线 Markdown 内容并在返回前汇合预取结果与错误（预取失败仍优先返回），并跳过未受管 `docs/context/adr/**` 的多余预取，保留 `changes/**` 及受管 ADR 的检查行为。

---
category: Fixed
issues:
  - "#178"
---

- 重跑 `mdf init --from-v3 --apply` 统一识别完整四键来源段（允许注释外空白或行内编辑，避免重复建单），复用已有工作项时保留远端人工标题、正文与状态，仅在受管来源段内消除已确认或已满足的缺口，且不回补人工解除的依赖。
- 区分远端已写入请求（`dependencies_written`）与写后回读确认（`dependencies_added`）；仅在本地文件、私有 Jot 与远端均无实际写入时返回 `noop`，回滚时通过 `local_rolled_back` 与错误信息明确区分本地已回滚与 Step 3 持久化项。
- 解析 `depends_on` 与 `milestone` 分组成员（`archive/` `released` 计为已满足，分组内排除 `rejected`/`replaced` 而保留直接引用限制）；GitHub/GitLab 保留跨仓 blocker 标识并隔离单项读取不全与非零退出 GraphQL 错误，飞书缺写能力按单诚实降级；`tree`/`start`/`fix` 仅采信完整来源段内的 `unverified_deps` 与同仓原生 `BlockedBy`。

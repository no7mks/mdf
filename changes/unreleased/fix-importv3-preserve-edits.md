---
category: Fixed
issues:
  - "#178"
---

- 重跑 `mdf init --from-v3 --apply` 统一识别完整四键来源段（允许注释外空白或行内编辑，避免重复建单），复用已有工作项时保留远端人工标题、正文与状态，仅基于写前最新读回的正文修补受管来源段，消除已确认（含同次导入最终完整回读才确认的项）、已关闭或已归档 `released` 对应缺口；按逐目标已接受事实将未确认/写后截断项转为 `:unconfirmed` 而不盲目重发（无可靠确认事实时保持按项 `unknown`，可显式删除来源段对应缺口解除）。
- 区分远端已写入请求（`dependencies_written`）与写后回读确认（`dependencies_added`）；仅在本地文件、私有 Jot 与远端均无实际写入时返回 `noop`，本地回滚时错误信息明确区分本地已回滚与 Step 3 持久化项（`local_rolled_back` 为进程内 Go 返回字段，CLI 错误路径保持 `stdout` 为空）。
- 解析 `depends_on` 与 `milestone` 分组成员（`archive/` `released` 计为已满足，分组内排除 `rejected`/`replaced` 而保留直接引用限制）；GitHub/GitLab 保留跨仓 blocker 标识（外仓开放项仍阻塞，仅同仓项可抵消本仓来源缺口），隔离建单/依赖回读单项不全与非零退出 GraphQL 错误，飞书缺写能力按单诚实降级；`tree`/`start`/`fix` 仅采信完整来源段内的 `unverified_deps` 与原生 `BlockedBy`。

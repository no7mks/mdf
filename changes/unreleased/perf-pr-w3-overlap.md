---
category: Changed
---

- 减少 `mdf pr` 在最终检查阶段的串行等待：对非 `release/*` 且 `Base != HEAD` 的分支，将只读本地落点检查与不触发额外 Git 调用的 Candidate H 预检并发执行。
  - Candidate H 侧的任何 Git 读取（含 `cat-file` 文档读取）均等待本次本地落点检查返回；若命中 `already_merged` 短路（祖先可达或 PR 压缩/变基合入），直接中止而不发起额外的 Git 文档读取。
  - 保留原有错误优先级、取消与子任务回收、Git 调用次数及原有授权边界；`--dry-run` 与未进入远端 `fetch` 的本地预检拒绝路径保持全树零副作用（既有正式模式远端 `fetch` 行为不变）。

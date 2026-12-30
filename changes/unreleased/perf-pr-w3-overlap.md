---
category: Changed
---

- 减少 `mdf pr` 在最终检查阶段的串行等待：对非 `release/*` 且 `Base != HEAD` 的分支，将只读本地落点检查与不触发文档 I/O 的 Candidate H 计算重叠执行。
  - Candidate H 复用同一个 `BlobLoader`（含 `--sudo` 复评），并在首次文档读取（含空 `missing` 集合、直接读盘与 Git `cat-file`）前等待本次本地落点检查返回；命中 `already_merged` 短路时直接中止，不读取文档也不发起额外 Git 调用。
  - 保留原有错误优先级、取消与子任务回收、Git 调用次数及原有授权边界；`--dry-run` 与未获写授权的本地预检拒绝路径保持全树零副作用（既有 `--sudo` 跳过记录与正式远端 `fetch` 行为不变）。

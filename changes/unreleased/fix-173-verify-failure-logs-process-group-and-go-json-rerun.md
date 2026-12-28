---
category: Fixed
issues:
  - "#173"
summary: "验证失败后保留私有临时日志并由 status 只读查看，Unix 取消回收进程组并支持可选 --timeout，简单 go test 复用 Go JSON 保留可读输出并按包精准复跑"
---

- `internal/verify` 仅在非空失败输出未完整展示时（含直接 `mdf verify` 的截断失败输出及 `deliver`/`next` 隐藏的单行错误）将完整输出写入仓外 `0o600` 私有临时文件（成功命令与短输出零落盘，写盘失败仅告警且保留原 `ERR_VERIFY_FAILED`）；复用 `ModuleCacheEntry.LogPath` 与 `RerunRecord.LogPath`，`deliver`/`next` 在失败及止损（`ERR_NO_PROGRESS`）摘要中返回私有路径且不回显原文（有路径时不再建议重跑 `mdf verify`），只读 `mdf status` 透传 `data.route.verify.failure_logs`（日志已清理时明示 `available: false` 与告警，不触发重跑或推进止损）。
- Unix 执行器设置独立 `Setpgid: true` 并在取消时回收本次命令进程组（`Kill(-pid, SIGKILL)`）；`mdf verify` 新增可选 `--timeout <duration>`（默认无硬限，`#103` 成对校验），独立超时明确判为 `failed`/`command_timeout` 并禁写绿灯缓存，与兄弟取消严格区分；`mdf init --from-v3` 显式披露 `budgets`、`verification.budgets` 与 `manifest.budgets` 为 `needs_adaptation`，不恢复 v3 预算体系。
- 可可靠识别的简单 `go test` 默认复用 Go JSON 单趟解析并保留可读输出（含原始非 JSON 行），提取精确 `(Pkg, Name)` 失败列表并在 `build-fail`/无测试名失败/未知 flag 时保守回退 `suite_level_error`；`--rerun-failed` 按包收窄 `targeted_argv`（同名跨包仅重跑失败包且不升绿完整缓存），包装脚本无具体测试名时取消继承 `MDF_RERUN_TESTS`。同步精简更新 `skills/mdf/SKILL.md` §3.1。

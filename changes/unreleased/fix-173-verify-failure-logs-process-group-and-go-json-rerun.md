---
category: Fixed
issues:
  - "#173"
summary: "验证失败后保留仓外私有临时日志并由 status 只读查看，Unix 取消及 CLI 中断回收进程组并支持可选 --timeout，简单 go test 复用 Go JSON 保留可读输出并按包精准复跑"
---

- `internal/verify` 仅在非空失败输出未完整展示时（含直接 `mdf verify` 的截断失败输出及 `deliver`/`next` 隐藏的单行错误）将完整输出写入仓外 `0o600` 私有临时文件（成功命令与短输出零落盘；若有效 `TMPDIR` 位于本仓工作树内则回退至仓外系统临时目录，不可安全保存或写盘失败仅告警且保留原 `ERR_VERIFY_FAILED`）；复用 `ModuleCacheEntry.LogPath`（仅绑定完整运行输入摘要）与 `RerunRecord.LogPath`（失败复跑仅记入 `LastRerun`，不覆盖其他输入的完整日志），`deliver`/`next` 在失败及止损（`ERR_NO_PROGRESS`，无重复错误码前缀）摘要中返回私有路径且不回显原文（有路径时不再建议重跑 `mdf verify`），只读 `mdf status` 透传 `data.route.verify.failure_logs`（日志已清理时明示 `available: false` 与告警，不触发重跑或推进止损）。
- Unix 执行器设置独立 `Setpgid: true` 并在取消时回收本次命令进程组（`Kill(-pid, SIGKILL)`），`mdf verify` 与 `mdf deliver`/`next` 验证执行期间将 `SIGINT`/`SIGTERM` 转为局部可取消 context 并及时释放 handler；`mdf verify` 新增可选 `--timeout <duration>`（默认无硬限，`#103` 成对校验），独立超时明确判为 `failed`/`command_timeout` 并禁写绿灯缓存，与兄弟取消严格区分；`mdf init --from-v3` 显式披露 `budgets`、`verification.budgets` 与 `manifest.budgets` 为 `needs_adaptation`，不恢复 v3 预算体系。
- 对可可靠识别的简单 `go test`（含已启用 `-json`，排除 `PATH` 重定义与位置敏感的 `-C`）复用 Go JSON 单趟解析并保留可读输出（含原始非 JSON 行），提取精确 `(Pkg, Name)` 失败列表并在 `build-fail`/无测试名失败/`command-line-arguments`/未知 flag/文件列表/无法解析包时保守回退完整原命令（`precise_filter: false`）；`--rerun-failed` 精准模式仅保留单个 `-json` 与 `-count=1`、同名跨包仅重跑失败包且不升绿完整缓存；当 `SuiteError` 为真时无条件取消继承 `MDF_RERUN_TESTS`。同步更新 `skills/mdf/SKILL.md` §3.1 与 `docs/system/overview.md`。

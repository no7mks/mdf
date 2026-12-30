---
category: Fixed
---

- `pr` 与 `merge`（`pr` 模式）在 `pre_finish` 待处理且 `effPartial`（`binding.Partial || --partial`）生效时复用 `deliver` 既有的打开 PR 自动关单校验：发现同仓同 head/base 打开 PR 含关单关键词时在 `git fetch` 与派发 `pre_finish` hook 前直接返回 `ERR_WORKITEM_BLOCKED`（`--dry-run` 复用已读 `dryLanding.Pull`，零额外 `ResolvePR`）；无匹配 PR、无 Forge 或已合入仍保留原生 Git 探测与早退短路，刷新后重算 GateH 并保留最终写前复核与 D 的并发重叠及调用数。（#193）
- `next --pre-finish-handled`（含显式 `--yolo` 与 ask 模式）在 `verify` 补完直达 `pr`/`merge` 等确认阶段时仅输出 `confirmation_args`，不再同时补发普通续办 `followup_args`；首次 `pre_finish` hook 授权续办、`cr`/`fa`/`awaiting_commit` 续办及按位置剥离 `--sudo` 均保持不变。（#196）
- 确认全部 8 处 `checkWorkItemBeforeWrite` 调用均已预加载绑定后，移除 `preWriteWorkItemInput` 中无用的 `BindingLoaded`、`Slug` 字段及对应读盘分支，保留 `HasBinding` 与完整必测回归 ID；`pr` 与 `merge` 在各自路径内按值复用 `route.Input` 与 `preWriteWorkItemInput`（不混合 `--dry-run` 与正式写路径，刷新后使用新 `BlobLoader`），并抽取共享 `validatePartialOpenPR`。（#199）

---
category: Fixed
---

- `pr`、`merge`（`pr` 模式）与 `deliver`/`next` 在本次实际可达待办 `pre_finish` 且有效 partial（`binding.Partial` 或 `--partial`）生效时，独立于 landing 短路执行同仓同 head/base 打开 PR 的只读自动关单校验（覆盖普通分支及未发布 `release/*` 的正式 `pr --draft`、`merge --pr`、以及 `next`/`deliver` 补验与跳过 CR 直达待办 `pre_finish` 路径，并排除无有效 verify skip 时已由 `required_tests_unmet` 直接阻断的 `StageVerify`）：匹配打开 PR 含同仓关单指令时在 `git fetch` 与派发 `pre_finish` hook 前（`next`/`deliver` 跨阶段路径亦在 `RecordSkip` 与 `verify.Run` 前）返回 `ERR_WORKITEM_BLOCKED`；首次 `ResolvePR` 遭遇认证/读取失败时立即返回（`pr`/`merge` 透传 `ERR_FORGE_AUTH`），不进入 fresh 再查询、`fetch`、hook、`skip` 或 `verify`，也不将失败缓存为无 PR；`--dry-run` 复用已读 `dryLanding.Pull`，无匹配 PR、无 Forge 或已合入仍保留原生 Git 探测与早退短路，刷新后重算 GateH 并保留最终写前复核及 PR #203 并发重叠与调用数。（#193）
- `next --pre-finish-handled`（含显式 `--yolo` 与 ask 模式）在 `verify` 补完直达 `pr`/`merge` 等确认阶段时仅返回 `confirmation_args` 与 `confirmation_command`，不再同时返回 `followup_args`/`followup_command`；首次 `pre_finish` hook 授权续办、`cr`/`fa`/`awaiting_commit` 续办及按位置剥离 `--sudo` 均保持不变。（#196）
- 确认全部 8 处 `checkWorkItemBeforeWrite` 调用均已预加载绑定后，移除 `preWriteWorkItemInput` 中无用的 `BindingLoaded`、`Slug` 字段及对应读盘分支，写前复用当前评估已读的绑定（`pr`/`merge` 单次预读，`deliver` 随 `evalOnce` 读入）并保留 `HasBinding`、缺失绑定恢复与完整必测 ID；`pr` 与 `merge` 在各自路径内按值复用 `route.Input` 与 `preWriteWorkItemInput`（不混合 `--dry-run` 与正式写路径，刷新后使用新 `BlobLoader`），并抽取共享 `validatePartialOpenPR`。（#199）

---
category: Added
---

- 支持项目级与模块级 `coverage_targets`、`verification.release`（含 `test_cmd`/`coverage_cmd`/`coverage_min`/`coverage_targets`/`extra_inputs`/`external_state`/`manual`）及 `modules.<name>.release` 配置校验，并在 `scope.ManagedPrefixes` 与 `check` 引用检查中纳入相应路径；`init --from-v3` 保留顶层与模块级 `release` 命令/输入/外部状态/全部覆盖率指标（含 `branches`/`functions`），确定性映射单文件 `$MDF_REPORT_DIR` 覆盖率目标至 `$MDF_COVERAGE_OUT`（支持同命令双目标且不改盘上脚本），并仅收录 `suites` 含 `release` 的 `tests/playbooks/**/*.md` 至 `verification.release.manual`（排除 `named` 专属 Playbook）。（#172）
- 新增 `mdf verify --release` 与 `--confirm-manual`：按生效发版配置执行验收（整仓覆写单次运行、纯归档变更发版候选不空集跳过、单 runner `$MDF_COVERAGE_OUT` 一次执行同时产出报告与覆盖率），支持原生 `coverage.json`、LCOV `BRF/BRH/FNF/FNH` 与 Cobertura 分支指标及 `big.Rat` 精确比较，严禁 Go `statements` 顶替 `lines`/`branches`/`functions`；移除阈值出 `InputDigest` 并在等价命令/输入/外部状态下跨档复用缓存（不同或失败项严格隔离）；人工项按精确 `CommitOID` + Playbook blob 绑定确认，换候选自动失效，HTML 展示不算验收，无头 CI 仅跑自动项且不代签。（#172）
- 预发布 `route`、`deliver`（`--yolo` 遇 `release_manual_unconfirmed` 仍停 `awaiting_confirmation`）、主线 `publish`、非 Draft `pr` 与维护线 `publish --target support/<M.m>` 统一校验 `Release: true` 与候选绑定人工确认并一步给出修复命令；维护线及 `release_manual_unconfirmed` 显式拒收 `--sudo`（`ERR_INVALID_USAGE`），`--confirm-manual`/`--release` 非法参数组合零静默吞掉；`ci-headless.yml`（保持双 `run: |` 块）按本地 annotated tag 祖先关系区分真发版候选（跑 `check --full` + `verify --release`）与普通分支/已发布纯归档合流（沿用增量验证）。（#172）

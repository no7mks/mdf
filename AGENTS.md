# AGENTS.md

本文件面向在 `no7mks/mdf`（MDF v4 Go Core）仓库中工作的 Agent。详细构建与验证规程见 [`PROJECT.md`](PROJECT.md)，术语定义见 [`GLOSSARY.md`](GLOSSARY.md)，架构分层见 [`docs/system/overview.md`](docs/system/overview.md)。

## 1. SOUL 与五条反重型化铁律

- **信任善意 Collaborator**：绝不引入防篡改哈希链、转换证明（Proof）、回执锁、本地 `.lock` / `fcntl` 文件锁或历史过程回放门禁。
- **防线 100% 聚焦四大真实风险**：Over-design（过度设计）、Performance Regression（性能退化）、End-user Product Security（跨边界安全风险）、契约失真与假绿测试。
- **五条反重型化铁律**：
  1. **空集即绿灯**：待检业务义务为空时 `0ms` 静默通过。
  2. **缺口重算优于拒绝**：手改、`commit --amend`、`squash` 或缓存缺失时直接回退净 diff 重算缺口，永不拒绝续办。
  3. **文档与代码硬隔离**：`docs/**`、`changes/**`、`CHANGELOG.md`、通用 `AGENTS.md` 与薄入口维护文件默认排除在应用 `verify` 与业务 `code_digest` 之外。
  4. **零自定义 Git 证明链**：平台能力或权限受限时明示事实并优雅降级，永不锁死本地工作区。
  5. **远端合入即终局**：变更经远端 CI 合入目标分支后，本地收口零重跑测试或审查。
- **正常返工与止损**：正常返工随时可原位续办；仅在**同一输入与同一根因假设连续 3 轮无实质进展**时停下汇总已排除路径并请求对齐（更换已证伪的根因假设或缩小失败范围均算进展；等待 CI 或外部授权不计轮次）。

## 2. 本仓库开发、Git 与 PR 红线

- **无 v3 自举**：本仓使用原生 Git 与 GitHub 开发，全程不运行旧版 Python `mdf.py`、`pytest` 或旧 `$mdf` 技能。
- **Git 铁律**：
  - 提交信息使用 Conventional Commit Message（描述用简体中文）。
  - **禁用 `git rebase`**。
  - **非同名分支禁用 `ff-only` merge**。
  - 在独立 worktree 的临时分支上开发；不动主线 `master` worktree，也不直接清零或污染独立 base `v4` worktree。
- **PR 目标与方案 A 演进红线**：
  - PR 默认指向当前仓库配置的 `trunk`；**当前 v4 演进期固定显式指定 `--base v4`**。
  - **本轮严禁**推送正式 tag、发布 GitHub Release、向 `master` 提任何 PR（含 Draft）或合入 `master`。
  - CI `auto-merge` 仅在 `test` 全绿、同仓 Owner、非 Draft、精确 `HEAD_SHA` 且 `base == v4` 时按 `--merge` 自动合入；若 PR 触及 `.github/workflows/*`，CI 会明示提示并 `exit 0` 让路，由维护者凭 `workflow` scope 手动执行 `gh pr merge --merge`。
- **不引入旧版兼容**：严格遵守当前 v4 契约，不添加旧版兼容层或运行时兼容分支；未经用户明确要求，不删除目标仓库的 `.mdf/` 或 `docs/` 产出物。

## 3. 测试契约（`#103`）与验证日志纪律

- **`#103` 成对负例红线**：所有拒绝/错误路径测试必须同时验证：
  1. **精确机器错误码**（进程内 `testutil.AssertErrCode` / 子进程 `testutil.AssertExitErrCode`，且错误路径 `stdout == ""`），禁止仅凭 `exitCode != 0` 或宽泛子串匹配；
  2. **全目录与 `.git/**` 零副作用**（`testutil.SnapshotDir` + `testutil.AssertRepoUnchanged`）；
  3. **成对合法恢复调用**在同一现场继续成功。
- **覆盖率与测试分层纪律**：
  - 按 `PROJECT.md` 执行四档验证并按真实影响自主选测（零状态锁、零新增 cron）：`quick`（按改动定向自测；触及性能敏感路径或 `*_perf_test.go` 时在 `smoke` 外独占串行无插桩加跑对应项）、唯一 `smoke`（[`scripts/smoke.sh`](scripts/smoke.sh)，Mac 日常与 CI `jobs.test` 共用，原硬限 `120s`）、常规 `release`（普通候选全仓功能/三端/迁移/四平台预构建与冷启动/全仓 `-race`/独立双覆盖 + 3 项无插桩哨兵，单阶段参考目标 `≤ 250s`，不冒充 `500s` 连续全量）及独立 `perf` / 完整 `full`（广域底座、重大版、显式要求或活跃周首次合适候选直接跑一次完整 `full`，`500s` 与覆盖率目标均为通知指标——未达标时保留原目标、实测数字、`UNMET` 与明显通知并继续，不要求豁免，`wall_verdict` 与 `exit=0` 独立记录、跳过哨兵零重复；同提交通过常规 `release` 后追加 `perf` 仅复用已核验预构建与 `tier-release`，无插桩采样整批连续重采）。
  - Line 与 Branch 覆盖率分别独立实测与披露，**严禁用 Go 原生 Statement 顶替 Line 或 Branch**，严禁删除测试凑绿、放松断言、抬高硬限、吞掉真实测试/采集错误或为刷覆盖率引入无用生产抽象（既有 `-timeout` 防挂死及产品自身对目标仓的 `coverage_targets` 等规则不变）。
- **日志与报告纪律**：
  - 每次验证命令均保留完整日志或报告（仓外临时目录或 `.test-reports/`）；失败时先读完整日志与报告，不为看输出而盲目重跑。
  - 构建产物与覆盖率中间文件默认落仓外临时目录，保持 Git 工作区干净。

---
category: Fixed
---

- 修复 `verify --rerun-failed` 在项目 runner 退出 `0` 但 JUnit 明确失败时未清除旧 `CovOnlyLow`、或被获准 `FallbackSlugs`（如同提交 `M` 的 `support` 旧绿灯）掩盖较新失败的问题（覆盖独立 module 与统一 repo、空槽/单槽/双槽占用、独立 `release.test_cmd` 及脏工作树切回）；同 `InputDigest` 的未解决失败按每历史目标键最多保留 1 条且不跨 slug 写入，实际发布候选优先于日常 `HEAD` 与脏工作树输入，避免脏工作树通过/失败或日常复跑失败抹掉当前候选的有效失败，并在覆盖前保留未达目标工程 release 覆盖率阈值的最新 `M` 测量（含日常纯低覆盖 `75% < 80%` 与日常已通过 `85% < 90%`，仍放行更宽松阈值下合格的 `85% >= 80%`，完整重验后恢复、不复制完整日志）；诊断复跑通过不授予完整绿灯，裸 `--rerun-failed` 无日常失败时可消费匹配当前输入的失败目标，异输入原日志与非覆盖率 `FailedStep` 保持隔离。（#186、#190）
- 修复 `verify.CheckRecordedTests` 只读日常缓存槽导致普通分支先跑 `verify --release --require-test` 后 `merge --dry-run` 误拒的问题；改为复用 `selectCacheEntryWithFallbacks` 与统一摘要/归属计算，严格保留 `HEAD`、`InputDigest`、`Selection == "*"`、包/必测键及新失败禁复用语义。（#170、#186、#197）
- 在单次 `CheckCache` / `runStandardVerify` 判定内合并人工发版签署缓存的重复磁盘读取（`verifyCacheLoader`，保持空集无人工项零读取），并让 `runStandardVerify` 与 `CheckCache` / `publish` 统一校验主 slug 与获准 `FallbackSlugs`（严格限定同 `CommitOID` + Playbook blob，不扩大跨 commit/slug 授权、不代签）。（#198）

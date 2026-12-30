---
category: Fixed
---

- 修复 `verify --rerun-failed` 在项目 runner 退出 `0` 但 JUnit 明确失败（MDF 返回 `ERR_VERIFY_FAILED`）时未清除旧 `CovOnlyLow`（及原 `CovOnlyLow` 的 `coverage` `FailedStep`）、仅按旧日常槽 `InputDigest` 判定，或获准 `FallbackSlugs`（如同提交 `M` 的 `support` 绿灯）掩盖较新非全量失败的问题（覆盖独立 module 与统一 repo、日常/release 槽为空、单槽占用、双槽同/异输入占用，以及脏工作树反向隔离）；按实际复跑 `InputDigest` 与目标键在 `RerunFailures` 有界保留每目标最近 1 条明确复跑失败（诊断日志路径同步写入 `LastRerun` 与 `rerun_failures`，不冒充全量失败日志，不跨 slug 写入），冲突时优先保留仍属当前 `HEAD` 候选且未被完整实测取代的失败以防脏工作树 `B`/`C` 失败驱逐 `M` 否决，`selectCacheEntry` 统一否决同 `InputDigest` 更旧通过结果且不改写异输入历史槽 `LogPath`/`FailedStep`/`UpdatedAt`；诊断复跑通过不清除否决也不授予完整套件绿灯，同 `InputDigest` 新完整结果覆盖并清理对应记录；裸 `--rerun-failed` 在无日常失败时按 `release` 非低覆盖失败 → `RerunFailures` → 日常 `LastRerun` 消费当前 `InputDigest` 匹配且未被较新完整结果取代的失败目标；合并重复失败更新与 `projectCrossTierEntry` 跨档投影。（#186、#190）
- 修复 `verify.CheckRecordedTests` 只读日常缓存槽导致普通分支先跑 `verify --release --require-test` 后 `merge --dry-run` 误拒的问题；改为复用 `selectCacheEntryWithFallbacks` 与统一摘要/归属计算，严格保留 `HEAD`、`InputDigest`、`Selection == "*"`、包/必测键及新失败禁复用语义。（#170、#186、#197）
- 在单次 `CheckCache` / `runStandardVerify` 判定内合并人工发版签署缓存的重复磁盘读取（`verifyCacheLoader`，保持空集无人工项零读取），并让 `runStandardVerify` 与 `CheckCache` / `publish` 统一校验主 slug 与获准 `FallbackSlugs`（严格限定同 `CommitOID` + Playbook blob，不扩大跨 commit/slug 授权、不代签）。（#198）

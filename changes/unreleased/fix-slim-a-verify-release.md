---
category: Fixed
---

- 修复 `verify --rerun-failed` 在项目 runner 退出 `0` 但 JUnit 明确失败（MDF 返回 `ERR_VERIFY_FAILED`）时未清除旧 `CovOnlyLow`（及原 `CovOnlyLow` 的 `coverage` `FailedStep`）、仅按旧日常槽 `InputDigest` 判定，或获准 `FallbackSlugs`（如同提交 `M` 的 `support` 绿灯）掩盖较新非全量失败的问题（覆盖独立 module 与统一 repo、日常/release 槽为空、单槽占用、双槽同/异输入占用，以及脏工作树反向隔离）；按实际复跑 `InputDigest` 与目标键独立记录最近一次明确复跑失败（`RerunFailures`），由 `selectCacheEntry` 统一否决同 `InputDigest` 更旧通过结果（不依赖哪一档恰好有空位、不改写异输入历史槽 `LogPath`/`FailedStep`/`UpdatedAt`、不跨 slug 写入），诊断复跑通过不清除否决也不授予完整套件绿灯，较新完整实测覆盖/清理；裸 `--rerun-failed` 在无日常失败时复用当前 `InputDigest` 匹配的 release 非低覆盖失败目标；合并重复失败更新与 `projectCrossTierEntry` 跨档投影。（#186、#190）
- 修复 `verify.CheckRecordedTests` 只读日常缓存槽导致普通分支先跑 `verify --release --require-test` 后 `merge --dry-run` 误拒的问题；改为复用 `selectCacheEntryWithFallbacks` 与统一摘要/归属计算，严格保留 `HEAD`、`InputDigest`、`Selection == "*"`、包/必测键及新失败禁复用语义。（#170、#186、#197）
- 在单次 `CheckCache` / `runStandardVerify` 判定内合并人工发版签署缓存的重复磁盘读取（`verifyCacheLoader`，保持空集无人工项零读取），并让 `runStandardVerify` 与 `CheckCache` / `publish` 统一校验主 slug 与获准 `FallbackSlugs`（严格限定同 `CommitOID` + Playbook blob，不扩大跨 commit/slug 授权、不代签）。（#198）

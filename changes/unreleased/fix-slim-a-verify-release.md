---
category: Fixed
---

- 修复 `verify --rerun-failed` 在项目 runner 退出 `0` 但 JUnit 明确失败（MDF 返回 `ERR_VERIFY_FAILED`）时未清除旧 `CovOnlyLow`（及原 `CovOnlyLow` 的 `coverage` `FailedStep`）、仅按旧日常槽 `InputDigest` 判定，或获准 `FallbackSlugs`（如同提交 `M` 的 `support` 绿灯）掩盖较新非全量失败的问题（覆盖独立 module 与统一 repo、日常槽为空或持有旧输入、以及脏工作树反向隔离）；按本次复跑实际输入的 `InputDigest` 独立判定双槽并在旧日常槽持有异输入时借空闲 release 槽存储带当前 `InputDigest` 的非全量失败，保留各槽原 `LogPath` 与非覆盖率原 `FailedStep`（如 `lint`），`selectCacheEntry` 允许同 `InputDigest` 明确失败参与失效且授绿仍要求完整 `Selection == "*"`；裸 `--rerun-failed` 在无日常失败时复用当前 `InputDigest` 匹配的 release 实跑失败目标，复跑通过不授予完整套件绿灯，完整重验后恢复；合并重复失败更新与 `projectCrossTierEntry` 跨档投影。（#186、#190）
- 修复 `verify.CheckRecordedTests` 只读日常缓存槽导致普通分支先跑 `verify --release --require-test` 后 `merge --dry-run` 误拒的问题；改为复用 `selectCacheEntryWithFallbacks` 与统一摘要/归属计算，严格保留 `HEAD`、`InputDigest`、`Selection == "*"`、包/必测键及新失败禁复用语义。（#170、#186、#197）
- 在单次 `CheckCache` / `runStandardVerify` 判定内合并人工发版签署缓存的重复磁盘读取（`verifyCacheLoader`，保持空集无人工项零读取），并让 `runStandardVerify` 与 `CheckCache` / `publish` 统一校验主 slug 与获准 `FallbackSlugs`（严格限定同 `CommitOID` + Playbook blob，不扩大跨 commit/slug 授权、不代签）。（#198）

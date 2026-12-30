---
category: Fixed
---

- 修复 `verify --rerun-failed` 退出 `0` 但 JUnit 明确失败时未清除旧 `CovOnlyLow`（及旧 `FailedStep`）导致 `release` 跨档假绿的问题（同时覆盖独立 module 与统一 repo 缓存，保留各自原 `LogPath` 与 `LastRerun`，诊断通过仍不升绿，完整重验可恢复）；合并重复的失败更新与 `projectCrossTierEntry` 跨档投影。（#186、#190）
- 修复 `verify.CheckRecordedTests` 只读日常缓存槽导致普通分支先跑 `verify --release --require-test` 后 `merge --dry-run` 误拒的问题；改为复用 `selectCacheEntryWithFallbacks` 与统一摘要/归属计算，严格保留 `HEAD`、`InputDigest`、`Selection == "*"`、包/必测键及新失败禁复用语义。（#197）
- 合并 `CheckCache` 与 `runStandardVerify` 对人工发版签署缓存的重复磁盘读取，并让 `runStandardVerify` 与 `CheckCache` / `publish` 统一校验主 slug 与获准 `FallbackSlugs`（严格限定同 `CommitOID` + Playbook blob，不扩大跨 commit/slug 授权、不代签）；`cmd_verify` 同步过滤空 `deriveDeliverySlug`。（#198）

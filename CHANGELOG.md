# Changelog

## Unreleased

- 完成 MDF v4 Wave 3 普通交付唯一路由、`pr/merge`、`close-out` 与 `next/deliver`（`#115` Step 4A）：
  - 新增 `internal/errcode` 正交错误码 `ERR_DELIVERY_BLOCKED`、`ERR_NOT_MERGED`、`ERR_NO_PROGRESS`；扩充 `internal/forge` 与 `internal/forge/github` 支持 `CreatePR`/`UpdatePR`/`MergePR`（`--input -`）、`Draft`/`SameRepo` 字段及 HTTP `405`/`409` 与 workflow scope 权限错误分类。
  - 在 `internal/fact` 新增与 `Audit` 100% 同义的只读 `CheckGate`（含 `isStage2GuaranteedNonEmpty` 内存判据与 `docs: none` Stage 2 回落）并在 `BlobLoader` 纳入受管薄入口预取；在 `internal/worktree` 抽出纯只读 `CheckWorktreeClean`。
  - 在 `internal/pr` 新增 `Submit`、`CheckLanding`（区分 `--dry-run` 零 `.git` 写入 `SkipFetch` 与正式 fresh `fetch`，覆盖 Merge/FF/Squash/Rebase/Local 全分支）、`Merge`（本地 `--no-ff` 与远端 6 项身份/Draft 强校验）与 `CleanRemoteBranch`（lease 防护），严格保持仅依赖 `{errcode, forge}`。
  - 新增 Layer 3 `internal/route`（唯一纯只读 `Evaluate()`、`check`/`fact` 硬隔离、`ModeStatus` 零文档扫描、`O(1)` 对称 Pin 前置核验、`W/H` 收口核对、已合入零重跑短路、`StallTracker` 三轮止损与单阶段 `!sudo` `SkipRecord`）。
  - 新增 `mdf next`、`mdf deliver`、`mdf pr`（含 `pr watch` 无损委托）、`mdf merge`、`mdf close-out`（合入确证与 `AuthorizeCleanup` 清理授权分离、树内保留与外部续办）并升级 `mdf status` 接入唯一 `route.Evaluate()`，填充 `skills/mdf/SKILL.md` `SLOT:4`。
- 完成 MDF v4 Wave 2 双视图增量事实审阅/更新引擎与日常幂等片段命令（`#115` Step 3B）：
  - 新增 `internal/fact`（双视图 `index(B) ∪ index(W/H)`、四级有序回退契约归属与防跨版互删合并、4 类 `DELETED_SURFACE`、严格 1 跳 `depends_on` 传播、`#35` 多页模块层 1 减噪与已删私有文件回退、跨 `W → H` 内容寻址 `fact_digest`、单轮视图隔离 `BlobLoader` 与未入库 `W` 并发失配首错拦截及 `"fact"` 分段状态缓存）与 `ERR_FACT_FAILED` 错误码。
  - 在 `internal/factindex` 增加同 `(path, oid)` 预填 `ParsedDocs` 最小守卫；在 `internal/changelog/fragment.go` 实现 `changes/unreleased/<slug>.md` 确定性解析/格式化与零二次写入幂等落盘。
  - 新增 `mdf fa` / `mdf fact-audit`、`mdf fu` / `mdf fact-update`（修订后仅闭合受影响 `check + fa`，零触发无关 `verify`/`cr`）与日常 `mdf consolidate` 自注册命令，并填充 `skills/mdf/SKILL.md` `SLOT:3.3`。
- 完成 MDF v4 Wave 1 三层双向索引、`CHANGELOG` 解析与确定性 `check` 引擎（`#115` Step 2A）：
  - 新增 `internal/factindex`（三层去噪代码↔文档双向索引图、零正则单遍 Markdown 剥离、`FactDocs`/`OrdinaryCheckDocs` 拆分、显式契约优先保留、`FSBlobReader` 祖先 symlink 边界防护）。
  - 新增 `internal/changelog`（根 `CHANGELOG.md` 章节解析/幂等格式化、去 `v` 归一化版本判重与 `changes/` 片段及 `<semver>/` 归档校验）。
  - 新增 `internal/check`（`ModeBranch` 原生 `TreeView` 删除反查与历史旧账隔离 + `ModeFull` 全仓 7 类规则校验）、`mdf check [--full|--strict]` / `mdf validate` 自注册命令，并在 `internal/scope` 的 `projectCheck` 中将真实删除纳入范围判断而不扩大 `verify`/`CR`/`FA`。
- 完成 MDF v4 Wave 0 基础引擎与只读状态探针（`#115` Step 1）：
  - 扩充 `internal/errcode` 错误码（`ERR_CONFIG_INVALID`、`ERR_PIN_MISMATCH`、`ERR_NOT_GIT_REPO`、`ERR_SHALLOW_HISTORY`、`ERR_MERGE_CONFLICT`），并新增零内部依赖 `internal/dispatch` 被动 JSON 信封输出。
  - 实现 `internal/config`（零第三方依赖受限 YAML 解析、Repo/User 分键隔离、路径规范化、`depends_on` 无环校验、对称双端 pin 校验）及本仓 `.mdf/config.yaml`（`trunk: v4`，无薄入口、无 pin）。
  - 实现 `internal/gitprobe`（纯 Go 仓库与相对 `commondir` 发现、默认 `PATH` `git` 两波 `O(1)` `--no-optional-locks` 批量只读探针与共享底座 delta overlay `B/H/W` `TreeView`）。
  - 实现 `internal/scope`（`permanent`/`deploy`/`delivery` 分支分类、文档与下游薄入口 `.agents/skills/mdf/**` 硬隔离、历史损坏配置保守回退与四域投影）及 `internal/store`（单进程 `sync.Mutex` + 原子 `os.Rename` 分段存储）。
  - 新增 `mdf status [--against <ref>]` 只读命令、`internal/testutil/synth.go` 合成仓与隔离 `PATH` 计数工具及静态 5 层 DAG 依赖门禁测试。
- 自 `aeb0758b` 启动 MDF v4（Go Core）独立演进分支清零重写（`#115` Step 0）：
  - 移除旧版 Python 实现、旧测试、旧文档与旧部署脚本。
  - 建立 `go.mod`、`skills/mdf` 编译期资源内嵌（`< 30 KB` 硬约束）、`internal/errcode`、`internal/testutil` 与 `cmd/mdf` 分文件自注册骨架及 `help` 命令。
  - 建立 `.github/workflows/ci.yml`（构建/静态检查/基础套件/竞态检查 + 演进期仅面向 `v4` 的四层防护 `auto-merge`）。

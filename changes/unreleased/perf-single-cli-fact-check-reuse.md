---
category: Changed
---

- 单次 CLI 调用内复用优化（零跨进程状态、零新增缓存文件、零 Git 入口变更）：
  - **H1（`internal/fact/blob.go`、`internal/factindex/index.go`）**：`BlobLoader` 与 `FSBlobReader` 改为单次调用内分级祖先目录 `dirCache`，逐级复用 `realDir` 并以 `os.Lstat` 校验普通目录，遇 symlink 或非目录严格回退 `filepath.EvalSymlinks` 与仓库根前缀越界校验；`BlobLoader` 仍不缓存 `os.ErrNotExist`。
  - **H2（`internal/fact/analyze.go`）**：在配置未变、基线配置有效且全部 `diffs` 均为原地常规文件修改时仅执行一次 `BuildTreeOnly`（Pass-1）；仅当无 `.md` 路径变更时共享 Pass-3（规避 `lookupAnchors` 锚点漂移）。
  - **H3（`internal/factindex/index.go`、`internal/check/check.go`、`internal/fact/fact.go`、`cmd/mdf/cmd_fa.go`、`cmd/mdf/cmd_fu.go`、`internal/route/route.go`）**：新增 `Index.ShallowCloneTreeOnly` 在 `check`↔`fact` 与 `route` `ModeGateH` 间共享只读 Pass-1 字段（新建独立 Pass-2/3 边与诊断集合，杜绝历史债泄露）。已撤回存在 `changes/**` 死链漏检风险的 `SkipCounts` 跳过逻辑。
  - **H4（`internal/fact/fact.go`、`internal/fact/analyze.go`）**：`CheckGate` 在 `diffsMayTouchFactDomain` 与 `isDiffGuaranteedNonEmpty` 同时命中时才懒加载一次 `readFactState`，无缓存 `PassedDigest` 时安全短路跳过双次 `BuildTreeOnly`；`emptyScope` 与 `SubmoduleDirty` 保持零额外状态文件 I/O。
  - **H6（`cmd/mdf/cmd_check.go`）**：`check` 分支模式将 `loader.Prefetch` 放入 goroutine 与 `check.Run` 并发重叠并在返回前汇合错误，仅跳过非 contract/review_rule/显式 module docs 的 `docs/context/adr/**` 预取（保留 `changes/**` 以保护锚点校验）。
- 放弃 `scope.Project` `H==W` 14µs 复用与任何 `PATH`/Git 入口调整。

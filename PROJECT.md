# PROJECT.md

本文件面向 MDF v4 维护者，记录本仓库的构建、测试、覆盖率实测、分层依赖与 CI 合入规程。

## 1. 环境与工具链

- **最低 Go 版本**：`go >= 1.23`（`go.mod` 固定声明 `go 1.23`，零第三方依赖）。
- **生产构建**：统一使用 `CGO_ENABLED=0` 产出单静态二进制，构建产物默认写入仓外临时目录，避免污染工作树。

## 2. 基础检查组成项与三档测试

### 2.1 基础检查组成项

| 检查项 | 命令 | 目标 / 判据 |
| --- | --- | --- |
| **生产静态构建** | `OUT=$(mktemp -d) && CGO_ENABLED=0 go build -o "$OUT/mdf" ./cmd/mdf && "$OUT/mdf" help` | 零 CGO 依赖，退出码 `0` |
| **静态分析** | `go vet ./...` | 零告警，退出码 `0` |
| **日常 `smoke` 基础套件** | `sh scripts/smoke.sh base`（CI 附带 `-p 1`） | 以 [`scripts/smoke.sh`](scripts/smoke.sh) 为唯一权威入口，仅覆盖日常 review 与 IG Linux 范围；`-timeout=60s` 防单包挂死，`20s` 为优化目标（超出仅提示并排查退化，不单独阻断） |
| **日常 `smoke` 竞态检查（`race`）** | `sh scripts/smoke.sh race`（`release` 档运行全仓 `MDF_TEST_TIER=release CGO_ENABLED=1 go test -race -count=1 -timeout=120s ./...`） | 复用同一入口仅覆盖 19 个 `internal/*` review 包（禁止 `-race ./internal/...` 暗跑全量；`skills/mdf` 为编译期静态只读 `//go:embed`，仅进 `base`、不进 `race`）；零 Data Race 报告 |

- **单一可执行入口与边界隔离**：Mac 本地可直接运行 `sh scripts/smoke.sh all` 一次串行完成静态构建、`mdf help`、`go vet ./...`、`base` 与 `internal` `-race`（不在此重复粘贴包表与正则）；脚本自动 `unset MDF_TEST_TIER MDF_PERF_10K` 防环境变量污染，并对整包零命中（`no tests to run`）直接返回非零失败。
- **裸 `go test` 与自举 `mdf verify` 原生语义不变**：全部常规无门控测试在裸 `go test ./...` / `go test ./<pkg>` 下直接真实执行，无全 `SKIP` 假绿缓存污染；仅改硬隔离文档域时 `mdf verify` `0ms` 空集通过，改业务模块或 `extra_inputs`（如 `.github/workflows/release.yml` 命中 `dist` 模块）按需真跑对应模块，改根未认领文件（如 `PROJECT.md`、`ci.yml`、`scripts/smoke.sh`）触发 `ConservativeAll`；日常纯 review 模块开发运行增量 `mdf verify` + `sh scripts/smoke.sh`。
- **分组仅用于按需诊断**：保留 Unit、真实临时 Git（`TestGit*`）与常规 E2E（`TestE2E*`）全部行为覆盖，取消 Unit `5s`、Git `15s` 与基础套件 `20s` 耗时门禁；日常不要求额外分组复跑，发现明显耗时退化时再按需运行 `-skip '^TestGit\|^TestE2E'` / `-run '^TestGit'` / `-run '^TestE2E'` 定位重复构建或建仓开销；纯逻辑单测覆盖率目标仍为 `≥ 90%`（产品 CLI / 探针 / 索引毫秒级性能预算不变）。
- **无插桩性能测试与 CI 调度口径**：功能测试、`-race` 与覆盖率插桩套件仅校验行为与数据竞争，不判渲染或毫秒级延迟门槛；全部 6 项 `MDF_PERF_10K=1` 无插桩性能测试（含 `TestPerfRenderReleaseNotes`）归入 `release` 档与按需 `quick` 定向执行，不在日常 `smoke` 或 CI `jobs.test` 中运行。CI `jobs.test` 的 `base` 步骤附带 `-p 1` 以避免受限 Runner 跨包并发争用，并保留 `-timeout=60s` 单包防挂死时限。

### 2.2 三档测试模型（仅作用于 MDF 自身）

| 档位 | 执行时机 | 外部 Wall Time 预算 | Line / Branch 覆盖率目标 | 覆盖范围 |
| --- | --- | --- | --- | --- |
| **`quick`** | 开发与排障期按改动定向自测 | 无新硬门禁 | 无新硬门禁 | 常规无门控测试直接执行 `CGO_ENABLED=0 go test -count=1 -v -run '^Test...$' ./<pkg>`（核对含 `--- PASS:` 且无 `no tests to run`）；点名既有 `RequireReleaseTier` 用例时加 `MDF_TEST_TIER=release`，点名既有 6 项性能用例时加 `MDF_PERF_10K=1` |
| **唯一 `smoke`** | 每个 Step、每个 PR、Mac 本地显式 `smoke` 门禁、PR/`v4` CI `jobs.test`（含 IG Linux） | 硬上限 `120s`，日常目标 `≤ 60s`（基础套件优化目标 `20s`） | 不跑全仓双覆盖（由 `release` 独立实测） | 以 [`scripts/smoke.sh`](scripts/smoke.sh) 为唯一功能版入口：静态构建 + `help` + `go vet ./...` + 14 个 `internal/*` 纯 review 包 + `./skills/mdf`（仅 `base`）+ 6 个混合包正向锚定 review 范围及对应 19 个 `internal/*` 包 `-race`；日常不跑 PowerShell、发版/安装/迁移/工单/合入等非 review 矩阵、性能或全仓双覆盖 |
| **`release`** | 每个 Wave 收尾与发版候选验收 | 硬上限 `500s`，日常目标 `≤ 250s`（已含 `smoke`、全仓 `-race`、6 项无插桩性能与双覆盖） | 各争取 `≥ 95%`（持续优化目标） | 单次预构建 6 平台静态包（`-dist.write-bundle="$BUNDLE_DIR"` + `MDF_DIST_PREBUILT_DIR` / `MDF_DIST_WANT_REVISION` 防伪复用）、三系统原生薄入口冷启动（macOS、Linux、`release/**` push 触发 `cold-start-windows` PowerShell 5.1）、`MDF_TEST_TIER=release` 全仓功能/三端/迁移/发版（含 `TestReleaseWorkflowContract`）/`#103` 全量回归、全仓 `MDF_TEST_TIER=release CGO_ENABLED=1 go test -race -count=1 -timeout=120s ./...`、全部 6 项 `MDF_PERF_10K=1` 无插桩性能与独立 Line/Branch 双覆盖 |

- 覆盖率是**持续优化目标**：未达标须如实记录缺口与改进计划，严禁凑数、删除测试或引入无用生产抽象。
- 整套外部 wall time 硬上限仅适用于 `smoke`（`120s`）与 `release`（`500s`）；超出硬上限必须重构测试设计，禁止删减行为覆盖、放松断言或抬高上限。

## 3. Line 与 Branch 覆盖率独立实测规程

严禁以 Go 原生 `go tool cover -func` 的 `(statements)` 冒充 Line 或 Branch 覆盖率。Line 与 Branch 共用基于 Go import path 的全仓生产包列表（排除 `_test.go` 专用包 `internal/testutil`，零 `pwd` 依赖）：

```bash
MOD="$(go list -m)"
PROD_PKGS="$(go list ./... | grep -Fxv "${MOD}/internal/testutil")"
PROD_COMMA="$(printf '%s\n' "$PROD_PKGS" | paste -sd, -)"

TIER="${TIER:-release}"
HEAD_REV="$(git rev-parse HEAD)"
TOOL_BIN="$(mktemp -d)"
REPORT_DIR="$(mktemp -d)"
BUNDLE_DIR="$(mktemp -d)"
GOBIN="$TOOL_BIN" go install github.com/jandelgado/gcov2lcov@v1.1.1
GOBIN="$TOOL_BIN" go install github.com/rillig/gobco@v1.3.4

# 0) Prebuild 6-platform bundle once for release-tier reuse
CGO_ENABLED=0 MDF_DIST_WANT_REVISION="$HEAD_REV" go test -count=1 -run '^TestReleasePrebuiltBundle$' ./internal/dist \
  -dist.write-bundle="$BUNDLE_DIR"

# 1) Line Coverage (LF / LH)
CGO_ENABLED=0 MDF_TEST_TIER="$TIER" MDF_DIST_PREBUILT_DIR="$BUNDLE_DIR" MDF_DIST_WANT_REVISION="$HEAD_REV" \
  go test -count=1 -timeout=120s -covermode=count -coverpkg="$PROD_COMMA" -coverprofile="$REPORT_DIR/cover.out" ./...
"$TOOL_BIN/gcov2lcov" -infile="$REPORT_DIR/cover.out" -outfile="$REPORT_DIR/lcov.info"

# 2) Branch Coverage (gobco -branch, per production package)
while IFS= read -r pkg; do
  [ -n "$pkg" ] || continue
  rel="./${pkg#${MOD}/}"
  [ "$pkg" = "$MOD" ] && rel="."
  key="$(printf '%s' "$pkg" | tr '/.' '__')"
  rm -f "$REPORT_DIR/gobco-${key}.json"
  CGO_ENABLED=0 MDF_TEST_TIER="$TIER" MDF_DIST_PREBUILT_DIR="$BUNDLE_DIR" MDF_DIST_WANT_REVISION="$HEAD_REV" \
    "$TOOL_BIN/gobco" -branch -list-all -stats "$REPORT_DIR/gobco-${key}.json" "$rel"
done <<< "$PROD_PKGS"
```

### 已知工具盲区（报告须明示）

1. **`gcov2lcov@v1.1.1`**：按 Go 基本块起止行展开统计（块内注释/空行/闭合 `}` 随基本块计入 `LF`）；同行多基本块取乐观并集（依赖 `gobco -branch` 补抓）；纯声明文件（如 `skills/mdf/embed_core.go`）`LF = 0`；`cmd/mdf/main.go` 单行 `os.Exit(execute(...))` 在进程内单测不执行（由子进程 E2E 验证）。
2. **`gobco@v1.3.4 -branch`**：按单包目录逐次插桩（不跨包累计，属保守下界）；各包须用独立 `-stats` JSON；不插桩 `for ... range`、`select` 及非控制流位置的独立布尔返回表达式；复合条件 `a && b` 在 `-branch` 模式下按整体真/假 2 分支计数。

## 4. 5 层严格无环依赖约束

详见 [`docs/system/overview.md`](docs/system/overview.md)：
- 仅允许低层被高层单向引用（`Layer 0 → Layer 4`），禁止循环依赖。
- `internal/testutil` 属于 Layer 4 测试专用辅助包，**严禁任何生产代码（如 `./cmd/mdf`、`./internal/errcode`、`./skills/mdf`）import**。

## 5. CI 与 `workflow` PR 合入说明

- `.github/workflows/ci.yml` 的 `test` job 覆盖 `push`（`v4`、`master`、`release/**`、`support/**`）与 `pull_request`（`v4`、`master`、`support/**`，含 Draft）。
- 演进期 `auto-merge` job 仅在 `needs: [test]` 通过、`base == v4`、非 Draft、同仓 Owner 时，以精确 `head.sha` 执行 `merge_method=merge`（禁用 rebase/squash/ff-only）。
- 当 PR 触及 `.github/workflows/*`（含重命名迁入或迁出）时，`auto-merge` 会打印指引并 `exit 0` 安全跳过，由维护者凭 `workflow` scope 手动执行 `gh pr merge <PR> --merge`。
- `.github/workflows/ci.yml` 在 `push` `release/**`（精确匹配 `refs/heads/release/`）时并行运行只读 `cold-start-windows` job（`windows-latest`、`permissions: contents: read`、`persist-credentials: false`），在 Windows PowerShell 5.1 下单次预构建并复用既有双用例（含热缓存与 `#103` 异常恢复矩阵）及最小 `PATH` 独立空缓存直接冷启动验证（普通 PR 与 `v4`/`support/**` 零额外负载）；`skills/mdf/SKILL.md` 5 章节已完整内嵌且受 `< 30 KiB` 硬限约束。

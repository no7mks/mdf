# PROJECT.md

本文件面向 MDF v4 维护者，记录本仓库的构建、测试、覆盖率实测、分层依赖与 CI 合入规程。

## 1. 环境与工具链

- **最低 Go 版本**：`go >= 1.23`（`go.mod` 固定声明 `go 1.23`，零第三方依赖）。
- **生产构建**：统一使用 `CGO_ENABLED=0` 产出单静态二进制，构建产物默认写入仓外临时目录，避免污染工作树。

## 2. 基础检查组成项与测试分层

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
- **无插桩性能测试与 CI 调度口径**：功能测试、`-race` 与覆盖率插桩套件仅校验行为与数据竞争，不判渲染或毫秒级延迟门槛；全部 6 项 `MDF_PERF_10K=1` 仓内无插桩性能测试（含 `TestPerfRenderReleaseNotes`）均不在日常 `smoke` 或 CI `jobs.test` 中运行，按需在 `quick` 定向执行、在常规 `release` 执行 3 项哨兵，或在独立 `perf` / 完整 `full` 全量执行。CI `jobs.test` 的 `base` 步骤附带 `-p 1` 以避免受限 Runner 跨包并发争用，并保留 `-timeout=60s` 单包防挂死时限。

### 2.2 四档测试模型与耗时口径（仅作用于 MDF 自身）

| 档位 | 默认执行时机 | 外部 Wall Time 口径与限额 | 覆盖范围与判据 |
| --- | --- | --- | --- |
| **`quick`** | 开发与排障期按改动定向自测 | 无新硬限 | 受影响包 `CGO_ENABLED=0 go test -count=1 -v -run '^Test...$' ./<pkg>`（核对含 `--- PASS:` 且无 `no tests to run`）+ 增量 `mdf verify`；按需加 `MDF_TEST_TIER=release` 或 §2.4 定向无插桩 `MDF_PERF_10K=1` 用例 |
| **唯一 `smoke`** | 每 Step、普通 PR、Mac 本地显式 `smoke`、CI `jobs.test`（含 IG Linux） | **原硬上限 `120s`**，日常目标 `≤ 60s`（基础套件优化目标 `20s`） | 以 [`scripts/smoke.sh`](scripts/smoke.sh) 为唯一入口：静态构建 + `help` + `go vet ./...` + 14 个 `internal/*` 纯 review 包 + `./skills/mdf`（仅 `base`）+ 6 个混合包正向锚定 review 范围及 19 个 `internal/*` 包 `-race`；不跑非 review 矩阵、性能或全仓双覆盖 |
| **常规 `release`** | 普通 Wave 收尾、普通候选验收 | **单阶段参考目标 `≤ 250s`**（独立计单阶段耗时，**绝不冒充原 `500s` 连续全量口径提速**） | 单次预构建 4 平台静态包（`-dist.write-bundle="$BUNDLE_DIR"` + `MDF_DIST_PREBUILT_DIR` / `MDF_DIST_WANT_REVISION` 防伪复用）、macOS/Linux `boot.sh` 冷启动（Windows 经 WSL 2 Linux 用户态复用）、`MDF_TEST_TIER=release` 全仓功能/三端/迁移/发版（含 `TestReleaseWorkflowContract`）/`#103` 全量回归、全仓 `MDF_TEST_TIER=release CGO_ENABLED=1 go test -race -count=1 -timeout=120s ./...`、独立 Line/Branch 双覆盖（持续优化目标各 `≥ 95%`）**+ §2.3 的 3 项无插桩哨兵** |
| **独立 `perf` / 完整 `full`** | 广域底座改动、重大版本候选、维护者显式要求、活跃周首次合适候选 | • **独立 `perf`**：单阶段独立计时，不冒充连续全量<br>• **完整 `full`**：**通知指标 `500s`**（单外层秒表连续计全量；`wall_verdict` 与 `test_exit` 独立记录，超 `500s` 时保留原目标、实测耗时、`UNMET` 与明显通知并继续，不作硬阻断、不要求豁免；真实测试/采集失败仍判失败） | • **独立 `perf`**：独占空闲窗口串行无插桩跑全量 6 项仓内 `MDF_PERF_10K=1` 用例（及仓外验收套件扩展采样项），保留全部原样本与断言<br>• **完整 `full`**：连续执行 `release` 主流程（跳过 3 项哨兵，零重复）+ 完整无插桩 `perf`（覆盖率持续优化目标同常规 `release`） |

- **覆盖率、通知指标与硬上限隔离**：覆盖率目标与完整连续 `full` 的 `500s` 均为通知指标，未达标时保留原目标、实测数字、`UNMET` 与明显通知并继续（不作硬阻断、不要求豁免）；整套外部 wall time 原硬上限仅保留 `smoke`（`120s`）与既有 `-timeout` 防挂死（及产品自身对目标仓的 `coverage_targets` 等规则）。严禁删减覆盖、放松断言、抬高目标或吞掉真实测试/采集错误，也不得隐瞒 `UNMET` 或仅凭 `exit=0` 省略耗时结论。常规 `release` 与独立 `perf` 的单阶段耗时与连续 `full` 物理隔离，禁止将分开跑的单阶段耗时或未经实测的分段相加估算冒充单秒表连续 `full` 总耗时。
- **同次 `full` 去重与追加 `perf` 取舍**：计划跑全量时直接执行一次完整 `full`（跳过常规 `release` 的 3 项哨兵，零重复采样、零状态机或回执锁）。若同提交（干净同 `HEAD`）已完成通过的常规 `release` 后需追加完整 `perf`，仅复用已严格核验的 4 平台预构建包与 `tier-release` 行为结果（免重跑常规主流程），无插桩采样段仍须整批连续独占实跑全部采样项、不拼凑局部哨兵旧日志；若常规 `release` 已失败，严禁作通过前置或覆写原失败记录。

### 2.3 仓内无插桩性能命令与常规 `release` 哨兵边界

仓内仅包含以下 6 项 `MDF_PERF_10K=1` Go 无插桩性能测试；外层单秒表分模式驱动及额外扩展采样项（`status`、`pr --dry-run` 收口预检、升级 `small/large`、多路径 `paths:` 投影）均**位于仓外验收套件，不在仓内**。

```bash
# 须在独占空闲窗口串行无插桩执行（禁附带 -race 或 -cover*；可选设 MDF_PERF_BIN 复用预构建静态二进制）
CGO_ENABLED=0 MDF_PERF_10K=1 go test -count=1 -timeout=300s -v -run '^<TestName>$' ./<pkg>
```

| 仓内包路径与测试函数名 | 所属档位 | 真实硬断言与 `MDF_PERF_BIN` 消费 | 覆盖边界与局限 |
| --- | :---: | --- | --- |
| `./internal/release`<br>`TestPerfRenderReleaseNotes` | 哨兵 1 | `n=20`，仅硬断言 `avg <= 10ms`（`p95 < 2ms` 仅日志观测）；**不消费 `MDF_PERF_BIN`** | 纯内存模板渲染，无磁盘/Git/子进程，仅防渲染灾难性退化 |
| `./internal/factindex`<br>`TestPerfBuild10k360DocsInMemoryUnder10ms` | 哨兵 2 | `n=50`，双平台硬断言 `p95 < 10ms`；**不消费 `MDF_PERF_BIN`** | 仅测纯内存 `memReader`；**磁盘 `HotIdx`（`FSBlobReader < 10ms`）位于 `./internal/check`，不在本哨兵** |
| `./internal/review`<br>`TestPerf10kHotCRPackP95` | 哨兵 3 | `2×100` 样本，**唯一消费 `MDF_PERF_BIN`（未传时自建静态二进制）与真实 10k 热仓的哨兵**；硬断言 `100 vs 10k` `git=6`、`#103` 零写入及两项脏仓 `cr` 双平台 `p95 < 50ms` | 仅测脏仓 `cr`；不测干净仓 `cr`、`racy > 0` 或 `config.yaml` 变更；macOS 贴 `50ms` 线较敏感 |
| `./internal/check`<br>`TestPerf10k360DocsCheckAndStatusP95` | 定向 / `perf` / `full` | 消费 `MDF_PERF_BIN`；双平台硬断言磁盘 `HotIdx`（`FSBlobReader < 10ms`），Linux 硬断言 8 项 CLI 预算（`30ms`/`50ms`），macOS 如实输出 `PASS`/`UNMET` | 常规 `release` 未覆盖；含干净/脏仓 `status`/`check`/`--full`/`validate` |
| `./internal/fact`<br>`TestPerf10k360DocsFactAuditP95` | 定向 / `perf` / `full` | 消费 `MDF_PERF_BIN`（私有临时仓，不共享 `MDF_PERF_10K_REPO`）；Linux 硬断言 `A1..B2Q` 11 项预算（`20ms`/`50ms`），macOS 如实输出 `PASS`/`UNMET` | 常规 `release` 未覆盖；覆盖 10k/360 文档 `fa` 审计热路径 |
| `./internal/gitprobe`<br>`TestPerf10kHotProbeP95` | 定向 / `perf` / `full` | 消费 `MDF_PERF_BIN`；硬断言 Git 调用计数（干净 `4` / 脏仓 `5`）与零写入，日志记录 `Probe < 15ms`、`CLI < 30ms` 的 `PASS`/`UNMET` | 常规 `release` 未覆盖；覆盖 10k 热仓两波探针与外部 `status` |

- **常规 `release` 盲区披露**：3 项哨兵零缩样本、零改阈值，但**不覆盖**磁盘 `HotIdx`、`gitprobe` 10k 延迟、`check`/`--full`/`validate`、`fact`/`fa`，也不覆盖仓外验收套件的 `status`、`pr --dry-run` 收口预检、升级 `small/large` 与多路径 `paths:`，须由 §2.4 定向与 `full` 补齐。

### 2.4 按影响范围自主选测与兜底规则

Agent 按真实调用链自主选测（零守护/扫描器、零状态锁、零新增 cron、零模块数量门槛）：

| 类别 | 改动范围 | 必选执行范围 |
| --- | --- | --- |
| **A. 文档与仓库规程** | • 硬隔离文档：`docs/**`、`CHANGELOG.md`、`changes/**`、通用 `AGENTS.md`<br>• 根未认领维护文件：`PROJECT.md`、`scripts/smoke.sh`、`.github/workflows/ci.yml`（`.github/workflows/release.yml` 属 `dist` `extra_inputs`） | • 硬隔离文档：`mdf check`（`mdf verify` `0ms` 空集），零 `perf`<br>• 根未认领文件：`mdf check` + `sh scripts/smoke.sh all` + 自举 `mdf verify`（`ConservativeAll`），零 `perf` |
| **B. 非热路径垂直业务** | `internal/forge/{github,gitlab,feishu}` 远端 API、`internal/workitem` 流转、`internal/pr` **纯远端 API/轮询/合入校验（不含本地 `cmd/mdf/cmd_pr.go`、`cmd/mdf/provider.go` 预检）**、`internal/importv3` 迁移 | 日常/PR：`quick` + `smoke`；候选验收：常规 `release` |
| **C. 局部性能敏感路径与采样资产** | • `cmd/mdf/cmd_cr.go`、`internal/review/{diff,review,snapshot}.go` → 仓内 `TestPerf10kHotCRPackP95`（触及干净仓 `cr` 分支时并跑仓外收口与多路径扩展项）<br>• `internal/factindex`、`internal/check`、磁盘 `FSBlobReader` → 仓内 `TestPerfBuild10k360DocsInMemoryUnder10ms` + `TestPerf10k360DocsCheckAndStatusP95`<br>• `internal/fact` / `fa` → 仓内 `TestPerf10k360DocsFactAuditP95`（涉多路径时并跑仓外多路径扩展项）<br>• `internal/release` 渲染 → 仓内 `TestPerfRenderReleaseNotes`<br>• `cmd/mdf/cmd_pr.go`、`cmd/mdf/provider.go`（`pr --dry-run` 本地预检）→ 仓外验收套件收口/`pr` 扩展项<br>• `internal/dist` 薄入口/Pin 或升级隔离路径 → 仓外验收套件升级 `small/large` 扩展项（涉 `check` 加跑 `TestPerf10k360DocsCheckAndStatusP95`）<br>• `internal/config`、`internal/scope` 的 `paths:` 投影 → 仓外验收套件多路径扩展项<br>• `internal/route` `ModeStatus`、`cmd/mdf/cmd_status.go` → 仓外验收套件 `status` 扩展项（改收口/`pr` 路由单跑收口/`pr` 扩展项，不混绑）<br>• 其他改变本地 Git 调用数、探针封装或缓存命中的路径 → 对应命令无插桩采样项<br>• `*_perf_test.go`（或仓外采样/统计/审计脚本）→ 实跑受影响采样项与下游审计（改公共采样/统计/审计基础脚本跑完整 `perf`），核验无 `no tests to run` / `(cached)` / 非预期 `SKIP` 且断言保真 | 日常/PR 在 `smoke` 外，于独占空闲窗口无插桩串行加跑对应项（`-count=1`，禁并跑）；候选验收跑常规 `release` 并补齐未覆盖的敏感定向项（必要时直接升 `full`） |
| **D. 广域底座 / 重大版 / 显式 / 活跃周基准** | • 广域底座：`internal/gitprobe` 两波探针（如 `probe.go`）、`cmd/mdf` 全局启动、`go.mod` 工具链升级<br>• 重大版本候选、维护者显式要求全量<br>• 活跃周首次合适候选：有业务代码合入的 ISO 周首个合适候选（以当周已有完整 `full` 或常规 `release` + 完整 `perf` 报告/PR 记录为唯一去重锚点；已有则免跑，空周不跑） | 直接执行一次完整 `full` |

- **保守兜底**：Step/PR 期无法排除局部热路径影响时，在 `smoke` 外独占加跑改动包 `TestPerf*`（无直接对应则跑 3 项哨兵）；候选验收期触及 `Layer 0/1` 共享底座且无法排除热路径影响时，直接执行完整 `full`。

## 3. Line 与 Branch 覆盖率独立实测规程

严禁以 Go 原生 `go tool cover -func` 的 `(statements)` 冒充 Line 或 Branch 覆盖率。Line 与 Branch 共用基于 Go import path 的全仓生产包列表（排除 `_test.go` 专用包 `internal/testutil`，零 `pwd` 依赖）：

```bash
set -eo pipefail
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

# 0) Prebuild 4-platform bundle once for release-tier reuse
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

- `.github/workflows/ci.yml` 的 `test` job 覆盖 `push`（`master`、`release/**`、`support/**`）与 `pull_request`（`v4`、`master`、`support/**`，含 Draft）。`v4` 由 GitHub Branch protection 要求 PR 和最新基线上的 GitHub Actions `test`，合入后不重复触发。
- 普通 PR 完整执行 `smoke`。同仓 `release/v<semver> → v4` 归档 PR 仅在 GitHub Release 已发布、tag 解引用等于 PR head、当前基线与合并预览父提交匹配、预览 tree 等于 head 且仅变更对应版本归档时，才可复用该分支该 SHA 的 `ci.yml` push 成功 `test`。仍由 `test` 输出原 run 链接，缺证据或查询失败时完整执行。定向回归用 `bash scripts/test-ci-archive.sh`。
- 演进期 `auto-merge` job 仅在 `needs: [test]` 通过、`base == v4`、非 Draft、同仓 Owner 时，以精确 `head.sha` 执行 `merge_method=merge`（禁用 rebase/squash/ff-only）。
- 当 PR 触及 `.github/workflows/*`（含重命名迁入或迁出）时，`auto-merge` 会打印指引并 `exit 0` 安全跳过，由维护者凭 `workflow` scope 手动执行 `gh pr merge <PR> --merge`。
- `skills/mdf/SKILL.md` 5 章节已完整内嵌且受 `< 30 KiB` 硬限约束。

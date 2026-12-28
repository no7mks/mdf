# Mars Development Flow（MDF v4 · Go Core）

MDF v4 是面向 Git 仓库的高性能被动辅助型开发与文档交付内核（Go `CGO_ENABLED=0` 单静态二进制）。它以确定性探针计算真实业务缺口，把意图理解、编码与对抗审查交还给宿主 Agent 与人类 Owner。

## 核心架构特征

- **单静态二进制**：纯 Go 标准库实现，`CGO_ENABLED=0` 零外部依赖、零动态库开销。
- **被动探针原则**：CLI 永不启动外部 Agent 进程，也不托管模型 API 凭据；仅在输出中附带只读 `dispatch_hint`。
- **两波 `O(1)` 只读 Git 探针**：全程 `--no-optional-locks` 零 `.git` 写入，常规路径 `<= 5` 次、全组合极值 `<= 8` 次，`1→1,000` 受管文件调用数恒定。
- **编译期资源内嵌**：宿主技能契约 `skills/mdf/SKILL.md` 与 `skills/mdf/agents/openai.yaml` 通过同目录 `//go:embed` 编译内嵌，并硬约束 `len(SkillMD) < 30 KB`。
- **严格 5 层无环包架构**：`Layer 0 → Layer 4` 单向依赖，分文件命令自注册支撑并行演进。
- **精确契约与零副作用**：所有拒绝路径返回稳定机器错误码 `errcode.Code` 且不写入任何仓库文件或 `.git/**` 状态。

## 快速开始与常用命令

从源码静态构建至仓外临时目录并检视当前仓库状态：

```bash
OUT="$(mktemp -d)"
CGO_ENABLED=0 go build -o "$OUT/mdf" ./cmd/mdf
"$OUT/mdf" help
"$OUT/mdf" status
"$OUT/mdf" status --against v4
```

| 命令 | 说明 |
| --- | --- |
| `mdf` / `mdf help` / `mdf -h` / `mdf --help` | 输出分组命令目录与基本用法 |
| `mdf help <command>` | 输出指定已注册命令的详细用法 |
| `mdf status [--against <ref>]` | 以只读探针输出当前仓库分支分类、基线拓扑与工作树/提交树各域待检范围（JSON） |
| `mdf check [--full\|--strict] [--against <ref>]` | 执行纯 Go 确定性静态检查（默认分支增量范围，空集 `0ms` 直通；`--full`/`--strict` 校验全仓 7 类不变式） |
| `mdf validate [--against <ref>]` | `mdf check --full` 的顶层别名，执行全仓确定性静态检查 |
| `mdf fa` / `mdf fact-audit` | 执行双视图增量事实审阅（`--against <ref>` 只读旁路、`--quick` 确定性快检、`--record-clean` 闭合落账、`--candidate <worktree\|head>`） |
| `mdf fu` / `mdf fact-update` | 准备事实文档更新计划、修订后局部复核（`--verify`）或仅闭合受影响 `check + fa`（`--close`，零触发无关 `verify`/`cr`） |
| `mdf consolidate` | 在交付分支幂等生成或校验日常变更片段 `changes/unreleased/<slug>.md`（`--summary`/`--category`/`--issue`/`--breaking`/`--dry-run`/`--check`） |
| `mdf next` / `mdf deliver` | 按唯一只读 `route.Evaluate()` 单步或循环推进交付流（支持 `--once`/`--until`/`--yolo`/`--sudo`/`--hypothesis` 及三轮无进展止损） |
| `mdf pr` / `mdf pr watch` | 在 `H` 门禁与末次 `check` 通过后非强制推支并创建/更新 PR（支持 `--dry-run`/`--draft`/`--wait-merge`），或零 Token 盯盘 CI/评论 |
| `mdf merge` | 在 `H` 门禁通过后执行本地 `--no-ff` 合入（`merge_mode: local`）或经 6 项身份与 `!Draft` 校验的远端 PR 合并（`merge_mode: pr`） |
| `mdf close-out` | 确证远端或本地已合入后零业务重跑安全清理交付 worktree、本地/远端分支与本地缓存（支持树内保留状态与外部 `--branch` 续办） |
| `mdf init [--plan] [--unpinned \| --version <ver\|ref> [--checksums-sha256 <sum>]] [--with-ci] [--source-repo <repo>]` | 在目标仓初始化无 pin 配置或对称锁定的薄入口（`boot.sh`、`SKILL.md`、`openai.yaml` 及可选 `mdf-ci.yml`）；`--plan` 可自动解析官方最新稳定 Release 或指定源码 ref 并输出 `followup_command` |
| `mdf upgrade [--plan] [--version <ver\|ref>] [--checksums-sha256 <sum>] [--with-ci] [--source-repo <repo>]` | `--plan` 集中解析唯一目标、核验源码树并输出固定 `followup_command`；确认摘要后原子升级锁定版本与薄入口（默认保留 `mdf-ci.yml` 仅触发轻量增量 `check`，异常回滚保旧） |

## 安装、v3 一次性迁移与 `$mdf upgrade` 升级

- **平台支持（macOS / Linux 四包；Windows 仅支持 WSL）**：官方发布固定提供 macOS 与 Linux（`amd64`/`arm64`）4 个静态二进制包（不支持原生 Windows）。Windows 用户请在 WSL 内使用 Linux Git、Agent、`sh .agents/skills/mdf/boot.sh` 与 Linux 版 `mdf-linux-{amd64,arm64}`。
- **已接入 v4 的仓库（克隆即用，日常零轮询）**：克隆业务仓后直接使用 `$mdf <command>`；macOS、Linux 与 Windows WSL 统一通过薄入口 `sh .agents/skills/mdf/boot.sh` 首次自动完成二级 SHA-256（或固定 40 位源码 SHA）核验入缓存 `~/.cache/mdf`，日常仅运行仓内已锁定版本。
- **全新仓库首次接入 v4（首次获取二进制须先核验后运行）**：
  - **正式发版后（发布轨，目标机器免 Go、免 Python）**：从 `https://github.com/no7mks/mdf/releases/latest` 获取 `checksums.txt`（核对官方发布独立可信 SHA-256）与对应平台 `mdf-{darwin,linux}-{amd64,arm64}`（WSL 直接使用 Linux 版），在本机校验二进制 SHA-256 通过后再赋权运行；执行 `./mdf init --plan`（或指定 `--version <ver>`；自定义 `--release-base-url` 缺稳定版元数据时须显式传 `--version`）解析唯一目标与同源 `candidate_checksums_sha256`（不自行构成独立信任），核对确认后将返回的 `followup_args` 原样交给同一已核验 binary 执行（不假设全局 `mdf`，不重猜 `latest`，可选 `--with-ci`）。
  - **未切 `master` / 无正式 Release 显式试用期（源码轨，需 `git` + `go >= 1.23`）**：未显式请求试用时不自动切 `v4`；显式试用时检出 `https://github.com/no7mks/mdf.git` 的 `v4` 分支精确 40 位 `SHA` 并以 `CGO_ENABLED=0 go build` 构建临时 `mdf`，运行 `./mdf init --plan --source-repo https://github.com/no7mks/mdf.git --version v4`（或传 40 位 `SHA`）核验 v4 源码树并获得固定 `followup_args`，确认后原样交给同一已核验 binary 执行落盘（离线可用 `--source-repo /path/to/mdf.git` 或 `MDF_RELEASE_BASE_URL=file:///path/to/bundle`）。
- **已有非 v3 存量仓接入（3 步）**：
  1. **初始化**：裸 `init` 会报错退出；运行 `./mdf init --unpinned` 或按上款 `./mdf init --plan` 确认后将返回的 `followup_args` 原样交给同一已核验 binary 完成配置与可选薄入口落盘。
  2. **声明模块**：在 `.mdf/config.yaml` 中补充 `source_roots`、`fact_roots` 与 `modules`（含 `path`/`paths`、`test_cmd` 与 `docs`）。
  3. **检查**：运行 `check --full` 与 `verify --plan`（经同一 binary 或 `sh .agents/skills/mdf/boot.sh`）确认全仓静态检查与增量验证范围就绪。
- **既有 v3 仓库一次性迁移（`init --from-v3`）**：
  - 存量未改旧 v3 客户端锁死在本地 `.mdf/cache/mdf-core/<rev>`，首次既不会自动读到远端新规则，对 v4 源运行旧 `mdf_launcher.py upgrade --expected-commit` 也会在 `upgrade_missing_skill` 处零副作用拒绝并保旧停止（旧入口不会自动恢复或自动转入迁移）；已升级至含跨代探测补丁的 v3 仓在运行 `$mdf upgrade` 时会先锁定目标 `SHA`、核验 v4 证据并单跳只读读取目标版指引转入迁移预览。
  - 每仓仅需 1 人按上款获取先核验的 v4 `mdf`，运行 `./mdf init --from-v3 [--repo <owner/repo>]`（默认离线预览；显式传 `--plan`、`--version <ver>`、`--source-repo <repo>` 或 `--release-base-url <url>` 时同源解析并返回 `followup_args`），核对摘要与工作项分类确认后将 `followup_args` 原样交给同一已核验 binary（保留 `--source-repo`/`--release-base-url`/`--repo` 等来源与授权参数），同参重跑验证 `noop: true` 并跑 `sh .agents/skills/mdf/boot.sh check --full` 后合入 `trunk`，其余协作者 `git pull` 即完成切换。
- **后续常规升级（`$mdf upgrade`）与离线/回退**：
  - **新版（支持 `--plan` 自动解析与 `followup_args`）**：运行 `sh .agents/skills/mdf/boot.sh upgrade --plan`（源码轨加 `--source-repo <repo>`）集中解析唯一目标、核验源码树并输出同源候选摘要与 `followup_args`；对该锁定目标单跳只读读取一次 `skills/mdf/SKILL.md` 升级指引（禁递归跳转、严禁执行未核验远端脚本），经独立可信摘要核对或用户确认后将 `followup_args` 原样交给同一已核验 binary 或 `sh .agents/skills/mdf/boot.sh`（不假设全局 `mdf`，不重猜 `latest`，失败自动回滚保旧，多版本缓存槽位并存支持 `git revert` 快速回退）。
  - **旧版（无自动解析与 `followup_args`）**：用固定 SemVer 或已核验完整 40 位 SHA 显式运行 `sh .agents/skills/mdf/boot.sh upgrade --plan --version <ver|40-hex>`（或同一已核验 binary），单跳核对目标版指引并确认摘要后，使用同一来源、同一版本和 `--checksums-sha256 <sum>` 执行升级。

## 文档导航

- [AGENTS.md](AGENTS.md)：本仓 Agent 工作守则、Git/PR 红线与 `#103` 测试契约。
- [PROJECT.md](PROJECT.md)：构建命令、基础检查、四档测试与覆盖率规程。
- [GLOSSARY.md](GLOSSARY.md)：MDF v4 领域术语表。
- [docs/system/overview.md](docs/system/overview.md)：5 层无环 Go 包架构与已落位模块索引。
- [CHANGELOG.md](CHANGELOG.md)：版本变更记录。

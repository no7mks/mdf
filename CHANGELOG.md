# Changelog

## Unreleased

## [v4.1.0] - 2026-12-30

### Added

- 支持项目级被动 hook 规则提示（`hooks.post_start` 与 `hooks.pre_finish`）：`start`、`start release` 与新建工作树的 `fix` 在建树后通过 `dispatch_hint` 下发 `post_start` 规则路径与工作树路径；有业务改动且未合入时，交付与直调写命令（`pr`/`merge`/`publish`）在写前停靠 `awaiting_agent` 并返回无状态的 `--pre-finish-handled` 续办参数；`check` 校验规则文件有效性，`init --from-v3` 仅迁移合法的 `rule` 类型 hook 并披露其余未映射项。
- 支持已声明的发版验收与候选人工确认：新增项目级与模块级 `coverage_targets`、`verification.release` 与 `modules.<name>.release` 配置，以及 `mdf verify --release [--if-declared]` 和 `--confirm-manual`。按当前 suite 独立解析执行范围、覆盖率指标（支持原生 JSON、LCOV `BRF/BRH/FNF/FNH` 与 Cobertura 分支指标）与阈值（严禁以 Go `statements` 顶替 `lines`/`branches`/`functions`）；人工验收按精确提交与 Playbook 内容绑定确认，主线、维护线与无头 CI 流程统一复用，且拒绝以 `--sudo` 跳过人工确认或维护线发布。
- `mdf verify` 新增可选 `--timeout <duration>`（默认无硬限）：超时明确判定为 `command_timeout` 并禁写绿灯缓存；Unix 下以独立进程组运行命令并在取消或 `SIGINT`/`SIGTERM` 时回收整个进程组。
- 支持阶段分离的 `design_rules` 配置与按范围下发规则上下文：`design` / `design --review` 仅下发适用的 `design_rules` 路径与 `trust_boundaries`（不含正文）；`cr` 按当前增量范围及可读条件提供已入摘要的审查规则正文（`design_rules` 不进入代码审查规则摘要或默认验证）；`implement` 补充多路径模块的完整 `paths` 列表；`clarify` 在非 Git 目录且未指定 `--against` 时返回 `standalone: true` 只读提示。

### Changed

- 集中解析唯一升级与初始化目标：`mdf init --plan`、`mdf upgrade --plan` 与显式目标的 `mdf init --from-v3` 统一解析版本、轨道、候选摘要与后续执行参数（`followup_args`/`followup_command`）；发布轨默认读取官方最新稳定版，源码轨只读解析为唯一 40 位 SHA 并校验仓库结构；执行态严格复用已确认的固定目标，不重新猜测 `latest` 或分支引用。同步精简文档与内嵌技能说明，明确原样消费 `followup_args`（不假设全局 `mdf`）。
- 在 `next`、`deliver` 与 `pr watch` 的待确认交付动作中拆分后续命令输出：需要用户确认的交付写动作（`pr`/`merge`/`publish`/`close-out`/`consolidate`）单独放入 `confirmation_args`/`confirmation_command`（不自动附加 `--yolo`/`--sudo`/`--owner-confirmed`），在 `local` 模式、仓外或目标不一致时省略不可合法执行的远端写命令并改返提示说明；`followup_args`/`followup_command` 仅表示当前阶段续办命令（`upgrade --plan`、显式目标 `init --from-v3` 预览及直调 `pr`/`merge`/`publish` 的 `pre_finish` 续办中可包含写入命令或 `--apply`，`next`/`deliver` 首次 hook 交接保留显式 `--yolo`），执行前须核对命令、阶段与确认状态，确认预览或完成 hook 后再运行。
- 默认排除 `.agents/skills/` 下未纳管第三方 Agent Skill 的 Markdown 出链检查，保留显式纳管文档、项目入链与删标题反查、独立 `tracks:`、代码脚本及 MDF 受管薄入口与对称 Pin 校验。
- 加速单次 `fa`、`fu`、`check` 与 `pr --dry-run`：配置稳定且仅发生原地常规文件修改时复用树分类索引，无 Markdown 变更时复用解析边，并在分支 `check` 中并发预取基线 Markdown（保持原有检查边界与错误优先级）。
- 并发重叠 `mdf pr` 最终检查阶段：对普通且存在差异的分支，在守卫下并行执行只读本地落点核验与 Candidate H 计算；命中 `already_merged` 短路时直接中止文档读取与额外 Git 调用，`--dry-run` 与未获写授权的本地预检拒绝路径保持全树零副作用（正式调用仍可按原逻辑先记录已授权的 `--sudo` 跳过项或刷新基线）。
- [运维] 维护性说明（仅影响 MDF 自身仓库研发）：调整 MDF 本仓自测覆盖率目标与完整连续 `full` 的 `500s` 为仅通知指标（未达标保留原始 `UNMET` 记录并继续，不放宽真实执行失败、其他硬门槛或目标项目自身阈值）。

### Fixed

- 识别退出码为 `0` 但包含有效 JUnit XML 明确失败的测试结果并覆写旧绿灯；统一 `verify`、`status`、`next`、`deliver`、`pr`、`merge` 的必测集合与空 diff 处理，区分旧缓存缺采集与已确认 `skipped`/`missing`/`failed`；Go 同名测试按完整包身份消歧，并保留测试名含 `::` 的字面精确匹配。
- 拆离 `lint_cmd` 与 `build_cmd` 独立执行并支持顶层 `verification` 整仓覆写（整仓步骤单次执行、严格失效与缓存隔离）；`external_state: true` 在新交付中不复用旧绿灯，但同次交付内可复用本候选刚实跑的结果。`init --from-v3` 同步解析顶层与模块级命令、覆盖率目标及报告环境变量映射，并在运行期清除继承的 `MDF_REPORT_DIR`。
- 优化验证失败诊断与按包精准复跑：仅在失败输出被截断或未完整展示时写入仓外私有临时日志（`0o600`），由 `deliver`/`next` 摘要与只读 `status` 透传路径；对可可靠识别的简单 `go test` 单趟解析 Go JSON 保留可读输出并按失败包精准复跑（无法可靠识别时保守回退原命令），诊断复跑通过不授予完整绿灯。
- 修复发版验证缓存与跨槽保留问题：`--rerun-failed` 在退出 `0` 但 JUnit 明确失败时清除旧 `CovOnlyLow` 并防止被旧 fallback 绿灯掩盖；保护当前实际发布候选的未解决失败与最新覆盖率测量不被脏工作树或日常复跑抹掉；修复 `CheckRecordedTests` 只读日常缓存槽导致先跑 `verify --release --require-test` 后 `merge --dry-run` 误拒的问题；合并人工签署缓存的重复读取并统一按同提交与 Playbook 内容核验主 slug 与获准 fallback。
- 修复 GitLab MR 盯盘与发布检查漏检：合并可归属的 pipeline 与 commit statuses，按 `parent_ids` 仅保留同一源 HEAD 最新一代 merged-results/train pipeline，避免旧代或空 status 掩盖真实失败（不含响应未返回的 child pipeline 全扫）；按平台识别发布工作流（GitLab 识别根 `.gitlab-ci.yml`，读取失败显式阻断），并在 `publish` 与 `deliver --yolo` 中统一透传仓库与平台信息。
- 防止部分交付误关单并改进 PR 复审续办：在推送与平台写入前拦截最终 PR 标题/正文、合并消息及已有打开 PR 中的同仓自动关单指令（兼容 GitHub 与 GitLab 语法及多引用）；`pr watch` 输出活跃 `CHANGES_REQUESTED` 的 `active_review_ids` 并新增 `--handled-review <id>` 与 `--partial`，避免提前报绿或跳过未交接评论；统一在可达待办 `pre_finish` 的 partial 路径前置只读校验并透传认证失败，修复 `next --pre-finish-handled` 补完直达确认阶段时冗余返回 `followup_args` 的问题。
- 统一 Bug 必测项可逆编解码（保留完整文件限定与包身份；历史截断或歧义行 fail-closed 返回 `ERR_WORKITEM_BLOCKED`、原行及改写示例而不构造完整测试命令，仅在完整必测集合已解析但执行记录不满足时输出 `mdf verify --no-cache --require-test ...`）；仅在已识别唯一关联且 Forge 回读失败或未同步时 fail-closed 报错并提示 `mdf fix`（绑定缺失本身不一概拒绝），并在 `mdf fix` 中复用已合入短路与唯一引用原位恢复。
- 统一 `rfc`（`inspect`/`--record-review`/`--publish-round`/`--finalize`）的盲审进度计算与 `--reviewers` 校验，阻断同版正文实质漂移；公开写入路径（RFC 发布评论与改稿、远端 `jot` 与 `jot promote`）统一加强 Token、`Authorization` 与 URL 内嵌凭据脱敏并修复路径正则误伤；缺失平台上下文时统一提示 GitHub/GitLab/飞书与本地替代方案。
- `mdf squash` 在计算保护地板前按真实 push 优先级对同名上游执行单次有界非交互只读核对（离线或超时如实告警且不自动 fetch/rebase/force-push）；`mdf close-out`（PR 模式）复用既有 fetch 结果输出 `data.target_sync` 主干同步状态与安全同步提示。
- 修复指定 `--from-commit` 发版对账时绕过版本递增或切点防倒退校验的问题；多基线分叉按极大 merge-base 组准确判定可达 tag 优先级；识别 commit body 末尾标准 `BREAKING CHANGE:` / `BREAKING-CHANGE:` footer 并在净变更过滤后输出非阻断 `version_advice` 与告警（稳定版提示 `major`，`0.x` 明示 `minor` 为项目建议）。
- 完善旧版 `init --from-v3` 一次性迁移的幂等性、路径对照与重试契约：重跑时统一识别完整四键来源段并保留远端人工编辑与状态，区分远端已写入与写后回读确认，仅在本地与远端均零写入时返回 `noop`（跨仓未解决依赖仍阻塞，回读不完整按项标记待核）；按真实字段语义分别对照 `contracts`、`sourceset` 与 `extra_inputs`（排除迁移自产模板并披露 `budgets`/`logo`/`closeout.trivial_paths` 待适配项）；复用事实审计四层契约归属核验 `contracts` 与 `generated.source` 可达性，消除误报裁剪与漏报；preflight 阻断重试命令保留原始 `--repo` 参数并复用统一初始化参数构建。

## [v4.0.1] - 2026-12-28

### Changed

- 加快多模块仓库中的 `status`、`verify --plan` 和增量事实审计。配置改变时仍完整核对源码归属，文件移动时同时考虑新旧路径。（#165）
- `cr`、`fa` 和 `fu` 显式指定 `--candidate head` 时，跳过无关工作区文件的散列与未跟踪目录展开。默认工作区检查仍包含本地改动。（#166）
- MDF 仓库的 `v4` 分支在合入前运行 CI，合入后不再重复执行。已发布的归档 PR 仅在提交、内容和测试记录一致时复用结果，否则照常运行 smoke。（#163）

### Fixed

- 修复尚无新提交但有本地修改时误报已合入的问题。缺少本地缓存时，`close-out` 也会保护尚未发布的 release 分支和工作树。（#164）
- 修复 GitLab 按分支查找 MR 时，同名 fork 分支遮蔽本仓库 MR 的问题。（#164）
- 修复无效比较基准导致的漏检。`check`、`verify`、`fa` 和 `fu` 显式指定不存在或没有共同祖先的 `--against` 目标时，返回 `ERR_TARGET_NOT_FOUND`。（#164）
- 修复增量复审要求审查却没有可用路径的问题。无关模块的局部规则不再使当前审查失效，历史未解决问题、交互契约变化和规则删除会提供对应路径。（#164）
- 正确识别用尖括号包裹、含空格的 Markdown 链接。统一状态展示和事实索引对测试文件、生成文件及显式模块文档的分类。（#164）
- 修复 MDF 的 GitHub Release 发布步骤在未检出仓库的目录中无法定位目标仓库的问题。（#162）

## [v4.0.0] - 2026-12-27

### Added

- 纯 Go 单静态核心与只读状态探针：重写为纯 Go 标准库单静态二进制（零 CGO、零外部运行依赖），提供被动 JSON 输出协议与 `help`、`status` 命令；通过只读 Git 探针构造基线、已提交与工作树三视图（零 `.git` 写入），并以无锁原子分段存储保存交付状态。
- 工作项流转与 RFC 盲审（`jot` / `rfc` / `prp` / `tree` / `fix`）：统一 `[Jot]`、`[Bug]`、`[RFC vN]`、`[FINAL]` 四类唯一左前缀，支持本机私有随手记（`jot --local`）与同号原位升格、多评审独立盲审脱敏回填与全票定稿、活跃依赖树与就绪视图（`tree` / `next?`）、Bug 回归必测核验（`Regression:` / `--require-test`）及分片交付防误关收口（`--partial`）。
- 本地 Worktree 与被动开发协作（`start` / `to` / `clarify` / `design` / `implement` / `squash`）：支持普通仓、linked worktree 与 bare 仓的同级独立交付树管理及常驻 detached `deploy` 工作树；开发命令只读输出 `dispatch_hint`；提供不依赖 `git rebase` 的安全线性尾段整理（`squash`）与保护私密文件的安全清树。
- 三层双向索引与确定性静态检查（`check` / `validate`）：构建代码与文档双向索引并排除围栏代码块干扰，支持分支增量检查（隔离历史旧账）与全仓 7 类规则校验（配置引用、死链与 HTML 锚点、CHANGELOG 格式、未归属源码、缺文档模块、空 `tracks`、孤儿事实页）及对称双端 Pin 核验。
- 增量模块验证（`verify`）：依据配置变更、外部契约与正反向 `depends_on` 依赖闭包按拓扑波次并发执行模块 `test_cmd` 与 `lint_cmd`，支持 `extra_inputs` 局部重算、覆盖率报告完整性校验及 JUnit 失败用例精准复跑（`--rerun-failed`，仅用于定位复测，不冒充完整套件通过）。
- 增量对抗代码审查（`cr` / `code-review`）：基于内容寻址 `code_digest` 隔离工作区与已提交视图，提供有界流式 diff 打包、模块拓扑均衡分组、静态契约边与 4 态 Finding（`open` / `resolved` / `deferred` / `disproved`）收敛门禁，并支持零写入只读旁路导出（`--read-only`）。
- 双视图增量事实审阅、更新与日常变更片段（`fa` / `fu` / `consolidate`）：按双视图索引与四级有序契约归属识别删除面与严格 1 跳依赖传播，支持多页模块减噪及修订后局部闭合（`fu --close` 仅重检受影响 `check + fa`，不连带触发无关 `verify` 或 `cr`），并提供 `changes/unreleased/<slug>.md` 幂等落盘。
- 单一只读交付路由与 PR/合并收口（`next` / `deliver` / `pr` / `merge` / `close-out`）：以统一只读路由串联交付全流程，支持 `--once`、`--until`、`--yolo`、单阶段 `--sudo` 显式跳过标记与同根因连续三轮无进展止损；支持零 Token `pr watch`、非强制推支、`local` `--no-ff` 与 `pr` 6 项身份核验合并，以及确证合入后零业务重跑的安全清理。
- 冻结切点发布、离线 HTML 版本说明与维护线（`start release` / `consolidate --release` / `consolidate --sync-tag` / `release-notes` / `publish`）：支持基于真实 Git 拓扑与 SemVer（或显式 `--from-commit`）的双基线对账与完整撤回排除、内置零外链离线暖纸 HTML 版本说明与 4 态交互式 QA 清单渲染自检、固定提交打 annotated SemVer tag，以及 `support/<M.m>` 补丁维护线与 `consolidate --sync-tag` 纯记录同步。
- 多平台适配（GitHub / GitLab / 飞书）：支持 GitHub（`gh api`）、GitLab（`glab api`，兼容 `gitlab.com`、多级子组与自建域名，写操作仅增量维护受控标签）及飞书文档工作项（通过 `.mdf/config.yaml` 配置 `feishu_space_uri` 并接入用户自备外部非 Agent 连接器或离线缓存同步）。
- 对称锁定薄入口、四平台分发与初始化升级指引（`init` / `upgrade`）：提供 macOS / Linux（`amd64` / `arm64`）4 平台静态构建与 `checksums.txt` 二级校验规范（不支持原生 Windows；Windows 通过 WSL 2 复用 Linux 版二进制、Linux Git 与 POSIX `boot.sh`）、完整 5 章节编译期嵌入式 `SKILL.md` 契约、3 文件受管薄入口（`SKILL.md`、`agents/openai.yaml`、`boot.sh`）、可选 `.github/workflows/mdf-ci.yml` 模板，以及首次接入与显式升级规程（日常零远端轮询；无薄入口首次获取须先核验 `checksums.txt` 与二进制摘要或源码轨锁定 40 位 SHA 构建后运行；`$mdf upgrade` 须先锁定单一目标版本、单跳只读读取目标版指引、核对 `upgrade --plan` 同源候选摘要与独立可信摘要或获用户确认后再写入，默认保留 `mdf-ci.yml`，异常自动回滚保旧，半边损坏可用已验 `mdf` 原位恢复）。
- 一次性旧版 v3 迁移入口（`init --from-v3`）：面向包含 `.mdf/manifest.yaml`（`schema_version: 3`）的旧版仓库，使用已核验 v4 `mdf` 执行（不走 `mdf_launcher.py`）；默认只读预览零写入（展示 `develop` 在途项、`trunk` 已落地项、`planning_only`、未映射项与 `check --full` 预检）；确认同一目标与摘要并显式传入 `--apply` 与 `--unpinned`（或 `--version` + `--checksums-sha256`）后，在快照回滚保护下按 `(repo_id, source_id)` 幂等导入活跃工作项、转换 `.mdf/config.yaml`（多 `sourceset` 精确映射为 `paths:`）与事实页 `tracks:`、移除 `mdf_entry.py` 并保留其余原件与历史 Git tag，支持同参重跑验证 `noop: true`。
- MDF 自身仓库四档测试分层、哨兵边界与按影响自主选测规程（`scripts/smoke.sh`、`PROJECT.md`、`AGENTS.md`）：仅针对 MDF 自身仓库研发与验证（不改变目标业务仓 `mdf verify` 与裸 `go test` 原生语义），拆分 `quick`（按改动定向自测）、唯一 `smoke`（`scripts/smoke.sh` 单源入口，自动隔离环境变量并对整包零命中报错，由本地日常与 CI `jobs.test` 共用，覆盖 14 个纯 review `internal/*` 包、`./skills/mdf` 与 6 个混合包 review 用例及对应 19 个 `internal/*` 包 `-race`）、常规 `release`（单次预构建 4 平台静态包与 macOS/Linux `boot.sh` 冷启动——Windows 通过 WSL 2 复用 Linux 用户态——全仓 `MDF_TEST_TIER=release` 功能/多平台/迁移/发版回归、全仓 `-race`、独立 Line/Branch 双覆盖及 3 项无插桩哨兵，并明示哨兵盲区）与独立 `perf` / 完整 `full`（独占空闲窗口串行无插桩覆盖全部 6 项仓内 `MDF_PERF_10K=1` 用例与扩展采样，完整 `full` 跳过哨兵零重复且外层耗时判定与退出码严格独立），配套按调用链影响范围自主选测规则。

### Changed

- 被动探针与硬隔离边界：CLI 永不启动外部 Agent 进程或托管模型 API 凭据，仅输出确定性探针结果与只读 `dispatch_hint`；待检业务义务为空时直接跳过，普通文档、`changes/**`、`CHANGELOG.md`、通用 `AGENTS.md` 与受管薄入口默认排除在应用 `verify` 与业务 `code_digest` 之外。
- 无锁缓存与净 diff 缺口重算：以按净 diff 重算缺口替代过程回执锁与本地文件锁，面对手改、整理提交或缓存缺失可直接原位续办；所有拒绝与错误路径返回精确机器错误码、标准输出为空且不对工作树或 `.git/**` 产生写入副作用。
- 旧版 v3 客户端行为区分、迁移定位与已知局限：日常 v4 命令不含旧版 v3 运行期兼容分支，旧版客户端不具备自动跨代升级能力；存量未改旧版 v3 客户端锁死在本地 `.mdf/cache/mdf-core/<rev>`，既不会自动拉取远端新规则，面对 v4 源运行旧 `mdf_launcher.py upgrade --expected-commit` 也会在 `upgrade_missing_skill` 处零副作用拒绝并保旧停止（绝不会自动恢复或自动跨代迁移）；已获跨代探测新指令的 v3 仓在运行 `$mdf upgrade` 时会先锁定目标 `SHA`、核验 v4 证据并单跳只读读取目标版指引转入 `init --from-v3` 只读预览，仍须维护者核验确认后显式执行 `--apply`；同时 `init --from-v3` 不自动改写历史断链、归档格式或非受管脚本，旧版 `region`/`keys` 细粒度证据可能放宽为文件级 `tracks:`，已移除测试链接与既有无关 `check` 问题以 `check_full_ready=false` 如实披露并需人工收尾。
- 本地 Git 审查预热、PR 预检并发与测试快照优化：在 `gitprobe` Wave 2 阶段通过 `OnBeforeWave2Hash` 钩子按条件预启动 `git cat-file --batch`（`PrewarmedBatchReader`）并预加载只读审查状态以缩短 `cr` 热路径；将 `pr` 维护线回流检查拆分为元数据与 Git 检查并与单请求合并解析的 `resolveDeliveryClients` 并发执行（零跨请求缓存、保持错误码优先级不变）；在测试辅助快照中对大目录按有界并发计算 SHA-256 并补充 `#103` 成对负例回归测试。

### Removed

- 移除旧版 Python v3 运行时与脚本资产：清理旧版 Python 核心（`mdf.py` 与 `mdf_core`）、旧版运行期文档、旧版测试与旧部署脚本，全面切换至 Go 单静态核心。

### Security

- 二级 SHA-256 对称 Pin、首次获取先验后行与安全边界防护：受管目标仓通过 `.mdf/config.yaml` 与 `boot.sh` 顶部唯一锚点实施对称锁定，冷启动依次校验 `checksums.txt` 与平台二进制摘要，失配或半边篡改时直接拒绝且绝不回退执行 `PATH` 中未校验版本；`init --plan` / `upgrade --plan` 输出的候选摘要仅来自当前配置源、不自行构成独立信任，升级时未知目标不猜分支、不递归跳转且严禁执行未核验远端脚本；文件读取拦截仓外越界与符号链接逃逸，工作树清理默认保护 `.env*`、`*.key`、`*.pem`、`id_*` 等私密文件。

# MDF v4 系统架构总览

本页为维护者提供 MDF v4（Go Core）的 5 层严格无环包架构（DAG）路由与当前已落位模块索引。

## 5 层严格无环 Go 包 DAG

依存方向严格自上而下（高层仅可依赖低层，禁止逆向与循环依赖）：

```text
Layer 0a（绝对零本模块内部依赖 — 仅引 Go stdlib）
  ├── internal/errcode          [已落位 · Step 0/1] 稳定机器错误码与结构化 *Error
  ├── internal/dispatch         [已落位 · Step 1]   被动 JSON Envelope、Hint 与最小 AgentPref（零 os/exec、零 net）
  └── skills/mdf (skillassets)  [已落位 · Step 0/4B/5B] 同目录 //go:embed SKILL.md、agents/openai.yaml、boot.sh、ci-headless.yml 与 release-notes.html

Layer 0b（仅允许单向依赖 Layer 0a internal/errcode）
  └── internal/config           [已落位 · Step 1]   受限 YAML、Repo+User 分键配置、CLI 覆盖、path.Clean、对称双端 pin 校验

Layer 1（共享只读探针、域投影、分段存储与平台接口 — 同层仅允许显式单向边）
  ├── internal/gitprobe         [已落位 · Step 1]   纯 Go 仓库发现 + 两波 O(1) --no-optional-locks 探针 → B/H/W TreeView
  ├── internal/scope            [已落位 · Step 1]   [→ gitprobe] 多域硬隔离投影、两版配置 diff、P_our、正反向 depends_on 闭包
  ├── internal/store            [已落位 · Step 1]   <git-common-dir>/mdf/deliveries/<slug>.json 单进程 Mutex + 原子 Rename
  ├── internal/factindex        [已落位 · Step 2A]  [→ scope, gitprobe] 三层去噪代码↔文档双向索引图（FactDocs/OrdinaryCheckDocs 拆分、显式契约优先）
  ├── internal/changelog        [已落位 · Step 2A/3B] CHANGELOG.md 章节解析/幂等格式化与 changes/ 日常幂等片段及归档校验
  └── internal/forge            [已落位 · Step 2D/5A/6A] 只读 ExecRunner、RepoRef/子组/自建 Host 解析、PRClient/CommitChecksClient/WorkItemClient、写后回读共用原语，以及 github (`gh api`) / gitlab (`glab api -i`) / feishu（外部非 Agent stdio 连接器）适配

Layer 2（正交垂直领域包 — 彼此零互相 import）
  ├── internal/check            [已落位 · Step 2A/4B] 100% Go 确定性静态检查引擎（ModeBranch 原生删除反查 + ModeFull 7 类不变式 + 对称 Pin 检查）
  ├── internal/worktree         [已落位 · Step 2B/4A] 同级/裸仓 worktree 拓扑、start/to/to deploy、CheckWorktreeClean/CleanWorktree、无 rebase squash、开发 dispatch_hint
  ├── internal/verify           [已落位 · Step 2C]  增量模块验证、双版本输入指纹、并发波次 fail-fast、隔离覆盖率与 JUnit 精准复跑
  ├── internal/review           [已落位 · Step 3A]  增量对抗代码审查：code_digest、H/W 隔离、流式有界 diff/分组/Hunk/契约边/遥测、4 态 Finding 与防误记落账
  ├── internal/fact             [已落位 · Step 3B/4A] 双视图增量事实对齐：index(B)∪index(W/H)、CheckGate（docs:none 同义）、四级有序契约归属、DELETED_SURFACE、1 跳传播、#35 减噪、fact_digest 与 H/W 隔离 BlobLoader
  ├── internal/pr               [已落位 · Step 2D/4A] [→ errcode, forge] PR 提交/更新、零 Token 盯盘、Merge/Squash/Rebase/Local 合入确证、6 项身份强校验 Merge 与 lease 远端删支
  ├── internal/dist             [已落位 · Step 3C/4B] [→ errcode, config, skillassets] 4 平台（macOS/Linux amd64/arm64；Windows 仅支持 WSL）静态打包与校验、双轨激活、无锁 `.ready`+`Rename` 缓存、资产导出与事务化 `init`/`upgrade`
  ├── internal/workitem         [已落位 · Step 5A]  [→ errcode, config, dispatch, store, forge] 四类唯一左前缀、离线缓存与私有 `jots`、`jot/promote`、`rfc` 盲审与脱敏、`tree`、Bug 回归核验与分片防误关
  └── internal/release          [已落位 · Step 5B]  [→ errcode, config, skillassets, gitprobe, scope, store, changelog, forge] 冻结切点双基线对账、暖纸离线 HTML + 4 态 QA 渲染与自检、`publish` 锁定 `R`、`support/<M.m>` 预检/快进与 `--sync-tag` 纯记录同步

Layer 3（单一权威路由与一次性迁移器）
  ├── internal/route            [已落位 · Step 4A/5B] 唯一纯只读 route.Evaluate()（普通流 + Release Pre-Publish/Post-Publish `R_sync` 路由、check/fact 硬隔离、W/H 收口核对、已合入零重跑短路）、StallTracker 三轮止损与单阶段 !sudo SkipRecord
  └── internal/importv3         [已落位 · Step 6B]  一次性 v3 → v4 迁移器（`init --from-v3`）：只读预览零写入、多源解析与 `origin/*` 回退、`develop` 在途与 `trunk` 落地分离、`(repo_id, source_id)` 两阶段防重收敛（保留人工编辑、按原生能力补齐并回读依赖、三端统一 `noop`）、外层快照回滚与保 Pin 二跑 `noop`

Layer 4（薄 CLI 接线与测试专用底座）
  ├── cmd/mdf                   [已落位 · Step 0–5B] main.go + Registry（含 Hidden 内部命令）+ `provider.go` 统一解析 + 分文件 init() 自注册命令（help / status / check / validate / jot / rfc / prp / tree / next? / start / fix / to / clarify / design / implement / squash / verify / cr / code-review / fa / fact-audit / fu / fact-update / consolidate / release-notes / publish / next / deliver / pr / merge / close-out / init / upgrade）
  └── internal/testutil         [已落位 · Step 0/1/2A] 仅限 _test.go：精确错误码断言、全目录/.git 快照、临时/合成 Git 仓与 PATH 计数
```

## 当前已落位模块索引

| 模块路径 | 层级 | 职责边界 |
| --- | --- | --- |
| [`internal/errcode`](../../internal/errcode/errcode.go) | Layer 0a | 定义 `Code`、`*Error`、`New`、`Wrap`、`CodeOf` 及稳定机器错误码（覆盖 CLI/配置/pin/Git/check/worktree/forge 错误域）。 |
| [`internal/dispatch`](../../internal/dispatch/dispatch.go) | Layer 0a | 纯标准库被动 JSON `Envelope`、`Hint`（含可选 `rules`/`trust_boundaries`）、`AgentPref` 与 `WriteJSON`；零内部依赖、零外部 Agent CLI 调用。 |
| [`skills/mdf`](../../skills/mdf/embed_core.go) | Layer 0a | 编译期同目录嵌入 `SKILL.md`（完整内嵌 5 章节用户指引，硬限 `< 30 KB`）、`agents/openai.yaml`、薄入口引导器 `boot.sh` 与下游无头 CI 模板 `ci-headless.yml`。 |
| [`internal/config`](../../internal/config/config.go) | Layer 0b | 零第三方依赖受限 YAML 子集解析、Repo-Scope/User-Scope 分键硬隔离（含 Repo-Scope `feishu_space_uri` 校验、可选 `design_rules`、顶层 `verification` 整仓覆写、`coverage_targets`、`verification.release`、模块 `build_cmd`/`external_state`/`release` 及可选精确多路径 `paths:` 排序去嵌套归一）、路径越界拦截、`depends_on` 环检测、单源严格 SemVer/Hex 原语与对称双端 pin 校验（顶部唯一锚点、禁 symlink/单侧脚本/`+build`）。 |
| [`internal/gitprobe`](../../internal/gitprobe/probe.go) | Layer 1 | 纯 Go `.git`/`commondir`/`shallow` 发现与默认 `PATH` `git` 两波 `O(1)` 只读批量探针（常规 `<= 5`、极值 `<= 8`、`1→1,000` 不递增、零 `.git` 写入），构造共享底座的 `B / H / W` `TreeView`。 |
| [`internal/scope`](../../internal/scope/scope.go) | Layer 1 | `permanent`/`deploy`/`delivery` 分支分类、文档与受管 3 薄入口文件 `.agents/skills/mdf/{SKILL.md,agents/openai.yaml,boot.sh}` 硬隔离（不隔离未知脚本与本仓 `skills/mdf/**`）、历史损坏配置保守回退、`code_digest`/`verify`/`fact`/`check` 四域投影。 |
| [`internal/store`](../../internal/store/store.go) | Layer 1 | `<git-common-dir>/mdf/deliveries/<slug>.json` 按规范路径归并 `sync.Mutex` + 同目录临时文件原子 `os.Rename` 分段读写（零 `.lock`/`fcntl`、只读不建目录、损坏 JSON 自动重建）。 |
| [`internal/factindex`](../../internal/factindex/index.go) | Layer 1 | 单遍 `O(\|Tree\| + \|Docs\|)` 三层去噪双向索引图、`FSBlobReader` 祖先 symlink 边界防护、零正则 Markdown 剥离（含真实 HTML `<a id>`/`<a name>` 锚点采集）与 `FactDocs`/`OrdinaryCheckDocs` 拆分（仅默认排除未纳管第三方 Agent Skill Markdown 出链诊断，保留文档分类、有效导航、独立 `tracks:`、显式纳管与目标/锚点查找）。 |
| [`internal/changelog`](../../internal/changelog/changelog.go) | Layer 1 | 根 `CHANGELOG.md` 章节解析（去 `v` 归一化判重、兼容自定义 `###` 子标题）/幂等格式化、`changes/unreleased/<slug>.md` 日常片段解析/幂等零重写落盘及 `<semver>/` 归档校验。 |
| [`internal/forge`](../../internal/forge/forge.go) | Layer 1 | 定义可注入 `ExecRunner` / `OSExecRunner`、`RepoRef` 与 GitHub/GitLab（子组与 `GITLAB_HOST`）解析、瞬态错误标记、PR/CommitChecks 与平台中立 `WorkItem` 模型（含 `UpdateWorkItemInput.AddBlockedBy`、跨仓 `BlockerRef.Repo`、`DependencyWrites` 写入计数与 `VerifyWorkItemReadback`/`VerifyBlockersReadback`）；子包 [`internal/forge/github`](../../internal/forge/github/client.go)（`gh api` REST/GraphQL、`addBlockedBy` 回读、非零退出 GraphQL 错误分类与单项关系失败隔离）、[`internal/forge/gitlab`](../../internal/forge/gitlab/client.go)（`glab api -i` 有界分页、受控标签差集、`/links` 读写回读与严格降级/单项隔离）及 [`internal/forge/feishu`](../../internal/forge/feishu/client.go)（外部非 Agent stdio JSON 连接器、方案 A 两步建单/部分成功保护、缺依赖写能力按单降级与零调 Agent 守卫）。 |
| [`internal/check`](../../internal/check/check.go) | Layer 2 | 100% Go 确定性静态检查引擎：`ModeBranch`（空集 `0ms` 直通、原生 `TreeView` 删除反查与历史旧账隔离）、`ModeFull` 全仓 7 类规则校验，以及激活态对称 Pin 与受管 3 文件薄入口白名单核验（无 pin 仓 `O(1)` 直通）。 |
| [`internal/worktree`](../../internal/worktree/topology.go) | Layer 2 | 同级与裸仓 linked `common-dir` 拓扑解析、`start`/`to`（含常驻 detached `to deploy`）、只读 `CheckWorktreeClean` 与 `CleanWorktree` 安全清理原语、基于 Git 原生可达性与 `commit-tree`+CAS `update-ref` 的无 `rebase` `squash`（含按 push 优先级与工作区目录执行的单次有界非交互只读同名上游核对、禁 lazy fetch 与超时 Unix 进程组回收），以及 `design`（含适用 `design_rules`/`trust_boundaries`）、`implement`（含完整模块 `paths`）与 `clarify`（无仓且不传 `--against` 时支持 `standalone`）纯只读 `dispatch_hint`。 |
| [`internal/verify`](../../internal/verify/verify.go) | Layer 2 | 增量模块与发版验收（独立 `lint`/`build`/`test`/`coverage` 步骤、整仓 `verification` 覆写单次运行与窄诊断不授整仓绿灯、`--release` 经 `resolveSuiteConfig` 按当前 suite 独立选定 `test`/`coverage` 执行归属与阈值并由 `--if-declared` 仅按已声明配置触发、日常路径不读 `release` 字段、同 `InputDigest` 跨槽与同提交 `FallbackSlugs` 按最新 `UpdatedAt` 实测重判阈值且不覆写异 digest、`--confirm-manual` 候选绑定人工确认且自动空集仅排除明确声明的 `manual` 文件、`external_state` 新验证不复用旧绿灯且同交付复用本候选实跑结果、子进程显式清除 `MDF_REPORT_DIR`）、双版本配置/契约/依赖闭包输入指纹、全图拓扑分层与有界并发 `fail-fast`、退出 `0` 有效 JUnit 明确失败拦截、必测统一判定与 Go 按包消歧、多指标原生覆盖率（`coverage.json`/LCOV/Cobertura、`big.Rat` 精确比较、0 阈值仍要求指标存在、禁 Go `statements` 顶替 `lines`/`branches`、单 runner `$MDF_COVERAGE_OUT`）、`verify_cache`（含 `Repo`/`Release*`/`ReleaseManual`）分段缓存与 JUnit `--rerun-failed` 精准复跑。 |
| [`internal/review`](../../internal/review/review.go) | Layer 2 | 增量对抗代码审查引擎：`code_digest`、`H`/`W` 配置与规则字节隔离、按活动增量范围从已入摘要规则集合同批读取候选 `review_rules`（脏规则正文按 blob SHA-1 校验，失配仅保留元数据并告警；`--check` 与 R1/R3/R4 阻断仅下发元数据，R2 漂移回包仍附新包正文）、流式 `2 MiB` 有界 `cat-file --batch`、有界锚点/Myers Diff 与 `HunkIndex`、拓扑均衡分组、静态契约边、脱敏遥测、4 态 Finding 与可续办防误记 `--record`/`--check`。 |
| [`internal/fact`](../../internal/fact/fact.go) | Layer 2 | 双视图增量事实审阅与更新引擎：`index(B) ∪ index(W/H)`、与 `Audit` 100% 同义的只读 `CheckGate`（`docs: none` Stage 2 回落）、四级有序回退契约归属、`DELETED_SURFACE`、严格 1 跳 `depends_on` 传播、`#35` 层 1 减噪、跨视图 `fact_digest`、单轮 `BlobLoader`（含受管薄入口预取）及 `"fact"` 分段缓存。 |
| [`internal/pr`](../../internal/pr/watch.go) | Layer 2 | PR 提交、合入确证与零 Token 盯盘引擎（严格仅依赖 `errcode`/`forge`）：`Submit`（先验 PR 身份再非强制推、Draft+`--wait-merge` 守卫）、`Watch`（虚拟时钟指数退避、`IG` 守卫）、`CheckLanding`（只读 `SkipFetch` vs fresh `fetch`、Merge/FF/Squash/Rebase/Local 全分支表）、`Merge`（本地 `--no-ff` 与远端 6 项身份核验）及 `CleanRemoteBranch`（lease 防护）。 |
| [`internal/dist`](../../internal/dist/targets.go) | Layer 2 | 4 平台（macOS/Linux `amd64`/`arm64`；Windows 仅支持 WSL）`CGO_ENABLED=0` 静态打包与 `debug/buildinfo`+原生头校验、同轮预构建防伪复用、双轨激活与无锁 `.ready`+`Rename` 缓存、资产导出与事务化 `init`/`upgrade`（`--plan` 集中解析官方 `releases/latest` 或源码 ref、裸仓只读核验 v4 源码树并输出固定 `followup_args`/`followup_command`，独立摘要确认、默认免改 `mdf-ci.yml`、异常回滚保旧、半边损坏直通恢复）。 |
| [`internal/workitem`](../../internal/workitem/workitem.go) | Layer 2 | 平台中立工作项引擎（零同层与具体平台 import）：四类唯一左前缀解析、`<common-dir>/mdf/workitems-cache.json` 无锁原子缓存、本机私有 `<UserConfigDir>/jots/<repo-id>.md` 保护、`jot/promote` 同号原位收敛、`rfc` 单源 `EvaluateRFCProgress`（进度/缺失名单/唯一下一步与 `--finalize` 共用当前版全票且已回填门禁，写入口与 `followup_args` 贯通显式 `--reviewers`，同版正文实质漂移阻断并提示先升版或还原（与 `--revise-body` 共用 `TrimSpace` 比较口径，首尾空白不误阻断），实质变更或名单变化失效旧回填、同内容重交不重复发布）、公开写入统一脱敏（本机路径/私钥/GitHub & GitLab token/`Bearer`/`Basic`/`PRIVATE-TOKEN`/URL 凭据，支持引号/反引号并保 Markdown、中文意见、URL 与 API 路径）、完整来源段 `ParseImportProvenance`/`EvaluateDependencies` 驱动的 `tree`/`start`/`fix` 共用就绪度（仅采信四键齐全来源段，同仓原生 `BlockedBy` 优先，普通正文不作门禁）、Bug 显式必测回归纯内存核验与分片自动关单防护。 |
| [`internal/release`](../../internal/release/release.go) | Layer 2 | 冻结切点 Release 与 `support/<M.m>` 维护线引擎：拓扑 + SemVer 双基线 `ResolveLastTag`（显式 `--from-commit` 仍校验同线版本递增与切点防倒退）与空切点拦截、`Reconcile` 双基线对账、标准 `BREAKING CHANGE` / `BREAKING-CHANGE` footer 识别、非阻断最低增幅建议 `VersionAdvice` 与完整/部分 `revert` 判定、暖纸离线 HTML + 4 态 QA 渲染与零外链自检、`PlanSupportLine`/`EnsureSupportLine` 只读预检与按需取对象快进、`InspectRemoteAndLocalTag`/`Publish` 幂等打标锁定 `R` 与 `SyncChangelogFromTag` 纯记录同步。 |
| [`internal/route`](../../internal/route/route.go) | Layer 3 | 单一权威只读路由函数 `Evaluate()`（普通交付与 Release Pre-Publish `Release: true` + 人工确认 / Post-Publish `R_sync` 路由、`check`/`fact` 硬隔离、`ModeStatus` 零文档扫描、`O(1)` 对称 Pin 前置核验、`W/H` 收口核对与远端已合入零重跑短路），以及 `"route"` 分段 `StallTracker` 三轮止损与按阶段独立存储的 `!sudo` `SkipRecord`。 |
| [`internal/importv3`](../../internal/importv3/apply.go) | Layer 3 | 一次性 v3 迁移器（仅经 `mdf init --from-v3` 触发，日常命令零 v3 分支；仅通过导出项来源段 `unverified_deps` 与 `tree`/`start` 共享缺口语义）：`.mdf/{manifest,modules}.yaml` 拆离 `lint_cmd`/`build_cmd`、解析顶层 `verification.{lint,build}`（仅标量字符串）与 `verification.{smoke,release}`（支持字符串与 mapping，不复制给模块且不误读被覆写模块覆盖率；整仓 `release` 仍保留关联模块 `release` 的 `tests`/`extra_inputs`/`external_state`）、保留模块级 `release`（不因匹配整仓 `smoke` 而省略）与全部 `coverage.targets`（含 `branches`/`functions`）及 `tests/playbooks/**/*.md`（严格按 `suites` 含 `release` 收录，不按 `README.md` 文件名排除、排除 `named` 专属）、复用 `resolveV3ModulePattern` 及 `PathRecords` 对 `contracts`/`sourceset`/`extra_inputs`（含 `release` `tests`/`extra_inputs`）按真实 v3 字段语义对照路径（`contracts` 含元字符时不因同名文件短路 `literal`，复用 `factindex.MatchSegmentGlob` 转换确定的 `[!...]` 否定类，对无法由 Go 分段 glob 等价接受的模式如字面 `^`/前导 `]`/未闭合 `[`/字符组末尾 `-` 保留路径安全校验并降级为 `needs_adaptation`（`not expanded`）提示显式列举而不中断其余预览或扩大 `contracts`，字面目录不自动展开为递归前缀且不截断 glob 为父目录；`sourceset`/`extra_inputs` 共用单遍解析支持 basename 匹配、仅无元字符字面目录 `/*` 复用前缀并对 `extra_inputs` 显式补回 `scope.ExtraInputMatches` 排除的硬隔离文件如 `ops/AGENTS.md`、兼容保留 P5 `<mid-glob>/**` 与 `#171` `docs/**/*.txt` 展开同时对照严格 v3 集合披露扩大项；自动通配/basename 展开排除迁移自产 `.mdf/config.yaml`、受管薄入口、受管 CI 及现有配置未引用且内容等于纯模板的 `.gitignore`，保证从无到有及空/部分模板 `.gitignore` 补齐后二跑 `noop` 并保留用户文件与手改保护）、复用候选 `factindex` 核验 `contracts` 原声明模块归属（含外部契约 Tier 2/4 传递依赖下游裁剪检测，区分独立非模块事实页引用与真无引用 `UNMAPPED_CONTRACT`）与 `generated.source` 可达性（按缺文件、缺 `fact_roots`、已纳管缺 `tracks:`、默认排除与未纳管给出单一方向操作，未引用目标页时一并提示补齐 `tracks:`/链接并区分迁移前后顺序，不自动扩大 `contracts`）、补报 `manifest.logo` 与 `manifest.closeout.trivial_paths`、确定性映射单文件 `$MDF_REPORT_DIR` JUnit XML → `$MDF_JUNIT_XML` 与覆盖率报告 → `$MDF_COVERAGE_OUT`（支持双目标且包装脚本不改写）、精确多路径 `paths:` 与 `feishu_space_uri`/`disposable_ignored` 保留映射、按实际删除集排除旧入口、导出字面 `[` 转义 `[[]`、多分类 `CHANGE.md`/`mdf-test-links`（`active`/`restored`/`removed`）与 `origin/*` 分支回退、`develop` 在途与 `trunk` 落地分离（含 `archive/` `released` 满足与 `milestone` 分组排除 `rejected`/`replaced`）、按 `(repo_id, source_id)` 两阶段幂等建单与复用保护（保留人工编辑、按最新回读与逐目标接受事实仅在受管注释内补缺且不回补已解除关系、未确认项保持 `unknown` 并可显式删标记解除、分离 `dependencies_written` 与 `dependencies_added`、`closed`/`support/*`/标题前缀保护）、`Pre` vs `Cand` 存量判别（复用 `check_findings`、`warnings` `[blocking]`/`[preexisting]` 分类、`unmapped_items`、`adaptation_diffs` 与 `followup_args`/`followup_command` 给出源路径修正提示和可执行重试命令；仅已证无关历史存量可续办并如实披露 `check_full_ready=false`，新增/放大硬拦截）、未提交手改与自定义入口保护、三端均零写才报 `noop`、外层快照事务回滚区分持久化项与盘后真实 `check --full` 复验。 |
| [`cmd/mdf`](../../cmd/mdf/main.go) | Layer 4 | 极薄 `main()`、确定性 `O(1)` 命令表 `Registry`（支持 `Hidden` 内部协议 `__dist`）、`provider.go` 统一解析与分文件 `init()` 自注册命令（`help`、`status`、`check`、`validate`、`jot`、`rfc`、`prp`、`tree`、`next?`、`start`、`fix`、`to`、`clarify`、`design`、`implement`、`squash`、`verify`、`cr`、`code-review`、`fa`、`fact-audit`、`fu`、`fact-update`、`consolidate`、`release-notes`、`publish`、`next`、`deliver`、`pr`、`merge`、`close-out`、`init`、`upgrade`）。 |
| [`internal/testutil`](../../internal/testutil/testutil.go) | Layer 4 | 测试专用：`AssertErrCode`、`AssertExitErrCode`、`SnapshotDir`、`AssertRepoUnchanged`、`InitTempGitRepo`、`BuildSynthRepo`、`BuildSynthCheckRepo`、`GitCallCounter`、`RequireReleaseTier`；生产代码严禁引用。 |
| [`.mdf/config.yaml`](../../.mdf/config.yaml) | Config | 本仓自身 Repo-Scope 配置（`trunk: v4`，`merge_mode: pr`，声明当前已落位各模块及其 `depends_on`，无薄入口、无 pin；模块清单以该配置文件为准）。 |
| [`.github/workflows/ci.yml`](../../.github/workflows/ci.yml) | CI | `test`（构建/`vet`/基础套件/`race`，仅已发布且内容一致的[归档 PR](../../scripts/ci-archive.sh) 可复用同分支同 SHA 的 push 测试）与 `auto-merge`（`needs: [test]`、仅 `base == v4`、精确 SHA、`workflow` 变更安全让路）。 |
| [`.github/workflows/release.yml`](../../.github/workflows/release.yml) | CI | 严格 SemVer 2.0 tag 触发、4 平台静态打包与同轮 `TestReleasePrebuiltBundle` 闭环自检、`publish-release` 幂等校验上传（禁 `--clobber`）。 |

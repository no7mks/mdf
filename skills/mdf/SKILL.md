---
name: mdf
description: >-
  MDF v4（Go Core）被动辅助型开发与文档交付契约：以确定性探针计算真实业务缺口，
  由宿主 Agent 执行意图理解、编码与对抗审查。
disable-model-invocation: true
---

# Mars Development Flow (MDF v4)

调用示例写作 `$mdf <command>`；Cursor 使用 `/mdf`，Codex 使用 `$mdf`。使用 `$mdf help` 与 `$mdf help <command>` 查看当前可执行命令与参数说明。

## 核心总纲（SOUL 与反重型化守则）

1. **信任善意 Collaborator**：防线聚焦目标工程的四大真实风险——Over-design、性能退化、End-user 安全风险、契约失真与假绿测试；不构造防伪哈希链、转换证明、回执锁或本地文件锁。
2. **被动探针与控制反转**：`mdf` 二进制是纯被动事实探针与差集计算器，永不启动外部 Agent CLI、不托管模型 API 凭据；由主 Agent 依据 `dispatch_hint` 按宿主能力调度独立 subagent（无独立 subagent 能力时如实披露单人执行，不得代签冒充多模型批准）。
3. **五条反重型化铁律**：
   - **空集即绿灯**：待检业务义务为空时 `0ms` 静默通过，不因文件不属检查类型报错阻断。
   - **缺口重算优于拒绝**：面对手改、`commit --amend`、`squash` 或删除本地缓存，始终回退净 diff 重算缺口无缝续办。
   - **文档与代码硬隔离**：`docs/**`、`changes/**`、`CHANGELOG.md`、通用 `AGENTS.md` 与薄入口维护文件默认排除在应用 `verify` 与业务 `code_digest` 之外。
   - **零自定义 Git 证明链**：平台能力或权限受限时明示事实并优雅降级，绝不锁死本地工作区。
   - **远端合入即终局**：变更经远端 CI 门禁合入目标分支后，本地收口零重跑测试或审查。
4. **正常返工与止损**：不设总轮数账本；仅在**同一输入与同一根因假设连续 3 轮无实质进展**时止损汇报（更换已证伪的根因假设或缩小失败用例范围视为有实质进展；等待 CI 或外部授权不计轮次）。`!sudo` 单次直通豁免须如实标记 `skipped (!sudo)`，绝不伪造绿灯。
5. **目标仓薄入口初始化与升级（`$mdf init` / `$mdf upgrade`）**：
   - 目标仓通过 `.mdf/config.yaml` 与 `.agents/skills/mdf/{SKILL.md,agents/openai.yaml,boot.sh}` 实施对称二级 SHA-256 锁定（发布轨 SemVer + 64 位小写 hex；源码轨 40 位 commit SHA + `source:<SHA>`），日常仅用本仓锁定版本、零远端轮询；无薄入口首次获取 `mdf` 须先核验 `checksums.txt` 与二进制 SHA-256（源码轨检出锁定 40 位 SHA 本地 `CGO_ENABLED=0` 构建）后再运行。
   - **首次接入（`$mdf init`）**：支持 `--unpinned` 或带 pin 模式（无 `--version` 时 `--plan` 取官方最新稳定 Release；仅显式 `--source-repo <repo>`、40 位 SHA 或已锁源码仓走源码轨；自定义 `--release-base-url` 缺稳定版元数据时须显式传 `--version`）。`--plan` 只读返回锁定目标、轨道、同源 `candidate_checksums_sha256`（不自证独立信任）与 `followup_args`/`followup_command`；核对独立可信摘要或获确认后，将 `followup_args` 原样交给同一已核验 binary（不假设全局 `mdf`）执行，不重猜 `latest`（可选 `--with-ci`）。已有非 v3 仓按 `init` → 在 `.mdf/config.yaml` 声明 `modules` → `$mdf check --full` 接入。
   - **一次性 v3 迁移（`$mdf init --from-v3`）**：用已核验 v4 `mdf` 执行（不走 `mdf_launcher.py`）；默认离线只读预览零写入（输出 `adaptation_diffs`/未映射项含旧报告目标适配；显式 `--plan`/`--version`/`--source-repo`/`--release-base-url` 时同源解析并返回 `followup_args`），确认后将 `followup_args` 原样交给同一已核验 binary（保留 `--source-repo`/`--release-base-url`/`--repo` 等来源与授权参数，或显式传 `$mdf init --from-v3 --apply [--repo <o/r>] (--unpinned | --version <ver> --checksums-sha256 <sum>)`），按 `(repo_id, source_id)` 幂等导入活跃项、映射 `paths:` 与 `tracks:`、移除 `mdf_entry.py` 并事务复验 `check --full`（仅已证无关存量允许续办，`check_full_ready=false`；重跑复用保留远端人工编辑并披露差异，本地/私有 Jot/远端均零写才报 `noop`；按原生能力补齐并回读依赖，缺口仅记于来源段并仅标关联项未知）。
     - **迁移排障**：先用 `$mdf init --from-v3` 预览并查看 `adaptation_diffs`、`unmapped_items`（路径匹配变化、不可达 `generated.source`、旧 `logo`/`closeout.trivial_paths`）与 `warnings` 中的 `[blocking]`/`[preexisting]` 分类；遇 `ERR_CHECK_FAILED` 或 `check_findings` 按 `[rule] path:line` 做最小真实修正（归档中 `mdf_entry.py` 历史引用改行内代码或固定链接），按 `followup_args` 或同参重跑 `--apply` 验证 `noop` 并跑 `$mdf check --full` 终验；`$mdf fu` 仅局部闭合 `check + fa`，不自动改写历史断链。
   - **显式升级（`$mdf upgrade`）**：新版先运行 `boot.sh upgrade --plan`（或已核验 binary，源码轨加 `--source-repo <repo>`）集中解析唯一目标、核验源码树（`go.mod` `module github.com/no7mks/mdf`、`cmd/mdf/` 与 v4 `SKILL.md`）并输出同源候选摘要与 `followup_args`；对该锁定目标单跳只读一次 `skills/mdf/SKILL.md`（禁递归跳转与未验脚本），确认后将 `followup_args` 原样交给同一已核验 binary 或 `sh .agents/skills/mdf/boot.sh`（不重猜 `latest`）。旧版无解析与 `followup_args` 时，用固定 SemVer 或已核验完整 SHA 显式跑 `upgrade --plan --version <ver|40-hex>`，确认后以同一来源、版本和 `--checksums-sha256` 执行。默认保留既有 `mdf-ci.yml`（显式 `--with-ci` 才更新），失败回滚保旧，半边损坏可用已验 `mdf` 一步恢复。
   - 薄入口：macOS、Linux 与 Windows WSL 统一使用 `sh .agents/skills/mdf/boot.sh <args...>`（不支持原生 Windows，WSL 直接复用 Linux Git、Agent 与 Linux 版 `mdf`）；优先委托已装 shim，裸机先验后放，校验失败绝不回退 `PATH` 任意版本。

<!-- SLOT:1:BEGIN -->

## 1. 立项与工作项流转（Work Items & RFC）

- **唯一左前缀与状态读/写规则**：工作项统一使用 `[Jot]`、`[Bug]`、`[RFC v1]`（`v2`...）与 `[FINAL]` 四类唯一左前缀（不混用旧标签或双标）；写入从不落盘 `Todo`，读取时将外来 `Todo` 与 `Backlog` 等价视为可开工待办。
- **随手记与同号升格（`$mdf jot`）**：
  - `$mdf jot <text> [--body <t>|--body-file <p>] [--repo <o/r>] [--dry-run]` 创建远端 `Draft` 状态 `[Jot]`；加 `--local` 写入本机私有 `~/.config/mdf/jots/<repo-id>.md`（用 `$mdf jot list --local` 查看），私有随手记属用户原始数据，永不入业务仓、永不随缓存或 `close-out` 清理。
  - `$mdf jot promote <#id> --to <prp|rfc|bug> [--open-review] [--title <t>] [--body <t>|--body-file <p>]` 将同一单号原位升格为 `[RFC v1]`（`Feature` + `Backlog` / `--open-review` 时 `In review`）或 `[Bug]`（`Bug` + `Backlog`）；半途失败直接重跑原位补差，零重复建单。
- **独立盲审与全票定稿（`$mdf rfc` / 别名 `$mdf prp review`）**：
  - `$mdf rfc <#id>`、`--record-review <file|->`、`--publish-round` 均在 `data.progress` 返回缺失名单、`next_step` 与 `followup_args`（保留显式 `--reviewers`；`dispatch_hint` 仅在 `inspect` 缺票与升版后返回）。
  - 收齐前仅本地落账（同 ID 覆盖）；任一 `changes_requested` 或正文实质改动均升 `[RFC v<N+1>]` 清票；同版正文实质漂移须先核实升版或还原再录。实质改票或名单变化使旧回填失效，同内容重交不重发。
  - 公开写入脱敏本机路径、私钥及常见凭据/认证头（含引号/反引号及 GitHub/GitLab、`Bearer`/`Basic`/`PRIVATE-TOKEN`），保留链接、中文意见与 API 路径；公开前仍须复核。
  - `next_step: finalize` 不授写权；同版全票且已回填并获确认后方可 `--finalize --owner-confirmed`（或 `--yolo`）升 `[FINAL]` + `Backlog`。
- **依赖树与就绪视图（`$mdf tree` / 别名 `$mdf prp tree`、`"$mdf \"next?\""`）**：
  - `$mdf tree [--offline] [--kind <all|prp|bug|jot>] [--repo <o/r>]` 展示活跃工作项、阻塞关系与本地在途分支；POSIX/zsh 下 `"next?"` 需加引号或优先使用 `$mdf tree`。
  - 全局未同步、认证失败或顶层列表不全仍整体标 `unknown`；单项读取不全或有效来源段含未核实依赖仅标关联项 `unknown`（未确认时无法区分未同步与已移除，可显式删除来源段对应缺口解除）且不影响无关项。`[Jot]`、未定稿 `[RFC v<N>]` 与存在未完阻塞项的工作项保持 `ready: false`，已满足或明确解除后 `tree`/`start` 一致放行。
- **Bug 直启修复与回归核验（`$mdf fix`）**：
  - `$mdf fix [#<id>] [--branch <name>] [--from <ref>] [--require-test <mod>:<test>]... [--partial] [--until <stage>] [--once] [--yolo] [--sudo <reason>] [--hypothesis <text>] [--repo <o/r>]` 校验待办无阻塞 `[Bug]` 后建树（或按标准分支/当前提交唯一引用原位恢复已删绑定）并委托交付流推进；若建树时触发 `hooks.post_start`，先在提示的新树内执行续办参数。
  - 若 Bug 正文声明 `Regression: <mod>:<test>`（含分隔符或引号时用双引号转义）或传 `--require-test`，`verify`/`status`/`next`/`deliver`/`pr`/`merge` 共用完整必测与文件/包判定；回读不全或未通过时直接复用 CLI 输出的恢复参数，不手拆 ID 或手改状态；未声明必测放行并提示 `no_regression_test_declared`。
- **开工绑定、分片交付与防误关收口**：
  - `$mdf start <#id> [<branch>]` 直接按远端状态校验开工，`$mdf start <branch> [--from support/<M.m>] --issue <#id>` 保留目标基线与单号绑定；无 Forge 远端本地仓离线记单并在 JSON `warnings` 明示未同步（`stderr` 为空）；缺少 Preview 状态或写权限时诚实降级为 `Open/Closed + 左前缀` 放行。
  - 同一工作项拆多 PR 分片交付时传 `--partial`：CLI 按实际 Git 平台在 push/写入前拦截最终 PR 标题/正文、合并消息及已有打开 PR 生效文案中的同仓关单指令（含未绑单、跨单与飞书+Git Forge），仅用 `Ref #<id>`；旧 PR 含关单词时须先改为 `Ref #<id>` 再续办。
  - `$mdf close-out [--partial] [--keep-issue-open] [--close-reason <done|not-planned|duplicate>] [--duplicate-of <#id>]` 在确证分支已合入后始终完成本地 worktree/分支/缓存清理；遇 `--partial`、`--keep-issue-open`、同仓仍有其他引用该单的 open PR、未完子项、查询不全/无权限或多单关联不唯一时保守保持工作项开放并在 `warnings` 明示原因。
- **GitLab 与飞书工作项适配操作边界**：
  - **GitLab（`glab`）**：支持 `gitlab.com`、多级子组及自建域名（可用 `--repo <host>/<group>/.../<repo>` 或 `GITLAB_HOST`），合入仅支持 `--method merge|squash`（不支持 `--method rebase`）；写操作仅增量维护受控标签（`Draft`/`type::prp`/`bug`/`status::*`）并保留自定义业务标签；GitLab Free 版 `/links` 端点返回 `200 OK` 空集或仅含 `relates_to` 时与无阻塞等价，仅在可确认缺端点/许可证时降级放行，遇认证失败、权限不足、歧义 `404` 或分页截断均保守拦截。
  - **飞书（`feishu_space_uri`）**：在 `.mdf/config.yaml` 配置 `feishu_space_uri`（`https://*.feishu.cn/...` / `*.larksuite.com` / `*.larkoffice.com`），短码为 `JOT-/PRP-/BUG-<HEX>`；`mdf` 不内置飞书连接器且永不调用外部 Agent CLI，在线操作需用户自备非 Agent 连接器（`MDF_FEISHU_CONNECTOR` 或 `PATH` 内 `mdf-feishu-connector`），未配置连接器时可用 `$mdf jot --local` 或由宿主飞书技能同步缓存后执行 `$mdf tree --offline`；建单部分失败或结果未知时先凭返回 URL/短码核查或原位恢复，切勿盲目重建；未附带开放 PR 核查结果时 `$mdf close-out` 保守保持飞书文档开放。

<!-- SLOT:1:END -->

<!-- SLOT:2:BEGIN -->

## 2. 本地工作区与开发实现（Worktree & Development）

- **`$mdf start <branch> [--from <ref>] [--issue <ref>]`**：从基线（默认 `trunk`，可用 `--from` 指定）创建独立交付分支与同级绝对路径 `<repo>-worktrees/<slug>`（支持普通仓、linked worktree 与 bare 仓，杜绝嵌套 `-worktrees`），并在 `<git-common-dir>/mdf/deliveries/<slug>.json` 的 `"worktree"` section 写入最小交付身份（损坏时自动重建，不阻塞）。禁止以常驻分支（`trunk`、`support/<M.m>`）或保留槽位 `deploy` 开树。若新树配置了 `hooks.post_start`（含 `start release` 与建树 `fix`，不含 `to`/原位恢复），则经 `dispatch_hint` 交宿主处理，失败保树。
- **`$mdf to <target>` 与 `$mdf to deploy`**：定位并复用已有分支或 worktree（已有本地分支缺树时补建同级树，永不新建分支；`trunk` 在无同名分支时映射到配置 `trunk`）。内置常驻 `$mdf to deploy` 维护 `<repo>-worktrees/deploy` 的 detached HEAD，重入零 `checkout`/零 `reset`、绝不随 `trunk` 漂移当前部署提交，完整保留 `.env*`/`*.key` 等私有配置；若误切具名分支，仅在干净非 unborn 时原位 `--detach`。
- **被动开发准备（`clarify` / `design` / `implement`）**：只读输出 `dispatch_hint`（选项见 `$mdf help <cmd>`，`--model` 仅内存覆写）：
  - `clarify`：无仓且不传 `--against` 返回只读澄清提示（传 `--against` 仍验仓），优先委托宿主 `grilling` 或独立质疑者。
  - `design`（可选 `--review` / `--final <ref>`）：按 `dispatch_hint` 读取适用 `design_rules` 路径与 `trust_boundaries` 交执行者做语义判断，不把规则当脚本执行。
  - `implement`：按模块完整 `paths`（兼容单路径 `path`）与实跑命令在单 worktree 执行 Red→Green（禁 `deploy` 树）。
- **`$mdf squash [--dry-run] [--against <ref>] [--base <ref>] [-m <msg>]`**：仅整理当前分支安全未共享线性尾段并强验 `tree` 一致；内置单次有界非交互只读核对明确同名上游，将可达远端 tip 与本地 refs/tags/worktree 纳入全父链保护，在 merge commit 与保护地板处停靠。离线/超时/缺对象/分叉如实告警且不自动 `fetch`。尾段 `< 2` 笔返回 `noop`，显式 `--base` 越界报 `ERR_SQUASH_UNSAFE`。零 `rebase`、零 `force-push`。
- **安全 Worktree 清理边界（`CleanWorktree`）**：仅使用无 `--force` 的 `git worktree remove`；严格保留主树、`deploy` 树、常驻分支、锁树、调用方所在目录树、身份不符或未合入分支、未完 Git 操作（`MERGE_HEAD`/`rebase-merge` 等）、脏工作树/子模块，以及非 `disposable_ignored` 白名单忽略文件与内嵌的 `.env*`/`*.key`/`*.pem`/`id_*` 等大小写不敏感私密凭证。

<!-- SLOT:2:END -->

<!-- SLOT:3:BEGIN -->

## 3. 增量验证、对抗审查与事实对齐（Verify, Review & Fact）

- **正交判定与确定性校验**：`verify`、`cr`、`fa` 三域按各自独立输入指纹正交判定（互不连带击穿），`check` 执行 100% 确定性静态结构与链接校验，聚焦真实工程风险。
- **空集直通与硬隔离**：待检业务义务为空时 `0ms` 静默通过；普通文档、`changes/**`、`CHANGELOG.md`、通用 `AGENTS.md` 与受管薄入口默认硬隔离在应用测试与业务审查之外。
- **双视图隔离与收口末检**：工作区 `W` 与已提交 `H`（`--candidate head`）视图与缓存严格隔离，收口前在最终提交 `H` 上执行确定性末检。
- **缺口重算与零副作用纪律**：缓存缺失或历史改写时自动回退净 diff 重算缺口、永不拒绝续办；所有拒绝与错误路径保持精确机器错误码、标准输出为空且目录与 `.git/**` 零副作用。

<!-- SLOT:3.1:BEGIN -->

### 3.1 确定性检查与增量验证（check / verify）

- **确定性静态检查（`$mdf check`）**：`$mdf check [--full|--strict] [--against <ref>]` 默认按分支增量校验并隔离历史旧账（别名 `$mdf validate` 默认 `--full`），`--full`/`--strict` 覆盖全仓 7 类规则（`config.missing_ref`、`dead_link`、`changelog.invalid`、`unowned_source`、`undocumented_module`、`tracks.empty`、`orphan_fact_doc`）及激活态对称双端 Pin 核验。
- **增量模块验证（`$mdf verify`）**：`$mdf verify [--plan] [--against <ref>] [--full] [--release [--if-declared]] [--confirm-manual] [--no-cache] [--module <name>...] [--require-test <mod>:<test>...] [--jobs <n>] [--no-fail-fast] [--timeout <d>] [--coverage-min <pct>] [--rerun-failed [--junit <path>]] [--candidate <worktree|head>]` 按前后配置、外部契约与正反向 `depends_on` 闭包独立执行 `lint`/`build`/`test`/`coverage`（整仓覆写单次运行，`external_state` 项新验证不复用旧绿灯；`--release` 按发版 suite 选择并仅在等价时跨档复用，禁 `statements` 顶替 `lines`/`branches`；失败输出存私有日志，Unix 取消回收进程组，简单 `go test` 按包精准复跑）。
- **硬隔离与保守展开边界**：无额外必测义务时纯文档与受管薄入口改动零应用测试派发；未归属模块的非隔离根文件（如 `Makefile`、`.github/workflows/*`）自动保守展开全模块验证；配置了 `extra_inputs` 的路径变更仅重算对应模块。
- **缓存与复跑防假绿纪律**：较新失败或有效 JUnit 明确失败（即使退出 0）立即判失败并覆盖旧绿灯，运行期变动不写缓存；`--rerun-failed` 与 `--module` 不冒充完整套件；无必测不强制产 XML、普通 skip 不当失败；必测须在原完整套件内按包实跑通过。

<!-- SLOT:3.1:END -->

<!-- SLOT:3.2:BEGIN -->

### 3.2 增量对抗代码审查（code-review / cr）

- **命令入口**：`$mdf cr`（同义 `$mdf code-review`）支持打包、`--record <file|->`、`--check` 与 `--read-only`（完整选项见 `$mdf help cr`）。
- **增量正交与规则下发**：`code_digest` 绑定 `P_our` 双端 blob、相关上游 `BaseContracts` 与候选生效 `review_rules`（严格隔离 `H` 与 `W`）供 `--record` 原样回传；纯隔离文档无阻断项 `0ms` 直通；`--ours` 改 `base_blob`、改 `review_rules` 或上游契约变更仅触发受影响子集补审；漂移时 `--record` 返回最新差集续办。首轮与增量均按 `dispatch_hint.rules` / `data.review_rules` 直接传递适用 `review_rules` 给只读 Reviewer 做语义审查，不手推范围、不把规则当脚本执行。
- **纯只读分组与取证纪律**：大 diff 输出均衡分组、超大单文件 `hunk_index`、静态 `contract_edges` 与遥测；独立 Reviewer 严格只读（禁写文件、禁跑测试），按文件合并相邻行区间取证。
- **4 态 Finding 收敛门禁**：取 `open | resolved | deferred | disproved` × `P0..P3`（可选 `must_fix: true`）；**唯一阻断条件为 `open` 且（`P0`/`P1` 或显式 `must_fix`）**（子模块脏态不放行）；增量复审附 `deferred/disproved` 摘要，无新事实反证禁重复阻断。
- **只读承诺**：`--against <ref> --read-only [--output <external-path>]` 除指定仓外输出文件外，对工作树、`.git/**`、`<slug>.json` 与 `cr-snapshot/` 100% 零写入。

<!-- SLOT:3.2:END -->

<!-- SLOT:3.3:BEGIN -->

### 3.3 双视图增量事实审阅与更新（fact-audit / fact-update）

- **命令入口**：`$mdf fa`（同义 `$mdf fact-audit`）支持 `[--against <ref>] [--quick] [--read-only] [--record-clean [--note <text>]] [--candidate <worktree|head>] [--model <hint>] [--output <path>]`；`$mdf fu`（同义 `$mdf fact-update`）支持 `[--verify | --close [--note <text>]] [--against <ref>] [--candidate <worktree|head>] [--model <hint>] [<path>...]`；日常交付分支可选执行 `$mdf consolidate [--summary <text>]... [--category <cat>] [--issue <ref>]... [--breaking] [--slug <slug>] [--dry-run] [--check]` 幂等维护 `changes/unreleased/<slug>.md`。
- **双视图增量与故障语义**：`$mdf fa` 按基线与候选视图（`W`/`H`）隔离计算变更影响，空集与无关配置 `0ms` 静默直通，捕获 4 类 `DELETED_SURFACE` 与配置增删契约；未入库 `W` 文件并发变动且对象缺失时报 `ERR_FACT_FAILED`，原位重跑重算即可（普通 I/O 保持 `ERR_INTERNAL`）。
- **文档事实原则与局部闭合**：一条可观察契约只住一页，当前事实不混写未来计划；宿主负责判断文档语义是否与代码行为一致；`$mdf fu --verify` / `--close` 修订落盘后仅自动重检并闭合受影响 `check + fa`（写入跨视图 `fact_digest`，从 `W` 提交至 `H` 自动继承），物理不触发无关 `verify` 或 `cr`。
- **只读与幂等承诺**：`$mdf fa --against <ref> [--quick]` 与 `--read-only` 保证 100% 零本地状态副作用；日常 `$mdf consolidate` 对字节一致的现有片段零写盘、零改 `mtime` 幂等跳过，且 `changes/**` 保持硬隔离不击穿 `verify`/`cr`/`fa` 缓存。

<!-- SLOT:3.3:END -->

<!-- SLOT:3:END -->

<!-- SLOT:4:BEGIN -->

## 4. 交付路由与收口（Routing, PR & Close-out）

- **唯一只读路由函数 `route.Evaluate()`**：`$mdf status`、`$mdf next`（等价 `deliver --once`）、`$mdf deliver`、`$mdf pr` 与 `$mdf merge` 共用唯一纯只读 `route.Evaluate()`，无冗余 `stage_completed` 状态机，零隐式写盘。阶段序严格遵循 `start → [design → design-review] → implement → verify → code-review → [pre-finish] → fact → [consolidate] → check (H) → pr / merge → close-out`。
- **`check` 与 `fact` 严格解耦与 `docs: none` 同义**：`Plan.Fact` 仅由与 `fact.Audit` 100% 数学同义的 `fact.CheckGate` 决定（纯 `docs: none` 变更回落 Stage 2 精确判空或捕获外部链接）；`check.Run(ModeBranch)` 独立归属 `Plan.Check`，`status` 在三域未全绿前不扫描文档，收口前在最终提交 `H` 上执行 `< 20ms` 末检（对称 Pin 失配透传 `ERR_PIN_MISMATCH`，其余违规报 `ERR_CHECK_FAILED`）。
- **编排入口（`$mdf next` / `$mdf deliver`）**：支持 `[--once] [--until <stage>] [--against <ref>] [--yolo] [--pre-finish-handled] [--sudo <reason>] [--hypothesis <text>]`。`--until <stage>` 采用 Exclusive 停靠（在进入 `<stage>` 前停下）；遇 LLM 阶段停于 `awaiting_agent` + `dispatch_hint`；遇 `W != H` 未入库改动停于 `awaiting_commit`（不触发 HEAD 验证、不写 `StallTracker`，绝不因无关草稿强清工作树）；非 `--yolo` 遇对外里程碑（`pr`/`merge`/`close-out`）停于 `awaiting_confirmation`（`--yolo` 绝不自动授予 `--sudo`）。已确证合入的分支零重跑直指 `close-out`（不自动删树，交由 `$mdf close-out` 校验清理授权）；`pr` 模式下 `$mdf deliver --yolo` 提交 PR 时固定以 `NoWatch: true` 返回 `submitted`，`local` 模式下合入后返回 `merged`。停靠时仅可重放的安全只读/续办项放入 `followup_args`/`followup_command`，需授权写动作（`pr`/`merge`/`publish`/`close-out`/`consolidate`）单列 `confirmation_args`/`confirmation_command`（不继承 `--yolo`/`--sudo`，不与普通 `followup_args`/`followup_command` 并存；非 `pr` 仓、仓外或目标不匹配时 `pr watch` 改返 `target_note`，终态可为空）；`pr watch` 保留 `--partial`、`--head`、`--into`、`--branch` 与未交接评论游标，并返 `active_review_ids` + `--handled-review <id>`（仅抑制重复交接、仍等复审）。
- **收尾规则提示（`hooks.pre_finish`）**：有业务改动未合入时（含 `fact` 空/`--yolo`），在 CR 后、`fact` 前（及直调 `pr`/`merge`/`publish` 写前）返 `awaiting_agent` + `--pre-finish-handled` `followup_args`（首次续办保留显式 `--yolo` 并按位置剥离 `--sudo`）；失败保现场，完成后才用该参数（仅本次收尾沿用，不跳检查授权、不跨交付、不传给 `cr`/`fa`/`watch`）；规则有拟交付改动时须先补验并纳入候选。纯文档/已合入不触发，`status` 不消耗。
- **止损与单阶段 `!sudo`**：`StallTracker` 仅在同阶段、同输入摘要、同失败签名且失败规模未缩小连续满 3 轮时报 `ERR_NO_PROGRESS`（改码、换 `--hypothesis` 或缩小失败范围立即重置，等待 CI/评论/审查零扣轮次）；`--sudo <reason>` 仅诚实写入单阶段 `Skips[stage]`（`skipped (!sudo)`，绝不伪造绿灯，不连带跳过后续阶段，内容变更即失效，且永不豁免 `ERR_CONFIG_INVALID`/`ERR_PIN_MISMATCH`）。
- **PR 与 Merge（`$mdf pr` / `$mdf merge`）**：
  - `merge_mode` 正交约束：`local` 仓禁跑 `$mdf pr`（非 `watch`）或给 `merge`/`close-out` 传 `--pr`/`--repo`/`--method`（报 `ERR_INVALID_USAGE` exit 2）。
  - `$mdf pr`（非 `watch`）先在本地完成 `ModeGateH`（`--dry-run` 与前置门禁失败零 `git fetch`、`.git/**` 零写入），通过后先查现有 PR 身份（防异 `BaseRef`/Draft+`--wait-merge` 误推），再非强制 `git push`（禁 `--force`）、幂等新建/更新 PR 并默认串联 `$mdf pr watch`；`$mdf pr watch` 保持零 Token 只读盯盘。
  - `$mdf merge` 在 `local` 模式执行 `--no-ff` 本地双亲合入（禁 `rebase` 与异名 `ff-only`；冲突自动 `merge --abort` 报 `ERR_MERGE_CONFLICT`）；在 `pr` 模式强制核验 `SameRepo && open && !Draft && BaseRef==TargetRef && HeadRef==Branch && HeadSHA==LocalHeadOID` 6 项身份后调平台 API 合并并 fresh `fetch` 确证。
- **合入确证 vs 允许删除（`$mdf close-out`）**：
  - 正式 `CheckLanding` 每次 fresh `fetch` 刷新 `target_tip`：Merge/FF/手动合入按 `is-ancestor(local_head, target_tip)` 确证；Squash/Rebase 按同仓同目标 + `MERGED && head_sha==local_head && is-ancestor(merge_commit, target_tip)` 三条件确证；本地存在领先未推提交 `H2` 时报 `ERR_NOT_MERGED` 严禁删除。
  - 远端已合入即终局（`#42`）：即便删光 `<git-common-dir>/mdf/deliveries/*`，`$mdf close-out` **零次重跑** `verify`/`cr`/`fa`/`check`。
  - 仅自动清理 `$mdf start` 所建且可确认归属的干净同级交付树（含脏文件或 `.env*`/`*.key` 先报 `ERR_WORKTREE_UNCLEAN`）。手工建树、`$mdf to` 建树、重建树或旧版无法确认归属的树会报 `ERR_WORKTREE_PROTECTED`：保留原树并告知用户，不擅自删树或强制清理；仅经用户确认并安全移除后可按原参数续办。
  - 若在待删树内执行：除 `--keep-remote-branch` 或 `--dry-run` 外在 `pr` 模式下先清远端分支，保留脚下目录、本地分支与交付状态以继承原目标分支；转至 `switch_to_dir` 后直接运行 `followup_command`（保留原选项，不手拼）。
  - PR 收口复用本次 fresh fetch 结果，按落后/分叉/领先分别提示本地主干状态与安全同步指引（一致时无提示）；零新增联网、不动主树。

<!-- SLOT:4:END -->

<!-- SLOT:5:BEGIN -->

## 5. 冻结切点发布与维护线（Release & Support）

- **冻结切点建树（`$mdf start release <ver>`）**：从 `trunk` 冻结切点建发版分支与 worktree。`--from` 选切点，`--from-commit` 仅消除对账起点歧义，不放宽同线递增与切点防倒退校验。
- **双基线对账与归档（`$mdf consolidate`）**：聚合 `changes/unreleased/*.md`、`## Unreleased` 与净变更至 `CHANGELOG.md` 和 `changes/<ver>/`，排除完整撤回并保留已润色条目。自动识别 `!`、`BREAKING CHANGE`/`BREAKING-CHANGE` footer、`breaking` 片段与 `Removed`，生成可确认条目与引用（不猜未知链接），并在 `version_advice`/`warnings` 提示最低增幅与来源（稳定版 `major`；`0.x` 项目建议 `minor` 或 `1.0.0`），最终版本由维护者确认；润色时运维/部署变更标 `[运维]`，仅在 URL 核实后补 `[pr#N](url)`/`[mr!N](url)`。
- **离线版本说明与 4 态 QA（`$mdf release-notes`）**：`changes/<ver>/release-notes.json` 存在即自动校验渲染 `changes/<ver>/release-notes-<ver>.html`（缺失静默跳过；字段与覆盖校验见 CLI 报错 `ERR_RELEASE_NOTES_INVALID`）；可显式运行 `$mdf release-notes`（选项见 `$mdf help release-notes`）。
- **发版验收与固定提交打标（`$mdf publish`）**：归档提交 `R` 须通过 `$mdf verify --release`、增量 `code-review`、`fact` 与 `check --full`（`pr` 模式另须 `R` 远端 CI）。若声明 `verification.release.manual`，宿主须逐项核对清单并取得用户针对当前候选的明确确认后运行 `$mdf verify --release --confirm-manual`（禁自动代签，HTML 展示不算验收，换候选自动失效）；再执行 `$mdf publish [<ver>]` 对 `R` 创建并推送 annotated SemVer tag；同提交同正文幂等补齐，轻量 tag 或异提交拒绝不覆写。未 `publish` 前禁提非 `--draft` PR 或合入 `trunk`。
- **发布后合回主干与冲突续办**：`publish` 后 `R` 只读锁定，禁改归档或移 tag。合回已前进 `trunk` 并保 `R` 在祖先链内：纯文档合流仅跑 `check`，涉业务解冲突仅补受影响增量域，通过后合入并 `$mdf close-out`。
- **维护线补丁与纯记录同步（`support/<M.m>`）**：`$mdf start <branch> --support <M.m>` 预检并安全快进后建树（普通 `--from support/<M.m>` 直通）；合入落点 `M` 并过 `verify --release`（含适用人工确认）、`check --full` 与远端 CI 后 `$mdf publish <ver> --target support/<M.m>` 打 patch tag（维护线不支持 `--sudo`）。禁将 `support/*` 回灌 `trunk`；同步记录用 `$mdf consolidate --sync-tag v<ver>` 仅提取 `CHANGELOG.md` 与 `changes/<ver>/**`。

<!-- SLOT:5:END -->

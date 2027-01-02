# 审查分片与边界汇总

本页定义 [code-review](code-review.md) 步骤 2 的分配、证据与复核。普通交付、独立审阅、合流和 CI 共用同一 planner。

## 冻结范围

派发前先固定左端点、右端点、规则与待审路径。普通交付用 `review-prepare`，只读旁路直接用 `review-context`。

- 普通交付和 against 默认覆盖 sourceset 内未忽略的实现变更。先从全部变更提取 `contract_changes`，包括 sourceset 外的契约。
  - 本地 clean 交付另审[测试执行配置变化](incremental-integration.md#区分测试说明与执行配置)。说明页的修复范围见下文。
  - 已落盘轮次的历史重放沿用该轮 plan 记录的选集并核验证据；新派发使用当前测试说明页规则。
- 合流与 catch-up 将 plan.review 原样另存为 JSON，用 `--paths-file` 传给 prepare 和 packet。
  - 保留无归属脚本、CI、lockfile、冲突解决、共享路径与交互面。净 patch 为空时核对 commit、merge 与规则证据。
  - 只补审固定范围，不退勾、不扩大到整条分支。
- verify 修绿、合流及修复窗用 `--single-incremental`。保留父请求、修复前左端点与恢复备注。
- 规则变化时普通增量回到完整首轮，同时带上可恢复的旧问题。损坏的交付账本必须修正，禁止降为无账本。

## 派发响应

仅对本地有账本、未传 `--context-file` 的以下两类 `review-packet` shards 请求检查 `result.skip_review`。

- 交付链的 next 和 repair，包括显式 against 指到有效父轮的 next。
- catch-up 或 incremental-integration 正式冻结的合流，包括无 run 人工基线的独立新目录。

核对成功、operation 和 stage 后先读严格布尔值。字段缺失、错型或与响应矛盾时停止。
无父普通首轮、独立目录的单独 against、只读、无账本和 CI 沿用各自响应，不要求该字段。

| 值 | 行动 |
| --- | --- |
| true | 直接核对 result 中的计划、请求、快照和父证据。files 为空，output_dir 只回显位置。禁止读包、派 Hub 或 native、跑 boundary、verify、recheck 或 Record |
| false | 从实际目录读 plan.json 与分片，按原请求派工或复用已交回执。repair 与 Verify Recheck 只能走这一行 |

- 先验父并分配旧项。仅 clean、无待审变化、无旧项和其他义务时可以 skip。不得从空 diff、files 或上层 review.action 推断。
- skip 不建目录、预览、绑定或验收记录。重试仍从同一父目录重算，保留 clear、指针与已验轮号。
- 目录须不存在或为真实空目录。已有 skip 包或异常绑定时保留现场，不自动解锁。锁忙稍后重试。
  真实包按原请求续办。规则切换和合流替换仍须保全原证据并独立授权。

## 合流逐路径分配

仅本地 incr-cr 和 catch-up 使用下列分类。入口和 review-prepare 给保守 preview，history_verified 为 false。
按[派发响应](#派发响应)取实际计划。保留原始 review 的 paths、interaction、reasons 和全部 Git 证据。

| classification.paths 的 kind | 依据 | 负责人 |
| --- | --- | --- |
| changed | 存在性、类型、mode、OID、Git 分层或 patch 有变化 | 2A |
| required_zero | 净变化为零，仍有独立义务或证据不足 | 2A |
| reference | 完整历史、可信双亲、固定端点文本、唯一相同归属和交互检查均已证实 | 独立 2B |

- Core 以本次入口实取的对端、有序双亲和固定 target_ref_oids 重放。仅推进 ref 不改变旧 plan。
  - pre_left 的原 incoming 触及均早于或等于 base 可达范围，本轮所有父线都无普通修改或 merge 解决触及。
  - upstream_restore 仅由上游普通文本同 mode 修改后还原。fast-forward、同名远端身份或零字节 patch 不足以证明来源。
  - 共享、本支修改、冲突、旧问题、契约、规则、ignore、归属歧义和途中结构变化保留逐文件复核。
- net_increment 和 size.files 仍含全部冻结路径。只用前两类计算容量及 over_capacity_dimensions。
  - 没有逐文件路径但仍有义务时，保留一个 paths 为空的 standard 证据槽。
  - commit_evidence 超预算时按 indexes 顺序读 index-<digest>.json，将 items 字符串按序拼接为原始 JSON。
- 分组在派发前固定。interaction.block 的 paths_sha256 定位本组 index-<digest>.json。
  - peers 按序指向对端块描述符清单，按同 module 或任一方向传递依赖核对。shared_sha256 定位共享路径。
  - 无关联对端时仍核对固定 modules、双方路径和依赖。历史组只留在原报告，不带入当前检查集。
  - 交互证据须含本组精确路径加正行号，或完整固定 OID 加冒号与本组路径。仅无路径 merge 组可用组内完整 commit OID。

## 容量与派发

以 Git 对象计算三维净增量。下表阈值保留体积标记和原有回执要求，不决定人数。

| 指标 | 上限 | 度量 |
| --- | --- | --- |
| diff_lines | 1000 | numstat 新增与删除行之和 |
| text_files | 25 | 非 binary 文件数 |
| diff_bytes | 65536 | 精确过滤后 unified diff 的 UTF-8 字节数 |

- dirty 按 left → index、index → worktree、untracked 分层累加。同路径某层为 binary，保留其他层文本行数。
  - binary 仍进覆盖集，核对两端 blob OID、大小与类型。冲突 index 须先解决。
- 固定协议、项目规则、AGENTS.md 与一份 modules.yaml 计入 `fixed_overhead_bytes`，不参与切片。
  - 输入上限已给输出预留空间。2A 为 256 KiB，2B 每页和 CI Owner 各 128 KiB，计完整 JSON。
  - 本地按 Hub 的实际封装计算路径、submit 参数、身份、指纹和最长 worker_id 开销，再为派发时填写的文字预留 1 KiB。
    先按剩余字节索引化提交证据或分页。dispatch 和 claim 仍校验完整输入，超长说明无法容纳时须精简说明。
  - 2A 清单与必要材料封装后仍超限时报错，不截断、不加片。
- 本地仅在 Owner 对本次容量保护明确授权 `!sudo` 时使用 `--no-capacity-guard`。
  记录 `capacity_waived: true` 与 `skipped (!sudo)`，不得声称容量合规。CI 不提供豁免。

F 是本轮 2A 逐文件审查的 direct 去重路径数，含 binary。合流只计 changed 与 required_zero。N 取冻结的 roster.reviewers。
按下表从上到下匹配。可用并发只决定同时开工数。

| 条件 | plan.mode | 分派 |
| --- | --- | --- |
| F = 0 且无义务 | skip | 0 人。CI 材料缺失或阻断未清仍不得 pass |
| F = 0 且有 dirty、force、规则变化、旧项或其他义务 | standard | 1 人核对证据 |
| 无 roster、独立 against 或只读、合流、指定单人增量 | standard | 1 人全审本轮 2A 范围 |
| partition | 多片 sharded，单片 standard | 恰 min(N, F) 个非空片，每人一片，每条路径恰归一人 |
| replicate | standard | N 人互盲各审全部 F 条路径，即使 F 小于 N |

- 实际人数为 size.reviewers = len(plan.slots)，不得改写交付 roster。
- 用逗号或顿号分隔的模型描述按槽位轮转，2B 取首项。本地由宿主解析具体模型。
  - [CI](ci-review.md) 使用 runner 的 CLI 模型配置，不将描述传给 `--model`。

## 内聚分配

Core 按路径计算分桶和排序。不得按行均切或轮询。

1. 用 sourceset 和 contracts 两种匹配规则确定有效归属，按各 module 的 ignore 去除无效归属。
   - 重叠路径先比较字面前缀段数，再比较非通配字符数。唯一最高者归该 module，并列归 shared 桶。
   - 所有重叠均记入 `shared_overlaps`。无归属路径记为 `_unowned`，按顶层目录分组。
2. 按 depends_on 的 DFS 序、桶和路径排序，未归属放最后。按剩余工作量选连续切点，等距时优先保留 module。
3. 先满足人数，再兼顾内聚与均衡。单文件不拆。同一小 module 的 5 个文件在 N = 3 时也分 3 片，每片 module 数不限。
4. 槽位依次为 r1、r2 等。standard 的 shard_id 为 full，分片为 s01-… 等。shard_digest 绑定路径与内容。

## Step 2A 只读盲审

运行 `python3 -B "$MDF_ROOT/scripts/mdf.py"`，后接以下子命令。每轮使用独立目录，存于仓外或已忽略的 `.mdf/tmp/`。

1. 普通交付用与 prepare 相同的参数执行 `review-packet --repo <repo> --output-dir <run>`。
   - 显式 against 与只读先执行 `review-context --repo <repo> --against <sha> --output-file <ctx>`。
   - 再用 `review-packet --repo <repo> --context-file <ctx> --output-dir <run>`，所有文件放仓外。只读禁走 Hub。
2. 按[派发响应](#派发响应)分流。有包时主 Agent 仅读摘要与 plan.json。按[独立审查](code-review.md#独立审查)组装本槽任务，保留对应的 shard-rN.json。
   - 每槽只接收本槽路径、固定版本、规则、测量、旧项与必要证据引用。controller 保留内部 diff 供 CI Owner 取证。
   - 按[共用协议](reviewer-protocol.md)逐路径自取固定对象与 diff，按需分窗读完。缺少必需对象不得改读当前 HEAD 或放行。
   - dirty 以包内规则为准。按 layers 的存在性、mode 与 run_dir 中的只读内容分别核对 left → index、index → worktree 和新增文件。
3. 主 Agent 将回复写入 `reports/rN.json`，按适用 schema 的 reviewer 加 `packet_sha256`。逐项核对路径、规则和槽位。
   - handoff_digest 仅含 exported_changes 和 boundary_hints 两个数组。每组至多 30 条，每条 1–240 字符。
   - 槽间互盲，禁止修改 checkout、运行 tests 或读取其他本轮报告。不得把全量 context 交给任何 reviewer。

## Step 2B 边界汇总

每个非 skip 轮在全部 2A 齐备后都运行 `review-packet --repo <repo> --output-dir <run> --stage boundary`。Core 重算 snapshot_digest，复核分层文件与回执。漂移、缺失或未审完均拒收。

- 仅以下任一项非空时派独立只读 2B。历史边不自动进入本轮。
  - 本轮静态边，或分给 2B 的旧 finding。
  - 任一槽的 boundary_hints。
  - sharded 多片中任一槽的 exported_changes。standard 含 replicate，即使另有义务也不追加 export 的 check。
- 核对以下 5 类静态边。身份只绑定版本、种类、两端和契约或引用，与片号无关。
  - module_dependency 仅在 sharded 下取实际有向依赖，包括同一 module 拆片后的未改依赖。contract_change 保留未变的反向消费方。
  - shared_overlap 覆盖重叠归属。cross_shard_move 只接受两端 blob OID 完全相同的跨片移动。
  - integration_interaction 核对合流双方路径、共享改动、上游与未知 merge。
- `boundary_required: false` 时填 executed=false、空数组。否则独立只读 reviewer 读取 boundary-packet.json。
  - 超限先将契约 diff 换成路径与 hunk 头，再按边、旧项分页。索引列出有序页指纹或其总摘要。
  - 只有旧项的页仍须 executed=true、checks=[]。逐页精确覆盖 assigned_previous_findings。
  - native 每页另开隔离上下文，只交本页 boundary-<i>.json、授权索引、Git 锚点与下一个新 finding 序号。禁止注入前页结论。
  - 只允许核对边、handoff 和旧项引用的路径。按需只读 grep、`git diff <left> <head> -- <path>` 或 `git show <ref>:<path>`，包括目标侧独有文件。
  - 核对接口契约、数据流转、错误传播与共享状态。每个 expected_boundary_ids 成员恰有一条 checks，证据含 path:line 或 ref。
    动态条目使用 `hint:rN:0`、`export:rN:0` 起的索引。result 为 ok、finding 或 not_applicable。
- 主 Agent 兜底时在回执和终稿标记 `independence_degraded: true`。单页保存 reports/boundary.json，附 packet_sha256。
  - 多页交 reports/boundary-<i>.json，附从 1 开始的 page_index 和本页 packet_sha256。新 finding 连续编号。
  - Core 在验收时按页序复核并生成绑定总指纹的 reports/boundary.json。先验父轮再进入 repair 或 next。
  任何 2A 补交或重跑后须重新生成边界包并复核，不复用失效回执。

## 合流派发与验收

本地 clean 完整交付的非 skip 首轮和增量均须用 review-record --run-dir 验收回执。缺 run、断链或缺必需回执均拒录，保留 clear 和实例指针。
优先放在已忽略的 .mdf/tmp/review/<run>/，也可在仓外保留。直至合流完成都要保留父链和修复链。

1. 从 Git common dir 的 mdf/review-runs/ 实例指针或上次合流已验目录找回末次 repair 或原 run。
   - 只用成功记录的完整交付根。必须重放全部回执。目录、clear、勾选或摘要不能替代回执。
   - 完整根之后若有已验 Verify Recheck，从完整根逐段回放链接，父目录取末次已验 Recheck 的 last。局部轮不得提升为完整根。
   - 父链缺证即停止。已验合流之后不得另开主链 Recheck，改从已验合流目录的 next 按原增量入口续办。
   - 完整交付打包时固定目标 refs。回放保留当时仅在本支可达的提交，防止上游后来吸收侧线导致误减审。
   - 合流时，撤销过的契约改动仍由 2B 核对。只有净变更可作为旧项的修复依据。
   - 允许无 run 的已闭合基线，由主 Agent 核实已提交终稿声称通过、清单齐全、未解决为空、原阶段完成且无在途修复。
     逐项复查已采纳与待跟进项。使用独立新目录，整条链均无减审资格。缺失必需父轮、清单或边界证据时停止补证。
2. 执行下列 shards 命令。按[派发响应](#派发响应)分流。true 时回原入口继续 Verify、Fact、收敛与目标核查。
   false 时按本页两阶段验收回执，再执行 verify。repair 后、提交验收结论前及最终完成前按最新 clean HEAD 重验。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" review-packet --repo "$REPO_ROOT" --single-incremental \
  --against "$BASE" --paths-file review.json --output-dir "$PARENT/next"
```

仅在 `result.skip_review` 为 false 且已交齐回执时执行下列命令。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" review-packet --repo "$REPO_ROOT" --stage verify --output-dir "$PARENT/next"
```

- 已绑定后新增实现或再次合流，重新执行原入口，按原 base 覆盖当前增量。在被替换轮末次目录的 next 继续。
  - 尚未交齐的槽无需补造回执。复查全部在案旧项与已交的新发现。已验的历史、已观察的回执或索引缺失时先恢复证据。失败 check 仍约束合流分类和修复范围。
  - 请原地保留 run。Core 用内容与 mtime 核对交卷，复制或改写 mtime 会使回执失效。
- shards 完整落盘才绑定本轮。verification.json 的 valid 仅证明机械覆盖，不替代语义裁定、修复和 smart 验证。
- 合流仍审 C..D，从最后有效父轮 last 下空 next 派发。next 与验收尾段逐 commit 仅允许本交付材料、纯事实 Markdown、.mdf/evidence.lock 和根 CHANGELOG.md。
  - 材料限 objectives.md、code-review.md、fact-audit.md、CHANGE.md，以及 branch、catch-up、incremental-integration 的验证报告。
    另允许当前交付目录直属的 verification-report.md 与 delivery-summary.md，仅新增或修改。
  - PRP 的 ready→implemented 只认成功 consolidate 写下的证明原件，按原始 Git blob 核对；不能证明的转换不得算材料。
  - release 与 hotfix 的首次归档提交须把本交付搬入版本目录。manifest 只把 latest_release 改为本版本。
    delivery.json 身份不变，hotfix 可写入本版本。版本根 Change 须在该提交新增且身份相符，否则拒绝整笔提交。
  - 该提交内，上述材料按原规则接受，内容可同时修改。另接受随本交付搬迁的文件、commit-notes.json、release 的 child 目录搬迁，
    以及 docs/proposals 与 docs/bugs 的处置。其他文档只接受把链接目标改到归档位置。
  - release 与 hotfix 另接受 release-notes.json、归档后的版本说明页和 slug hotfix 的首次定版。
    release 还接受 release-reconciliation.md 与 child 的 CHANGE.md。维护线以外的发布交付接受 bug-close.md 和 bug close 的状态转换。
  - 禁止 merge、实现、测试、工具或验证配置、规则、契约、可执行或特殊文件。改后撤销也须重审。
- 合流 untouched_path 按原路径或精确移动目标是否真变更判定。resolved 须引用 changed 或 contract_changes 的准确 path:line。

## 定向重审与收口

使用已验收的上轮报告和草稿。CI 从 Git 逐轮回放 history 并校验身份、覆盖和裁定。禁止提供外部计划代替证据。

- 本地后续增量在上轮已验收目录内以 next 为输出目录。若有修复，以上轮最后一次 repair 目录为准。
  本实例有父轮时，即使其他分支改写共享 clear，也从本实例继续。review-prepare 只供预览，禁止另起无父目录。
  Core 从固定端点重算历史计划并校验回执。以验父并路由旧项后的 `result.skip_review` 判定是否派工。
- 每个新 finding 使用 `r<轮次>-<slot_id>-f<序号>`，边界槽为 boundary。旧项合并两阶段全部 findings，不按裁定过滤，ID 不得重复。
  保全旧包后完整重审沿用轮次。新项避开已交 ID，不能以关闭旧项再用原 ID 表示新项。
- 原 ID 完整匹配 `r[1-9][0-9]*-boundary-f[1-9][0-9]*` 的恒归 2B。转派和复开不改变来源。
  - 其余先按精确移动目标或原路径选 2A，再按所属 module 选。同级取首槽，均未命中交可分页的 2B。
  - module 只用于选人。映射后的路径不在本轮变化的 review paths 和 contract_changes 并集中即为 untouched_path。
  - 真空 diff 仍有旧项时保留一个空路径、空 module 的 2A 槽。旧项全交 2B，不得判已修。
- 每项恰好复核一次。resolved 或 not_applicable 要有可定位证据。untouched_path 解决须引用本轮变化路径，含 sourceset 外的契约。
  deferred 与 reopened 均保留原 ID、级别和完整证据，不占新序号。仅前者可按[裁定规则](reviewer-protocol.md#影响与复核)继续延后。
  reopened 由裁定方按同一规则决定 must_fix、follow_up 或 disproved。
  各槽或页的 parent_adjudications 与旧项并列，按 ID 提供父裁定摘要，单条最多 512 B。未决和缺失不等于已延后。
- 修复提交后用 `--against <原审查 HEAD> --single-incremental --output-dir <run>/repair` 重走两阶段，复核旧项并只审本轮变化及本轮边界。
  - 修复须触及上轮 finding 或结果为 finding 的边界所指文件，含证据引用、契约、边界两端和精确移动目标。
  - [独立补审](code-review-repair.md#恢复与独立补审)核准的路径也计入本窗相关范围。
    实际净变化强制纳入分片与回执，含 sourceset 外或命中 ignore 的可审文件。专用根不享受此例外。
  - 本地交付 clean `repair` 另将直接父轮 finding 自身在本窗净变化、且原本未入选的可审路径补入本轮 `paths`。
    文档只补入符合上述条件的普通测试说明页。规则路径、收口材料与 module `ignore` 不自动补入。
    补入后对应旧项 `untouched_path=false`。责任槽核对 testing_diffs 的 patch 和变化行，纯删除查左侧行号。
    `exact_moves` 按扩围后的入审路径计算路由；仅当发生补入时另记 `permission_moves`，准修仍按原选集，扩围映射不反向授权。
  - 仅可附带测试与收口记录。多轮在上轮目录继续追加 repair。未触及片不重派。验证只跑适用 module 的 smart。
- 完整交付收口用 `review-record --run-dir <run>` 及 [Record 参数](code-review-repair.md)。保留首次目录至收口。
  - 核对 plan_sha256、全部必需回执、修复窗和终稿记录。不得夹带无关改动。
  - skip、dirty 起审、只读、显式 against、verify 或合流局部轮均不推进 clear。
  - 终稿去掉全部 commit SHA，保留规则指纹、分片与边界结论、裁定及正式回归证据。不创建 gates/code-review.json。

## 轻量验收

固定版本、范围、roster 与可用并发，对照派发和回执中的片数、规则重复加载、逐路径覆盖与必要 2B 结果。

- 从首次派发起分别量到最后一个 2A 开工、全部 2A 有效交卷、必要 2B 验收完成。区分排队和审查总耗时。
- 缺失数据标未测。回执只证明申报覆盖，理论批次不能证明提速。

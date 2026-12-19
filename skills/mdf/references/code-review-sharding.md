# 审查分片与边界汇总

本页定义 [code-review](code-review.md) 步骤 2 的分配、证据与复核。普通交付、独立审阅、合流和 CI 共用同一 planner。

## 冻结范围

派发前先固定左端点、右端点、规则与待审路径。普通交付用 `review-prepare`，只读旁路直接用 `review-context`。

- 普通交付和 against 只覆盖 sourceset 内未忽略的实现变更。先从全部变更提取 `contract_changes`，包括 sourceset 外的契约。
- 合流与 catch-up 将 plan.review 原样另存为 JSON，用 `--paths-file` 传给 prepare 和 packet。
  - 保留无归属脚本、CI、lockfile、冲突解决、共享路径与交互面。净 patch 为空时核对 commit、merge 与规则证据。
  - 只补审固定范围，不退勾、不扩大到整条分支。
- verify 修绿、合流及修复窗用 `--single-incremental`。保留父请求、修复前左端点与恢复备注。
- 规则变化时普通增量回到完整首轮，同时带上可恢复的旧问题。损坏的交付账本必须修正，禁止降为无账本。

## 合流逐路径分配

仅本地 incr-cr 和 catch-up 使用下列分类。入口和 review-prepare 给保守 preview，history_verified 为 false。
实际派发读取 review-packet 生成的 plan.json。保留原始 review 的 paths、interaction、reasons 和全部 Git 证据。

| classification.paths 的 kind | 依据 | 负责人 |
| --- | --- | --- |
| changed | 存在性、类型、mode、OID、Git 分层或 patch 有变化 | 2A |
| required_zero | 净变化为零，仍有独立义务或证据不足 | 2A |
| reference | 完整历史、可信双亲、固定端点文本、唯一相同归属和交互检查均已证实 | 独立 2B |

- Core 以本次入口实取的对端、有序双亲和固定 target_ref_oids 重放。仅推进 ref 不改变旧 plan。
  - pre_left 的原 incoming 触及均早于或等于 base 可达范围，本轮所有父线都无普通修改或 merge 解决触及。
  - upstream_restore 仅由上游普通文本同 mode 修改后还原。fast-forward、同名远端身份或零字节 patch 不足以证明来源。
  - 共享、本支修改、冲突、旧问题、契约、规则、ignore、归属歧义和途中结构变化保留逐文件复核。
- net_increment 和 size.files 仍含全部冻结路径。只用前两类计算 2A 的工作量。
  - 没有逐文件路径但仍有义务时，保留一个 paths 为空的 standard 证据槽。
  - commit_evidence 超预算时按 indexes 顺序读 index-<digest>.json，将 items 字符串按序拼接为原始 JSON。
- 分组在派发前固定。interaction.block 的 paths_sha256 定位本组 index-<digest>.json。
  - peers 按序指向对端块描述符清单，按同 module 或任一方向传递依赖核对。shared_sha256 定位共享路径。
  - 无关联对端时仍核对固定 modules、双方路径和依赖。历史组命中时沿用旧 ID 和当时的 Git 锚点。
  - 交互组的 locations 须含本组精确路径和冻结定位，不能用其他组或仅对端的地址替代。无需在正文重复已核实的定位。
    无结构化定位时，证据须含本组完整 path:line 或固定完整 OID:path。无路径 merge 组必须引用组内完整 commit OID。

## 容量与派发

先确定整轮的必审清单 D。只在 clean、D 为空且无规则、旧项或合流义务时 skip。D 为空但仍需审查时派一个 standard 证据槽。

| D 非空时的请求 | 2A 计划 |
| --- | --- |
| single、修复窗、verify 修绿、incr-cr 与 catch-up | 单人审本轮 D |
| 交付 replicate | N 个 reviewer 各自审完 D |
| 交付 partition | 最多 N 个互斥槽 |
| 独立 against、只读、无账本与 IG | 缺省 1 个槽，显式 `--max-shards M` 最多 M 个。M 大于 1 时按 partition |

- 仅实际互斥且非空的多个槽使用 sharded。其他需审计划为 standard。size.reviewers 为实际槽数。
- 交付模型按槽位轮转，2B 取首项。并发上限只影响排队，不改变计划。
- 每份 2A 输入上限 384 KiB。每页 2B、索引和 CI Owner 各 128 KiB。交互组和索引分组沿用 64 KiB。
  - 按最终顺序及默认分隔符计算 json.dumps(body, ensure_ascii=False) 的 UTF-8 字节 J，含内嵌 header、转义和完整指纹。
  - 本地 Hub 按真实目录、submit、身份与最长 Worker 计算外壳，至少预留 8192 B，已含 1 KiB 动态说明。
    独立请求和直接 CI 不扣 Hub 外壳。各消费方式独立计量取最大值。超限停止，不扩槽或截断。
  - 在首次派发前预检全部槽。独立原生 packet 和 Codex stdin 仅计 J，Hub 仅加一次适用外壳。重试时只复用文件集合、顺序与摘要均匹配的索引。
  - Codex argv 提示与 schema 单列实际字节，计入模型窗口。上一页验收后，用下一 finding 的真实序号复核本页预算再调用。超限的 Owner 交人工裁定。

## 内聚分配

净 diff 行数、文本文件数与字节数仅用于估计负载。binary 不计文本文件。每个维度总量为零时忽略该维度。

1. 按 sourceset 特异性决定有效归属。并列最高归 shared，重叠记入 shared_overlaps。
   按依赖 DFS、归属桶、父目录和原始路径排序。shared 取最早归属。无归属按顶层目录放最后。
2. 设 n 为路径数，k 为人数上限与 n 的较小值。每路径权重取各维度 `ceil(n × 本项 / 总量)` 的最大值，至少 1。
   总权重 T。桶重不超过 `ceil(T/k)` 时整桶为单元。更大时仅按不同父目录分组，同一目录的直属文件保持在一起。
3. S 取 k 与单元数的较小值。第 j 个切口须给后续槽各留一个单元，使 `abs(S × 前缀权重 − j × T)` 最小。
   并列优先桶间，再选较早位置。槽按顺序编号 r1、r2 等。文件、目录和模块大小不会增加人数。

## Step 2A 只读盲审

主 Agent 固定本轮起点 L、HEAD、规则、原始请求与身份。下列子命令均由 `python3 -B "$MDF_ROOT/scripts/mdf.py"` 执行。

1. 完整交付用与 prepare 相同的参数执行 `review-packet --repo <repo> --output-dir <run>`。目录须独立。
   - 只读用 `review-context --repo <repo> --against <L> --max-shards M --output-file <ctx>`。
     再用 `review-packet --repo <repo> --context-file <ctx> --output-dir <run>`，不重复传 M。
   - 非只读独立根用 `review-packet --repo <repo> --against <L> --max-shards M --output-dir <run>`。
     保留原始 L、M、HEAD 与交付实例。独立根和修复后代全部位于仓外，均禁走 Hub，不推进 clear。
2. 按 [公共派工头](dispatch-header.md) 提供本槽 shard-rN.json。只发规则、版本清单、测量、旧项与契约指针。
   - 若有 item_pages，按顺序读取同目录 index-<sha256>.json。核对全局起止序号、摘要与完整条目数。
     measurement 的索引同样读取。物理分页和目录不改变逻辑分配。清单不可访问或不完整时停止。
   - clean 读取 left 与 head 的固定 Git 对象。dirty 分别读 left → stage 0、stage 0 → 工作树、absent → untracked。
     核对类型、mode、OID 与原始字节。禁止跟随符号链接。删除读旧侧，重建另核新侧，同路径不得分给两人。
   - 逐比较按 content、deleted_from_left、metadata_only 或 required_zero 取证。固定版本不可读时报告未完成。
     脏工作区的 versions.json 绑定本次现场。领取、交卷和收口前后复核快照。漂移即停止并重新冻结。
3. 每槽独立完整交卷一次，主 Agent 保存 reports/rN.json。按 [协议](reviewer-protocol.md) 核对 reviewed、unreviewed 和 boundary_checks。
   - 每个槽独立完成全部分配，未审项不得通过。复核失败重交整槽，重算 2B，不能拼接多次回复。
   - handoff_digest 仅含 exported_changes 与 boundary_hints。每组最多 30 条，每条 1–240 字符。

### 只读 against 的原生派发

主 Agent 按安装的 MDF_ROOT 运行下列命令。PACKET 是本槽或本页绝对路径，NEXT 是下一新 finding 序号，初始为 1。
在填实的公共派工头与白盒 opening 后逐字追加 instructions。每槽或页新开隔离会话，不继承主会话解题过程。

```bash
PYTHONPATH="$MDF_ROOT/scripts" python3 -B - "$PACKET" "$NEXT" <<'PY'
import json, sys
from pathlib import Path
from mdf_core.reviewing.dispatch import native
print(json.dumps(native(Path(sys.argv[1]), int(sys.argv[2])), ensure_ascii=False))
PY
```

- 使用同一 pin 的 against-review-report.schema.json。按角色提取 schema(against=True, part="reviewer") 或 boundary_review 和所需 $defs。
  只允许 json.dumps(..., ensure_ascii=False) 的 UTF-8 全文内联，不以地址、摘要或示例代替。
- 按槽或页记录原始指令、pin、packet_sha256、schema_bytes 与 schema_sha256。实收须匹配全文和授权材料。
  单列实际派工头、opening、地址、输出约束和 schema 字节，计入模型窗口，不计入 J。不可见封装记未知。
- 保存未经编辑的原始回复。调用工具前、中、后禁发进度文字。只交单一 JSON object。
  用 reviewer_cli.read_json 拒绝重复键、前后缀、围栏和截断。按子 schema 验收，禁止剥壳、修补、代签或混合多次提交。
  2A 原件含 packet_sha256，原样写入 reports/rN.json，逐份对应 shard_reports。

## Step 2B 边界汇总

全部 2A 齐备后运行 `review-packet --repo <repo> --output-dir <run> --stage boundary`。Core 先重算快照和回执。

- 先独立分配合流、reference、历史边和边界旧项。新旧同一 ID 只交独立 2B。
  - standard 的新契约和共享路径由每个全量副本自检。只有这些边或普通 handoff 时不派独立 2B。
  - sharded 的跨片依赖、移动、契约和共享边由独立 2B 负责。仅 sharded 或存在独立边时追加动态 handoff。
- 核对以下 5 类静态边。身份只绑定版本、种类、两端和契约或引用，与片号无关。
  - module_dependency 取实际有向依赖。contract_change 保留未变的反向消费方。
  - shared_overlap 覆盖重叠归属。cross_shard_move 只接受两端 blob OID 完全相同的跨片移动。
  - integration_interaction 核对合流双方路径、共享改动、上游与未知 merge。
- `boundary_required: false` 时填 executed=false、空数组。否则独立只读 reviewer 读取 boundary-packet.json。
  - 每页携带完整 rules，计入单页预算。契约用固定版本指针。按边和旧项分页，索引绑定有序页指纹。
  - 只有旧项的页仍须 executed=true、checks=[]。逐页精确覆盖 assigned_previous_findings。
  - native 每页另开隔离上下文，只交本页 boundary-<i>.json、授权索引、Git 锚点与下一个新 finding 序号。禁止注入前页结论。
  - 只允许核对边与 handoff 引用的路径。按需只读 grep、`git diff <left> <head> -- <path>` 或 `git show <ref>:<path>`，包括目标侧独有文件。
  - 核对接口契约、数据流转、错误传播与共享状态。每个 expected_boundary_ids 成员恰有一条 checks，按[回执协议](reviewer-protocol.md#每槽回执)定位。
    动态条目使用 `hint:rN:0`、`export:rN:0` 起的索引。result 为 ok、finding 或 not_applicable。
- 原生 2B 只交符合 boundary_review 的纯对象，不传 packet_sha256 或 page_index。主 Agent 兜底须在回执和终稿标记 `independence_degraded: true`。
  - 主会话保留原件，用 packet_files.bind_boundary(ctx, page, raw, number) 验真，取本地副本及下一序号。
    单页副本在 reports/boundary.json 只追加本页 packet_sha256。
  - 多页副本写入 reports/boundary-<i>.json，主会话附从 1 开始的 page_index 和本页 packet_sha256。新 finding 连续编号。
  - Core 在验收时按页序复核并生成绑定总指纹的 reports/boundary.json。先验父轮再进入 repair 或 next。
  - 只读多页用 packet_files.aggregate_pages(ctx, pages, rows) 校验页序和绑定，降级标记取逻辑或。总表另绑总指纹。
    against 仅剥离本地追加字段，逐字段对照原件汇总 checks 和全部 findings。无独立义务时用 report.empty_boundary(ctx)。
  - 任何 2A 补交或重跑后须重新生成边界包并复核，不复用失效回执。

## 合流派发与验收

首轮完整交付即使为 standard，也必须用独立 run 并以 review-record --run-dir 收口。
优先放在已忽略的 .mdf/tmp/review/<run>/，也可在仓外保留。直至合流完成都要保留父链和修复链。

1. 从 Git common dir 的 mdf/review-runs/ 实例指针或上次合流已验目录找回末次 repair 或原 run。
   - 只用成功记录的完整交付根。必须重放全部回执。目录、clear、勾选或摘要不能替代回执。
   - 完整交付打包时固定目标 refs。回放保留当时仅在本支可达的提交，防止上游后来吸收侧线导致误减审。
   - 合流时，撤销过的契约改动仍按分配核对。只有净变更可作为旧项的修复依据。
   - 允许无 run 的已闭合基线，由主 Agent 核实已提交终稿声称通过、清单齐全、未解决为空、原阶段完成且无在途修复。
     逐项复查已采纳与待跟进项。使用独立新目录，整条链均无减审资格。缺失必需父轮、清单或边界证据时停止补证。
2. 执行下列 shards 命令，按本页两阶段验收回执，再执行 verify。repair 后、提交验收结论前及最终完成前按最新 clean HEAD 重验。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" review-packet --repo "$REPO_ROOT" --single-incremental \
  --against "$BASE" --paths-file review.json --output-dir "$PARENT/next"
python3 "$MDF_ROOT/scripts/mdf.py" review-packet --repo "$REPO_ROOT" --stage verify --output-dir "$PARENT/next"
```

- 已绑定后新增实现或再次合流，重新执行原入口，按原 base 覆盖当前增量。在被替换轮末次目录的 next 继续。
  - 尚未交齐的槽无需补造回执。复查全部在案旧项与已交的新发现。已验的历史、已观察的回执或索引缺失时先恢复证据。
  - 请原地保留 run。Core 用内容与 mtime 核对交卷，复制或改写 mtime 会使回执失效。
- shards 完整落盘才绑定本轮。verification.json 的 valid 仅证明机械覆盖，不替代语义裁定、修复和 smart 验证。
- 合流 next 与验收尾段逐 commit 仅允许本交付材料、纯事实 Markdown、.mdf/evidence.lock 和根 CHANGELOG.md。
  - 材料限 objectives.md、code-review.md、fact-audit.md、CHANGE.md，以及 branch、catch-up、incremental-integration 的验证报告。
  - 禁止 merge、实现、测试、工具或验证配置、规则、契约、可执行或特殊文件。改后撤销也须重审。
- 合流 untouched_path 按原路径或精确移动目标是否真变更判定。resolved 须引用 changed 或 contract_changes 的准确 path:line。

## 定向重审与收口

使用已验收的上轮报告和草稿。CI 从 Git 逐轮回放 history 并校验身份、覆盖和裁定。禁止提供外部计划代替证据。

- 本地后续增量在上轮已验收目录内以 next 为输出目录。若有修复，以上轮最后一次 repair 目录为准。
  Core 从固定端点重算历史计划并校验回执，核对与本轮左端点之间只有收口记录。分派以本轮 plan.json 为准。
- 每个新 finding 使用 `r<轮次>-<slot_id>-f<序号>`，边界槽为 boundary。旧项合并两阶段，ID 不得重复。
- 边界旧项优先交 boundary。其他项按移动目标或原路径、所属模块、计划首槽依次确定唯一复核人。
  真实路径本轮未净变时标 untouched_path。无归属命中时优先交适用的独立边界槽。
- 每项恰好复核一次。resolved 或 not_applicable 要有可定位证据。untouched_path 解决须引用本轮变化路径，含 sourceset 外的契约。
  reopened 保留原 ID、级别和完整证据，不得 pass。
- 主 Agent 完成逐项裁定后，在修改前用 `review-packet --repo <repo> --output-dir <run> --stage adjudicate --accept <ID>` 冻结采纳依据。
  - 多项重复 --accept。保留父轮 repair-basis.json、原始请求和全部回执。后续重交、替换裁定或跨父复用均须重新核验。
- 修复提交后用 `--against <原审查 HEAD> --single-incremental --output-dir <run>/repair` 重走两阶段，只审变化和关联边界。
  - 修复须触及已采纳 finding 的目标、已核实因果位置、关联失败边的实际文件或精确移动目标。自由文本不授权。
  - 仅可附带测试与收口记录。多轮在上轮目录继续追加 repair。未触及片不重派。验证只跑适用 module 的 smart。
- 完整交付收口用 `review-record --run-dir <run>` 及 [Record 参数](code-review-repair.md)。保留首次目录至收口。
  - 核对 plan_sha256、全部必需回执、修复窗和终稿记录。不得夹带无关改动。
  - skip、dirty 起审、只读、显式 against、verify 或合流局部轮均不推进 clear。
  - 终稿去掉全部 commit SHA，保留规则指纹、分片与边界结论、裁定及正式回归证据。不创建 gates/code-review.json。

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

## 容量与派发

以 Git 对象计算三维净增量。任一维度严格超过下表阈值就分片。阈值固定在 Core。

| 指标 | 上限 | 度量 |
| --- | --- | --- |
| diff_lines | 1000 | numstat 新增与删除行之和 |
| text_files | 25 | 非 binary 文件数 |
| diff_bytes | 65536 | 精确过滤后 unified diff 的 UTF-8 字节数 |

- dirty 按 left → index、index → worktree、untracked 分层累加。同路径某层为 binary，保留其他层文本行数。
  - binary 仍进覆盖集，核对两端 blob OID、大小与类型。冲突 index 须先解决。
- 固定协议、项目规则、AGENTS.md 与一份 modules.yaml 计入 `fixed_overhead_bytes`，不参与切片。
  - 输入上限已给输出预留空间。2A 为 256 KiB，2B 每页和 CI Owner 各 128 KiB，计完整 JSON。
  - 本地 2A 在上限内为 Hub 预留 1 KiB。派发时仍校验含说明和身份的完整载荷。
  - 固定规则本身超限时报工具错误，精简规则或切换大窗口执行器，不截断规则。
- 本地仅在 Owner 对本次容量保护明确授权 `!sudo` 时使用 `--no-capacity-guard`。
  记录 `capacity_waived: true` 与 `skipped (!sudo)`，不得声称容量合规。CI 不提供豁免。

| plan.mode | 适用范围 | 分派 |
| --- | --- | --- |
| skip | clean、无路径且无审查义务 | 0 人。CI 材料缺失或阻断未清仍不得 pass |
| standard | 无路径但 dirty、force、规则变化、旧项或其他义务 | 1 人核对证据 |
| standard | 容量内 replicate | 依冻结人数整包盲审。无 roster 或指定单人增量派 1 人 |
| sharded | 显式 partition | 以冻结人数为软目标。仅一片且未超限时用 standard |
| sharded | 任一维度超限 | 容量优先，按 partition 扩展，单文件超限也独占一片 |

切换 replicate 时标记 `auto_switched: true`。实际人数始终为 `size.reviewers = len(plan.slots)`，不得改写交付 roster。

- 单行代码的审查冗余度从 N 降为 1。由片间隔离、适用时独立 2B、主 Agent 的 failing test 验真保障审查深度。
- 用逗号或顿号分隔的模型描述按槽位轮转，2B 取首项。本地由宿主解析具体模型。
  - [CI](ci-review.md) 使用 runner 的 CLI 模型配置，不将描述传给 `--model`。
- 所有非空范围全覆盖。分片两两互斥、没有空片，每个多文件片满足三维上限。

## 内聚分配

Core 按路径计算分桶和排序。不得按行均切或轮询。

1. 用 sourceset 和 contracts 两种匹配规则确定有效归属，按各 module 的 ignore 去除无效归属。
   - 重叠路径先比较字面前缀段数，再比较非通配字符数。唯一最高者归该 module，并列归 shared 桶。
   - 所有重叠均记入 `shared_overlaps`。无归属路径记为 `_unowned`，按顶层目录分组。
2. 先隔离超限单文件。其余过大模块沿公共目录前缀递归下探，直属文件按路径字典序连续装箱。
3. 按 depends_on 的 DFS 序、模块名和目录顺序合并相邻单元，未归属放最后。
   - 合并后至多 4 个 module。显式 partition 保留可用并发度，不拆小模块凑人数。
4. 槽位依次为 r1、r2 等。standard 的 shard_id 为 full，分片为 s01-… 等。shard_digest 绑定路径与内容。

## Step 2A 只读盲审

运行 `python3 -B "$MDF_ROOT/scripts/mdf.py"`，后接以下子命令。每轮使用独立目录，存于仓外或已忽略的 `.mdf/tmp/`。

1. 普通交付用与 prepare 相同的参数执行 `review-packet --repo <repo> --output-dir <run>`。
   - 显式 against 与只读先执行 `review-context --repo <repo> --against <sha> --output-file <ctx>`。
   - 再用 `review-packet --repo <repo> --context-file <ctx> --output-dir <run>`，所有文件放仓外。只读禁走 Hub。
2. 主 Agent 仅读摘要与 plan.json。按 [公共派工头](dispatch-header.md) 填入本槽实值，交付对应的 shard-rN.json。
   - 每槽只接收本片 patch、规则、测量、旧项与契约路径指针。按需查所属模块及直接依赖双方契约。
   - fixed ref 测量绑定 source 和 policy，包含未改 package 成员。dirty 补测 untracked。
   - `oversized_single_file` 不内联整份 patch。由同一人按 hunks 行范围、字节偏移和 long_lines 分窗读取并核对文件级不变量。
     生成物和 lockfile 宜按项目规则配置 ignore。
3. 主 Agent 将回复写入 `reports/rN.json`，按适用 schema 的 reviewer 加 `packet_sha256`。逐项核对路径、规则和槽位。
   - handoff_digest 仅含 exported_changes 和 boundary_hints 两个数组。每组至多 30 条，每条 1–240 字符。
   - 槽间互盲，禁止修改 checkout、运行 tests 或读取其他本轮报告。不得把全量 context 交给任何 reviewer。

## Step 2B 边界汇总

全部 2A 齐备后运行 `review-packet --repo <repo> --output-dir <run> --stage boundary`。Core 先重算快照和回执。

- 多片遇静态边或任一 handoff 条目时执行。单片有静态义务、历史边界问题或触及上轮已检边界时执行。
- 核对以下 5 类静态边。身份只绑定版本、种类、两端和契约或引用，与片号无关。
  - module_dependency 取实际有向依赖。contract_change 保留未变的反向消费方。
  - shared_overlap 覆盖重叠归属。cross_shard_move 只接受两端 blob OID 完全相同的跨片移动。
  - integration_interaction 核对合流双方路径、共享改动、上游与未知 merge。
- `boundary_required: false` 时填 executed=false、空数组。否则独立只读 reviewer 读取 boundary-packet.json。
  - 超限先将契约 diff 换成路径与 hunk 头，再按边分页。索引列出各页指纹，顺序读 boundary-1.json 等，合并去重。
  - 只允许核对边与 handoff 引用的路径。按需只读 grep、`git diff <left> <head> -- <path>` 或 `git show <ref>:<path>`，包括目标侧独有文件。
  - 核对接口契约、数据流转、错误传播与共享状态。每个 expected_boundary_ids 成员恰有一条 checks，证据含 path:line 或 ref。
    动态条目使用 `hint:rN:0`、`export:rN:0` 起的索引。result 为 ok、finding 或 not_applicable。
- 主 Agent 兜底时在回执和终稿标记 `independence_degraded: true`。主 Agent 保存 reports/boundary.json，附总 packet_sha256。
  任何 2A 补交或重跑后须重新生成边界包并复核，不复用失效回执。

## 定向重审与收口

使用已验收的上轮报告和草稿。CI 从 Git 逐轮回放 history 并校验身份、覆盖和裁定。禁止提供外部计划代替证据。

- 本地后续增量在上轮已验收目录内以 next 为输出目录。若有修复，以上轮最后一次 repair 目录为准。
  Core 从固定端点重算历史计划并校验回执，核对与本轮左端点之间只有收口记录。分派以本轮 plan.json 为准。
- 每个新 finding 使用 `r<轮次>-<slot_id>-f<序号>`，边界槽为 boundary。旧项合并两阶段，ID 不得重复。
- 边界旧项优先交 boundary。其他项按移动目标或原路径、所属模块、计划首槽依次确定唯一复核人。
  无路径和模块命中时标 untouched_path，优先交本轮适用的边界槽。
- 每项恰好复核一次。resolved 或 not_applicable 要有可定位证据。untouched_path 解决须引用本轮变化路径，含 sourceset 外的契约。
  reopened 保留原 ID、级别和完整证据，不得 pass。
- 修复提交后用 `--against <原审查 HEAD> --single-incremental --output-dir <run>/repair` 重走两阶段，只审变化和关联边界。
  - 修复须触及上轮 finding 或结果为 finding 的边界所指文件，含证据引用、契约、边界两端和精确移动目标。
  - 仅可附带测试与收口记录。多轮在上轮目录继续追加 repair。未触及片不重派。验证只跑适用 module 的 smart。
- 完整交付收口用 `review-record --run-dir <run>` 及 [Record 参数](code-review-repair.md)。保留首次目录至收口。
  - 核对 plan_sha256、全部必需回执、修复窗和终稿记录。不得夹带无关改动。
  - skip、dirty 起审、只读、显式 against、verify 或合流局部轮均不推进 clear。
  - 终稿去掉全部 commit SHA，保留规则指纹、分片与边界结论、裁定及正式回归证据。不创建 gates/code-review.json。

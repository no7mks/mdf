# Code Review 修复与收口

返工沿用 [所属阶段的共享预算与挂起规则](deliver-policy.md#返工预算)。

本页承接 [Code Review](code-review.md) 的步骤 3（Repair）与步骤 4（Record），覆盖缺陷复现、
汇总裁定、修复复核、验证与终稿收口。`--read-only` 跳过步骤 3 与 4，不读取本页。

## 缺陷复现

全部独立报告齐全后，由 main Agent 汇总去重，构建并运行 failing test，再裁定 finding。

- 步骤 3 由 main Agent 从目标、验收、设计或当前事实页确定预期行为，构建最小的自动化复现 test，优先放在 quick 层。
  - test 断言正确行为；不得断言错误行为、使用无条件失败或 mock 掉被审查逻辑来制造失败。
  - 复用已有 failing test 时也须亲自运行并核对失败原因，不要求重复编写同一用例。
- main Agent 的核实记录包含 test 路径或原文、运行命令、退出码、完整报告路径，以及预期与实际结果；未运行时不得编造执行结果。

| 复现结果 | 证据与去向 |
| --- | --- |
| 因所指行为缺陷失败 | 附失败报告，进入步骤 3 裁定与修复。 |
| test 通过 | 说明未复现；已有证据排除 finding 时建议不采纳，否则保留证据交步骤 3 降级裁定。 |
| test 或环境错误 | 由 main Agent 在步骤 3 修正复现方法；无法继续则记录尝试、限制及其他证据，交步骤 3 降级裁定。 |
| 无法构建 test | 说明原因与其他证据，交步骤 3 降级裁定；不得仅报告猜测。 |

- 步骤 3 汇总去重后按合并证据裁定，无有效 failing test 的 finding 按既有优先级降低一级，最低级仍保留。
  - 记录原级别、有效级别与降级理由；同一 finding 不因多份报告或续办重复降级，补齐有效 failing test 后按原级别重新裁定。
  - 级别与采纳决定分别记录，不因缺少 test 判为无效或直接不采纳；未定义优先级时按下表处理。

| 原级别 | 无 failing test 时的处理级别 |
| --- | --- |
| 必须修 | 建议修 |
| 建议修 | 待跟进 |
| 待跟进 | 待跟进（最低级） |

- code smell、架构、体积与文档类问题提供对应契约及实测或具体结构证据，不伪造 failing test。
  - 无法构建 failing test 时同样降一级；声称会导致错误行为时仍须尝试复现。
- 降级不豁免既定目标、契约或验证门槛；主 Agent 结合剩余证据裁定是否修复或待跟进，并记录理由。
  - 待跟进仅限不阻断既定验收的问题，单独列出，不混入未解决的阻断项。

## 汇总、修复与复核

步骤 3 由主 Agent 汇总去重，逐项核实，记录采纳或不采纳的依据；以证据裁定，不按票数决定。

可选加速（见 `common.md`「Jev 可选加速」）：

- 时机：汇总去重后；tool 可用时。
- 每项：`score`（0=不采纳 / 1=建议修 / 2=必须修）。
- 收口：`choice`（`continue_fix` / `ready_to_close` / `need_human`）。
- state：问题摘要、证据指针与降级记录；score 是采纳建议，不代替 finding 的优先级，也不因降级自动减分。
- 采信后仍须主 Agent 核实依据并写入记录；未采信走原汇总。
- ❌ 不按 Jev 票数代替证据。

- 修复权限：
  - 允许自主修复实现，或依据已确认目标/设计纠正、补充、删除错误或重复测试，记录依据。
  - ❌ 不得削弱验收或验证门槛；目标/契约变更须用户确认。
- main Agent 在修复前按被测行为、依赖与 fixture 边界构建复现 tests，归入合适的现有 suite，必要时新建 suite。
  - 有效 test 纳入正式 regression tests；重复或错误 test 可合并、纠正或删除，逐项记录依据，完成临时文件整理。
  - 按既有授权边界同步成员选择、入口配置与 named suite 文档。
  - 移动或合并 test 时保留原缺陷断言与复现能力，记录 finding、正式 test、所属 suite 与执行报告的对应关系。
- 对采纳且复现成功的行为缺陷，在正式 test 位置确认修复前失败，再修复实现并运行同一 test 至通过。
  - 保留失败与通过报告，核对原失败原因已消除；不得通过削弱断言让 test 通过。
- 整理与修复后运行归属 suite 的正式入口，核对报告包含这些 tests。
  - 未被收集、仍有临时 test 未裁定或 suite 失败时留在步骤 3 修复；无法继续则保留现场报告，不进入步骤 4。
- adhoc 按 smart 选题核对覆盖；其余核对 design policy `suites` 或 `suites.json` 覆盖本轮功能块。
  缺漏按问题提出。
- 审查测试时核对 [失败语义](testing-contract.md#失败语义)：
  - 无运行时 skip、提前返回或 xfail。
  - 入口配置能让 warning、skip 与空选择非零退出。
  - 豁免已记录且经用户确认。
  - 混合依赖的 test case 按问题提出，可依既定目标自主拆分，不得改成 skip。
- 更好的架构可以建议，超出目标不直接实施。
- 修复后按[定向重审](code-review-sharding.md)验收受影响分片与边界。主 Agent 核对回归，未触及分片不重派。
  - 本步触及的代码与超限拆分读取 lint 与只读测量结果，核对目标标记并复核拆分职责。
- 同一范围内的修复、复核及 smart 循环留在步骤 3–4，不重新执行本轮多人审查。
  - 这是修复窗。报告已齐时不提前跑 verify branch、不开增量新一轮。
- 需要用户决定、外部条件或无法继续时报告阻塞，不记录通过的结果。

- 原超限拆分须保留触发时工具报告中的目标；修复后通过 --file-target/--package-target 传入所有原触发目标。
  - 适用结果须有 within_required_split_targets: true，且满足新位置硬限制；不能用迁入较宽松 module 后的目标替代原目标。
  - 只对本轮确属超限拆分结果的路径验该标记；未发生拆分的文件不能仅因超过拆分目标被要求改写。
  - 缺少适用结果的数据时由 main Agent 补测；无法取得证据则未完成，不把缺数据或空列表当通过。

## 验证与持久证据

步骤 4：按是否改动实现、测试或验证配置决定是否跑 smart；裁定本 intent 可收口时洗成终稿。

- 本步不跑 verify branch（留给主链下一 intent）；也不写 `gates/code-review.json`。
- close-out 委托且本轮修复需要 smart 时，保留草稿与修复窗，返回「待主链外续办」；不运行 verify，不洗终稿、不勾选。
  - close-out 交接后，由 next/deliver 或独立 code-review 在主链外恢复本轮步骤 3–4；不重派已齐 reviewer。
  - 主链外完成 smart 与终稿后，再由原主链完成所需验证与 fact；旧通过报告不代替本轮结果。

本轮 smart 按以下互斥条件处理，不越过调用方边界。
失败修复后按 [增量验证契约](verify-incremental.md) 补测并汇总，不强制重跑整个 smart。

| 调用与改动 | 处理 |
| --- | --- |
| close-out 委托且本轮修复改了实现/测试/验证配置 | 返回待主链外续办，保留修复窗，不洗终稿 |
| 其他调用且本轮改了实现/测试/验证配置 | 跑 `$mdf verify --scope smart`；失败回 3 修 |
| 本轮未改实现/测试/验证配置 | 跳过 smart |

- close-out 集成后的增量审查仍按下方「close-out 核对」；branch 验证证据由主链
  `verification-report.json` 负责，不在本步伪造。
- ❌ 不能用静态文档检查 代替业务验证。
- 非 quick 用例在 converge 之后失败且本轮触及：
  - 必须尝试补一条 quick 复现用例。
  - 结果写入终稿「quick 复现」字段。

进行中草稿（未裁定收口前）可按轮保留 tip，便于续办；每轮操作内容包括：

- round、审查种类（首轮 | 增量）、base_commit、左端点、review_head。
- 本轮分片身份、覆盖与回执状态、边界 checks、独立性降级标记、本轮新发现、上轮问题复核表。
- 逐项裁定、修复与复核、本轮修复终点 tip。
- smart（已跑 <命令/路径> / 未改实现、测试或验证配置跳过）。
- quick 复现（已补 <用例位置> / 未补 <原因> / 无非 quick 失败）、未解决项。

裁定收口（所有 finding 已裁定、无未解决阻断项，且若本轮改过实现、测试或验证配置则 smart 已通过）时：

1. 合并各轮/各份进行中材料，在本轮已定位的交付材料目录覆盖写入一份
   `code-review.md` **终稿**（**report**，非 gate）；候选发布沿用版本目录。
2. 终稿须含：结论（声称通过）、已采纳与未解决清单（未解决须为空）、各轮要点与
   裁定摘要、smart、quick 复现；路径与证据指针用仓库相对路径，不用 commit hash。
   - 复现成功的采纳项关联正式 regression test、所属 suite 及修复前失败、修复后通过的报告。
   - 无法构建 failing test 的 finding 保留降级、替代证据和最终裁定；待跟进项说明后续处理，不伪记为已修复。
3. rule 内容指纹须明确标注，不属于 commit hash；终稿保留该证据。
   ❌ 终稿不得出现任何 commit hash（含 base_commit / review_head / final_head /
   左端点 tip、完整或缩写 SHA）。本条仅约束审查正文；父 PR 返工备注单列保留恢复所需 SHA。
4. 进行中带 tip 的段落不得留在终稿；分报告已合并后不再作为核对对象。
5. 提交终稿；有账本时将 `objectives.md` 的 code-review 项改为 `[x]` 并提交。
   - 本地 clean 完整交付的非 skip 首轮和增量提交后均调用 `review-record --repo <repo> --against <本轮左端点> --head <最终 HEAD> --run-dir <本轮根目录>`。
     首次 release 另传 `--initial-base <已确认基线>`。按[分片覆盖门](code-review-sharding.md)核验，局部轮不推进 clear。
   - 必须核验 `result.recorded` 为 `true`，不得仅凭退出码 0 或 `ok: true` 视作完成；为 `false` 时按 `reason` 诊断报告，不误记完成，也不得删改 clear 状态绕过。
   - 跳过、只读或 dirty 轮保持原 clear commit；clean 轮有阻断项时，以本轮固定 HEAD 传 `--failed` 使同内容旧 clear 失效。
   - 只清理本轮审查草稿；不得删除父 PR 返工备注，完成后按其返回位置交还调用方。
6. ❌ 报告未齐或仍在修复窗时不得洗稿、不得勾选。

- ❌ 不运行 `delivery record --stage code-review`；不以 gate 文件为进度。
- 语义审查由 Agent 负责；CLI 不推理各份结论。
- 首轮未写清已采纳/未解决问题清单时，第二轮不得增量，停止并要求补记录。
- 主链 verify 修绿改了代码：内部委托本 intent 做单人增量审查，完成后返回 verify；范围与复跑规则见 verify。
  本地有账本交付的该轮是 Verify Recheck：repair 沿用 `--single-incremental --against <直接父 HEAD>`，从已验证父计划继承 purpose。
  创建新的非历史 repair 前须先验齐父轮 2A、全部必需 2B 页及其回执，并生成缺少的 `reports/boundary.json`。
  仅允许收口材料 `code-review.md`、`objectives.md` 随修复提交；其他报告含 `verification-report.md` 留到该 Recheck 验收后另交。
- 勾选后又改实现/测试/验证配置：终稿作废，重新进入本 intent（增量或首轮），再出新终稿。

close-out 核对：

- 终稿存在且声称通过；已采纳/未解决清单齐全（未解决为空）。
- 不使实现审查过期、也不强制重开审查的改动（事实仍须另审）：
  - 记录文件自身、纯事实、收口文档。
  - local close-out 集成引入的非本交付 `docs/` 改动；PR mode 的远端集成不适用此豁免。
- close-out 集成 develop/master 产生新提交后：
  - local 模式仅非本交付 `docs/` 增量不新开审查；按 close-out 契约追加跳过说明。
  - PR mode 的每次远端集成都补审补测，按 `pr.md` 执行，不因仅文档或空 tree diff 跳过。
  - 其他集成增量一律作为增量新一轮从 1 开始，左端点为集成前 HEAD（当场记录）。
    - 以集成后的 HEAD 按本轮分片计划补审；需 smart 时按上方边界交接，不复用集成前终稿当增量差。
    - 本轮完成后再次洗成无 commit 终稿并勾选。
  - 无有效上轮（无终稿或清单残缺）时按首轮从交付起点审到集成后 HEAD，按冻结策略重新规划。
- 记录或提交失败时保留现场并报告；不把阶段提交视为审查通过。

## 未验目录续办

同输入重试原派发，不重写分片和回执。只追加材料后直接验收。已验、有 marker、被引用或绑定合流的目录须按原入口续办。

显式 against 使用独立目录，勿占用正式交付的 next。即使端点和路径相同且尚无回执，也不能把独立派发包改成正式轮。

规则变化已确认且旧请求无法续办时，停止派发，核实所有写入者停写并结清对应 Hub 槽。保留原轮次用量、挂起条件和证据。

- 在已验父目录 P 写 `review-stop.json`，记录 `stopped: true`、原 plan.json 的 delivery 作为 identity、原 plan_sha256、
  新完整 HEAD 作为 head、转完整轮的 reason 和可查的停止 evidence。后两项为非空文本。
- 按[完整轮](code-review.md#规则变化后的完整轮)重入。Core 先核对旧包、旧项和失败边界，准备新包，再整目录保全至 P 下的 abandoned- 前缀目录。
- `.review-switch.json` 保存切换依据。中断先核实双方，原样重入同一请求。新包已发布时只能原位续办。
- 新计划绑定原包位置和指纹。复核全部旧项，未验包不提供通过证据。新完整轮和每层 repair 均用本层 plan_sha256 作为 Hub round。

### 取消尚未发布的切换

1. 暂停本实例所有派发、重入和写入，核清相关 Hub 与 native 任务均已停止。无法排除并发时保留现场。
2. 核对 `.review-switch.json` 中 abandoned 的 original、archive、stop、plans 和 inventory 与原父、原交付、停止依据及归档一致。
   - 按 `mdf_core.reviewing.preservation.inventory` 核对全部文件相对路径、原始字节摘要和 mtime_ns。禁止 symlink、验收标记、后继、有效引用或绑定。
3. 确认原 next 仍不存在，且能独占两个位置。在同一文件系统将 archive 整目录原子改名回 original，禁止覆盖、逐文件复制或删除。
4. 将切换记录和停止依据另存至未占用位置。按原分支、实例、clean HEAD 和快照复核原请求，再用原参数续办，不重置用量。
   回移只恢复派发目录。Git 现场不符时先保全并由原工作持有人处理，不改写历史。任一冲突均保留双方并报告路径。

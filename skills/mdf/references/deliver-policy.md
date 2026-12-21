# Deliver Policy

主链统一先 catch-up、consolidate。发布与收尾顺序见下方阶段表。

树形：not-tree。由 deliver 的入口、intent 委托与 decision 事件触发；不执行交付阶段。

## 工作流（唯一执行契约）

读取 `references/common.md` 的 Jev 条款；只应用本页条款，不执行 common 的业务工作流。
deliver 将本页传给内部 intent 与执行者。独立 intent 同样应用下方返工、挂起与 Owner 授权条款；截止点和自动裁定仅用于 deliver。

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Resolve context | 约束 | 核调用参数、路径与当前事件 | 调用、交付身份、事件 | 2 | 参数错误或缺上下文则停止 |
| 2 | Apply policy | 约束 | 应用截止或 decision 策略 | 边界、评分、确认 | 3 | 截止返回；待确认交 deliver 6；阻塞停 |
| 3 | Return | 约束 | 返回允许、截止或实际阻塞 | 裁定、依据、返回位置 | 返回原步骤 | 缺证据不允许执行 |

## 术语与数据结构

### until 截止点

本节在任何写入或分派前确定本次调用的执行边界。

- `--until <intent>` 与 `--stop-at <intent>` 是同一个 option；截止点为 exclusive，不执行该 intent。
- 默认 local 与 PR mode 均无截止点，直到交付的最后一个阶段完成；非 yolo 的入口确认见下节。
- 显式 `--until pr` 排除 pr 及 close-out；显式 `--until close-out` 允许 pr 等到 merged 后停止。
- local 不接受 `--until pr`；pr 不在该路径中。
- `--yolo` 未显式指定 until 时无截止点；显式 until 仍生效，包括 `--yolo --until close-out`。
- 缺值、未知 intent、重复指定（含混用两个别名）均停止并说明参数错误；写入或 start 之前完成解析。
- 多词 intent 须作为单个值传入，如 `--until "fact audit"`。

| 交付路径 | 可用截止点与调用关系 |
| --- | --- |
| 普通交付前段 | start（联调时内部 integrate）→ design → write-tests / implement → converge |
| GitHub Flow 已有修复移植前段 | start → pick |
| 前置验收 | lint → code-review → verify → fact audit → 必要时 fact update（内部 fact audit） |
| Gitflow 发布交付后段 | catch-up → consolidate → merge/pr → publish → close-out |
| github-flow release 后段 | catch-up → consolidate → publish → merge/pr → close-out |
| github-flow support hotfix 后段 | catch-up → consolidate → merge → publish → [sync-changelog（PR mode）] → close-out |
| feature / bugfix 后段 | catch-up → consolidate → merge/pr → close-out |
| 人工 feature | start → 人工工作 → 前置验收 → catch-up → consolidate → merge/pr → close-out |
| 已有 adhoc | 工作 → 前置验收 → catch-up → consolidate → merge/pr → close-out |
| 条件性子 intent | clarify（start/design）；squash（merge/pr 前）；bug close（consolidate）；incremental-integration（merge/pr） |

- 只读解析目标时确定路径；不适用该路径的 intent 报参数错误，不悄悄忽略，不先执行 start。
  - 工作是 adhoc 的账本项，不是 intent；子 intent 按括号中的调用位置判断边界，不另启动调用方。
  - 尚未 start 的 GitHub Flow bugfix/hotfix 按 [来源识别](fix-pick.md#识别来源) 只读确认是否走 pick。
    已 start 时以当前 objectives 的 pick 项判定。
- 可选阶段未启用时仍保留其顺序位置：到该位置即停，不越过它进入后续 intent。
- 无独立 implement 项的 owner 开发项对应 implement 的边界位置，不改变原阶段执行方式。
- qa/dev 的截止先后按 write-tests → implement 判断；只用于边界，不改变两路可并行的执行规则。
- 边界包括嵌套 intent；禁止用父 intent 包装来执行被排除的 intent。
  - until integrate 允许 start 建树，但 start 进入内部 integrate 前须返回截止点。
  - until verify 也排除 converge、code-review 等内部调用的 verify，父 intent 保留未完成子步骤。
  - manual 的 until fact audit 允许 fact update 对齐并提交事实页，在内部 Audit 前返回截止点。
- 普通/adhoc 的 until fact update 可完成前置 audit，需要 update 时先停住。
  - audit 无须修复时也在 update 的顺序位置停住，不继续 close-out；manual 则不进入 fact update。
  - audit 有 finding 时如实报告未解决项，不把到达截止点当作 fact 已通过，不代勾 fact。
  - 正常允许 update 时，修复后仍返回 audit 重审；返工也逐次检查 until，不豁免被排除的 intent。
- fact 之前的 hook 归该路径的外层 fact 入口：普通/adhoc 为 audit，manual 为 update。
  until 排除该外层入口时也不执行 hook；内部 audit 截止不回滚此前合法的 hook 或事实提交。
- 每次 Select、内部委托和并行分派前先核边界；只允许截止点之前的 intent 运行。
  - until implement 时可完成 write-tests，不启动 implement；until write-tests 时两路都不分派。
  - 同时允许 qa/dev 时仍按步骤 4 并行；只剩一路在边界内时走步骤 3。
  - 人工与 adhoc 的替代选择表同样受边界约束，不得一次委托整个剩余流程绕过截止点。
- 续办时已到或超过截止点则只核验并报告，不重做已完成阶段、不回退或继续写入。
  until start 时仅解析与只读检查，不启动 start。
- 所有内部 intent 遇到边界都返回「到 until」、调用栈与 resume 位置，不勾选被截断的父阶段。
  不把该返回当作失败，不重试或换另一入口继续；deliver 直接到 Report。

### Yolo 入口盘点

- deliver 收到 `--yolo` 时，在首次执行前集中盘点尚需确认的范围、slug、roster 与发布版本。
- 已明确的参数与有效确认直接复用；仅对剩余问题集中询问一次，不要求用户重复确认。
- 将选定内容、可自动裁定的范围和未就绪外部条件记录在现有 objectives 或交接说明中。
- 完成入口盘点后不再请求流程决策确认；后续由 Agent 在授权范围内裁定，目标缺失时遵循已确认偏好。
- 不允许凭空补造版本或凭据；必要信息无法确定时报告阻塞。人工工作仍须用户完成，不代勾。

### pr 与 close-out 入口确认

先核 until，再核本节确认；被截止的 intent 不询问、不执行。

- 非 yolo 在进入 pr、close-out 前分别取得用户明确确认，不以高 confidence 自动通过。
  - 走 pr 的交付需要两次独立确认。走 merge 的交付只需 close-out 入口确认。
  - 调用 deliver 本身不代替入口确认；pr 的确认不授权后续 close-out。
- 进入前展示当前成果、验证结果、目标分支及该 intent 将执行的操作，然后返回 deliver 步骤 6 等待答复。
  - pr 确认发生在候选材料准备、push、创建或更新 PR/MR、轮询之前。
  - close-out 确认发生在其材料、发布、backmerge、清理或 Gitflow 操作之前。走 pr 的交付先确认远端 target 包含已核实的 H。
- 确认记入现有交接材料，绑定当前交付、intent 与操作范围，不新增状态文件。
  - 同一范围的返工、重试或中断恢复复用已有有效确认，不逐轮重复询问；范围变化须重新确认。
  - 用户未确认或拒绝进入时保留现场并暂停；不得换用 next、独立 intent 或内部委托绕过。
- `--yolo` 跳过这两个入口确认；显式 until、用户限制、验收要求与死硬阻塞仍生效。
- 本节适用于普通、manual、adhoc 及 PR 恢复路由；独立 pr / close-out 与普通 next 不增加这些确认。

### 自动裁定与 confidence

所有 deliver 默认启用本策略；独立 intent 与普通 next 不受影响。

- 每项 decision 记录问题、候选方案、选定方案、证据、理由、评分来源及 confidence（有限数，范围 `[0,1]`）。
  - 写入现有阶段材料、objectives 交接说明或最终摘要，不新增统一状态文件。
  - decision 指目标、方案、确认、批准、选择等语义裁定；确定性 CLI 结果读取不需重复评分。
  - 主 Agent 对最终裁定负责；内部 intent / subagent 的新 decision 同样适用，不得以委托绕过评分。
  - 沿用有效确认，不对同一未变化的 decision 反复评分；新证据、范围或方案变化时重新评分。
- 默认用 Jev `score` 计算 confidence；state 含问题、候选、所选方案、支持/反对证据、约束与不确定项。
  - 评分任务明确为所选 decision 满足目标与约束的 confidence，标尺为 `[0,1]`；不拿偏好或质量分替代。
  - 属本 intent 声明的可选加速，遵守 common.md 的可用性规则；不空探测。
  - 无 Jev、认证/调用失败或结果缺失、越界、非有限数时，由主 Agent 计算并记录 confidence。
  - Jev 有效评分低于阈值时不得改用主 Agent 重新打高分来绕过确认。
- `confidence >= 0.8` 自动确认并继续；`confidence < 0.8` 进入步骤 6，请求用户确认后才执行。
  - 用原始分数比较，不四舍五入抬过阈值；布尔值、字符串或不符合工具 schema 的结果不算有效评分。
  - 无法形成有效评分时也进入步骤 6；不把缺失评分当作高 confidence。
  - 展示方案、分数、关键依据与不确定项；用户确认后续办原 decision，拒绝按原 intent 的拒绝去向处理。
- `--yolo` 无 confidence 限制：不要求评分、不因低 confidence 询问，由主 Agent 自裁定并记录理由。
- 内部 clarify、manual slug、Gitflow 收口与收尾删除 worktree 的决定均遵守本策略。
  - squash 默认按其契约自主分析执行，不增加逐次计划确认；范围或归属不明仍须澄清。
  - pr、close-out 的入口确认优先于 confidence 策略；进入后不增加固定 Gitflow 确认关口。
  - 人工实际工作仍须由用户完成并显式勾选，所有模式均不得代勾。
  - converge 的 `--test-approval` 记录该裁定、评分或用户确认与理由。
- 本策略覆盖子 intent 的询问与确认要求，不覆盖用户明令禁止、关键事实缺失、外部条件与验收要求。
  ❌ 不得削弱验收或把未实现目标判为完成。
- 进入子 intent 时明确传入本策略与 yolo 状态；低 confidence 不得交给其普通用户询问循环或强行自裁定。
  子 intent/subagent 向 deliver 步骤 6 交出未决与精确 resume 位置，确认后续办同一执行者。
- 单条测试失败或首个修复方案与旧接口或外部契约不兼容，均不构成 `hard_blocker`。
  不得据此交回用户决策或中止 `--yolo` 交付。
  - 先从 `objectives.md`、PRP 或设计、测试代码与 Git 历史查明原验收目标和不变式。
  - 再排查所有不削弱验收且不改动无关外部契约的路径。
    可修复实现，也可保留旧接口，用当前权威状态或快照核对同等或更强的不变式。

不可恢复的死硬阻塞仍停止：

- CLI/Git/工具不可恢复失败。
- 无可启动目标（未指定人工 feature，且无合格 ready PRP、无合格 open Bug，
  也未指定合法 release 版本或 hotfix 名称）。
- 已有交付缺少 worktree。
  - 仅指仍需 owner 修改或提交的交付；PR 已合并后的清理、发布或 backmerge 可核对平台和 Git 后从主路径续办。
- 用户明确只读或禁止提交/推送且与完成条件冲突。
- 必须切换 worktree 但宿主无法由 Agent 完成。
- 当前允许执行的步骤所必需的凭据、origin 一致性等仓库外条件缺失。
  - start 已确认准备安排、仅后续阶段首次使用的资源不提前阻塞；到首次使用时仍未就绪则停止。
  - 准备安排按 [start 的前置条件盘点](start.md#前置条件盘点) 记录；confidence 与 `--yolo` 不替代实际资源。
- 不改写用户明确禁止的范围就无法继续。
- 对 verify 或测试失败，仅当上述路径均已实证排除，且继续推进必然变更超范围外部契约或削弱验收，
  非 yolo 才转步骤 6 请求用户裁定，`--yolo` 按 `hard_blocker` 挂起。
  - 普通模式预算耗尽时按对应返工原因码挂起。挂起摘要在「已排除死胡同」逐项列出已证伪的假设与依据。

多个在途交付仍无法唯一锁定时也停止；yolo 不凭空补造版本、目标或凭据。

### 返工预算

仅 `deliver --yolo` 及其有效委托链免业务返工轮数限制，包括 github-flow + pr 转入该入口的 fix。
普通 deliver、独立 intent、原地 `fix --yolo` 和 `reconcile --yolo` 仍有限额。独立 prettify 与初始化遵守各自局部限制。

- 主 Agent 在本会话维护阶段和跨阶段计数，独立 intent 自入口计数。只读重放不扣费。
- 主 Agent 根据当前调用、锁定交付、原调用栈、明确续办指令与恢复证据判定模式。旧摘要、旧 task 或上次 yolo 本身不授权。
  Core 校验显式输入与现场一致性。切换前先核对执行者和预留，结算已发生工作。切回普通模式按累计实耗判断。
- 传递目标、有效 until、模式、所属阶段、调用方和返回点。换人、换槽、子 intent 和重入修复窗不重置计数。
  - 覆盖 start、design、write-tests、implement、converge 及原生 subagent、Hub native、外部 Worker、接管和审批返回。
  - verify 修复后经增量 code-review、smart 返回原 verify。fact audit 有修复权才委托 fact update 并重审，独立 audit 只读。
  - catch-up 的增量验收、merge/pr 的 incremental-integration 与补审补测均返回原调用方。PR 回流更新原 PR。
  - integrate、collab-mode、close-out 的 backmerge 返工同样传递。按实际所属阶段计费，独立 incremental-integration 用常规档。

- 完整复验、复审或远端回流仍未通过计 1 轮；Hub 失败重跑或验收打回同样计 1 轮。
  同一返工只计一次，同时计入所属阶段与会话总数。按 task_id、attempt 核对 Hub 计数增量。
- 修复独立失败用例时的局部单测、正常通过阶段、共同决策的 paused → resume 均不扣预算。
- 单路和共同决策的审批暂停与恢复也不扣返工预算。审批耗时本身不另开续等授权。
- `pr-watch`、`integrate poll`、`hub wait` 沿用各自有界等待（默认 3600 秒）。
  正常等待与 `comments_updated` 中的纯讨论不消耗返工预算；真实等待超时仍按 `wait_timeout` 挂起。

- 普通模式分派或重派前先结算已发生的返工，再从阶段与会话可用余额中为各槽预留互不重叠的额度。
  同一失败签名的连续无进展计数也共享；并行复验可能命中同一签名时按其剩余额度限流。
- 普通模式每次可能计数的复验先占本槽一轮，实际失败才扣减。成功释放预留；交卷或确认停写后收回未用额度。
  无可用额度的槽只做无需计数的工作，需返工则交回主 Agent。预留占满时等待结算；实耗达到硬上限才熔断。

- 有效 yolo 保留实耗、失败签名、预留归属与结算，按[派工头](dispatch-header.md)传 unlimited。不得因数字上限或余额停写。
  执行互斥、权限、验收、用户停止、显式 until、等待到期、上下文不可恢复与真实阻塞仍生效。不得将数字止损改称 `hard_blocker`。

| 触发条件 | 普通模式硬上限 |
| --- | --- |
| 同一根因、用例集、finding 或错误签名连续复验，失败范围未缩小 | 连续 10 轮无进展 |
| design、implement、converge、code-review、verify、fact-update、fix、bug-close、incremental-integration 等常规阶段 | 单阶段累计 16 轮 |
| pr 的 review、CI、target 前进引发的返工，或 integrate、collab-mode 联调 | 单阶段累计 20 轮 |
| 本会话所有阶段的实质返工 | 跨阶段累计 24 轮 |

- 普通模式先触发的适用上限决定挂起原因。同一失败、阶段、会话分别用 `rework_same_failure`、`rework_stage_budget`、`session_rework_budget`。
  fact-update 结构修复重审最多 4 次。Hub 单任务失败重跑最多 10 次、验收打回最多 4 次。
  独立只读补审最多两次，零业务扣费，两种模式均不放宽。
- Compaction 后按 objectives.md、Git 状态、最新报告与有效 until 重核目标及边界，接续本会话的计数。
  压缩次数不触发熔断；关键约束或用户指令无法从证据重建时立即挂起。

### 已挂起的本地审查

- 有账本的本地审查按[恢复与独立补审](code-review-repair.md#恢复与独立补审)从原现场续办。
  Owner 可单独提高本交付该阶段的总上限。保留实耗、同一失败次数和同会话用量，完成后调额失效。
- 触限时可另获准只读补审，保留结果。未解除止损不得写业务。原命令、返回点、局部限制与等待时限不变。

### 挂起与恢复

- verify 失败仍可修、保契约路径尚未穷尽且满足任一条件（普通模式未触线或有效 yolo 委托）时，不得将 Goal 标记为 `blocked` 或提前结束交付。
- 自动续办或 compaction 恢复时，不得仅凭同一份失败报告标记 `blocked`。
  前轮未查清目标时先补查原验收目标。有效 yolo 或普通模式预算内仍有保契约路径时，继续实测并修复。

1. 触线后停止业务写入、commit、push 和重试。在途写入者先到安全停写点，或经 hub pause 确认 paused。
2. 保留 worktree、index 和现场，Goal 保持 active。主 Agent 仅按 [日志与报告](common.md#logs) 写挂起摘要。
3. 最终回复输出下列五段，末尾保留工作区横幅。各项填实测值；无适用项标明原因。

| 段 | 交接内容 |
| --- | --- |
| 1. 熔断原因 | 阶段、步骤、已用计数与上限，以及下列原因码 |
| 2. 已完成项 | 已勾 objectives、commit SHA 与摘要、各子路交接状态 |
| 3. 已通过证据 | 报告和日志路径、lint、coverage、review 结论与 clear commit 状态 |
| 4. 已排除死胡同 | 逐项列出假设、尝试命令或改动、证伪日志或错误签名 |
| 5. 当前阻塞点与恢复锚点 | 失败签名或缺项、绝对 worktree、完整分支、HEAD、dirty、在途 task_id 与 attempt、带原 until/yolo 的恢复命令 |

- 原因码：`rework_same_failure`、`rework_stage_budget`、`session_rework_budget`、
  `context_unrecoverable`、`wait_timeout`、`hard_blocker`。
- 新会话仅重开跨阶段预算，保留阶段实耗、同一失败次数、Hub 计数与有效调额；锁定同一交付后只读参考最新摘要，复核阶段现场与已耗预算。
  真实进度以 objectives.md、Git 和报告为准。同一阻塞须有新证据或用户决定才再试已证伪路径。

### Owner 当次授权

- 用户消息中的独立词元 `!sudo` 直通当次明确动作，挂起相应的 MDF 分支、阶段、确认与门禁约束，免 decision 评分。
  `--yolo` 仍遵守阶段、验收与安全约束，免业务返工轮数限制仅适用于 deliver 委托链。`!sudo` 可明确授权触线后的具体动作，默认仍按上节止损。
- 只对本条消息指定范围生效；下一轮恢复常规流程。引用、代码块与只读讨论中的字面量不授权。
- 不泄露密钥/凭据，不删未备份数据，不越过宿主沙箱、OS 权限或远端 branch protection。
- 如实标记 `skipped (!sudo)`，列入回复及适用交接或提交说明。严禁伪造通过证据、勾选、报告或 clear commit。
  跳过的检查不得调用 review-record、fact-audit-record-full 或篡改 clear-commits.json。

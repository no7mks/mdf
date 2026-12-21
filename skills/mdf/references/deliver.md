# Deliver

每次派发或续办 design、baseline、qa、dev、reviewer 与 converge 前执行 [Hub](hub.md)。外部 Worker 占用对应 subagent 名额。
仅 `created=true` 且 `worker_id=native` 时启动一次原生执行者。外派槽由 owner dispatch/wait、用户 Worker claim。代启外部进程须用户单独授权。
禁止 owner 为填补 queued 槽调用 `hub serve`、`hub claim` 或自行拉起外部 Agent 进程；`--yolo` 的超时、失败及 fallback 沿用 Hub 契约。

github-flow 的交付目标是 `workflow.trunk`。support hotfix 走 [本地 merge](merge.md)，目标是冻结的维护线。

## 决策树

```text
┌──────────────────────────────────┐
│ 1 Resolve                        │
└────────────────┬─────────────────┘
                 │
                 ├──── 已锁定 PR 恢复 ────────────→ 2 Select
                 ├──── 尚未 start 且委托成功 ─────→ 1 Resolve
                 ├──── start 失败 ────────────────→ [按 start 交接]
                 ├──── 已到 until start ──────────→ 5 Report
                 ├──── decision 待确认 ───────────→ 6 Confirm decision
                 ├──── 不可恢复错误或死硬阻塞 ────→ [停止并报告]
                 │
                 ▼ 唯一交付目标
┌──────────────────────────────────┐
│ 2 Select                         │
└────────────────┬─────────────────┘
                 │
                 ├──── 已到 until 或 本次最后阶段完成 ────→ 5 Report
                 ├──── PR 恢复且未到截止点 ───────────────→ 3 Execute
                 ├──── collab-mode 联调未完且待接手 ──────→ [交接并结束]
                 ├──── 可并行阶段 ────────────────────────→ 4 Parallel
                 ├──── 证据冲突或阻塞 ────────────────────→ [保留现场并报告]
                 ├──── decision 待确认 ───────────────────→ 6 Confirm decision
                 │
                 ▼ 单个待办阶段
┌──────────────────────────────────┐
│ 3 Execute                        │
└────────────────┬─────────────────┘
                 │
                 ├──── PR 正常等待 ────────────────→ [留在 pr 子流程轮询]
                 ├──── 阶段完成 ───────────────────→ 2 Select
                 ├──── 内部委托到 until ───────────→ 5 Report
                 ├──── 非 yolo decision 待确认 ────→ 6 Confirm decision
                 └──── 失败或外部阻塞 ─────────────→ [按原流程交接]

仅步骤 2「可并行阶段」进入，不是步骤 3 的后续。

┌──────────────────────────────────┐
│ 4 Parallel                       │
└────────────────┬─────────────────┘
                 │
                 ├──── 全部交接通过 ───────→ 2 Select
                 ├──── 任一路到 until ─────→ 5 Report
                 ├──── decision 待确认 ────→ 6 Confirm decision
                 └──── 失败或外部阻塞 ─────→ [保留各路现场并报告]

到 until（含内部返回）或最后阶段完成时进入步骤 5，不是步骤 4 的后续。

┌──────────────────────────────────┐
│ 5 Report                         │
└────────────────┬─────────────────┘
                 │
                 ├──── 完成证据有效 ────────────→ [结束]
                 ├──── 清理 decision 待确认 ────→ 6 Confirm decision
                 └──── 证据不足 ────────────────→ [报告实际状态]

步骤 1–5 中入口待确认或低 confidence 的 decision 均进入步骤 6；不是步骤 5 的后续。

┌──────────────────────────────────┐
│ 6 Confirm decision               │
└────────────────┬─────────────────┘
                 │
                 ├──── 未决 ────────→ 6 Confirm decision
                 ├──── 拒绝 ────────→ [按原 intent 拒绝去向返回或停止]
                 ├──── 确认 ────────→ [返回原 decision 继续]
                 └──── 修改方案 ────→ [重新评估 decision]
```

## 工作流（唯一执行契约）

- PR mode 通过 pr-watch 等待合入，未达时处理 CI/review。合入后先完成适用 publish，再按确认策略续办 close-out。
  正常等待不属于外部阻塞；`waiting_for_merge` 时不结束当前调用、不进入步骤 5，也不要求用户再次调用。
  completed=false 时不声明交付/Goal 完成；等待与恢复细则见 [PR](pr.md)。

- 走 pr 的交付按 PR 恢复优先规则执行。先核当前 until，再按 [PR 的恢复路由](pr.md) 核已锁定 source 的 Git 和平台状态及返工备注。
  命中时先恢复父 PR 流程；未命中才进入下方特殊身份或普通选择，不能先要求 owner 当前仍在交付分支。

- 已有 adhoc 在步骤 2–3 执行 `references/adhoc.md` 的步骤 3–4，不走普通选择表。
  - 无账本 adhoc 按 adhoc-status 返回的实际范围与模式进入 pr 或 close-out；边界外不准备材料。
  - 不把分支类别当作已启动流程，不生成虚拟 objectives；归属不明先询问。
- 人工 feature 在步骤 2 执行 `references/manual-feature.md` 的步骤 1–2，替代普通选择表。
- 尚未 start 时将 `--manual` 转交 start，不要求 target 或选择 PRP。
- 人工工作未勾时交接用户，所有模式均不得代勾。
  已勾后，经本表步骤 3 执行该续办工作流的步骤 3，完成后回 Select；先核 until 边界。

读取 `references/common.md`、`references/delivery-contract.md` 与 `references/deliver-policy.md`。
步骤 4 只由 Select 分派；到截止点或实际收口进入 5；任一步的入口待确认或低 confidence decision 均进入 6。
按所选阶段完整读取其 intent 及声明的公共引用，执行原编号工作流，不以本流程摘要替代。
审查阶段读取 `references/code-review.md`；fact 阶段读取 fact-audit，须修复时另读 fact-update。

步骤 1 锁定同一交付后，只读参考主仓库 `.mdf/logs/` 中该 slug 最新的 `*-suspend-<slug>.md` 的死胡同与恢复锚点。
新会话按 objectives.md、Git 状态及真实报告核验进度；摘要不作 gate。无新证据或决策时不重试已证伪路径。

本 intent 是持续交付的外层协调者，不新增 deliver CLI、交付阶段 gate 或统一 workflow 状态文件。
不按 branch kind 另写交付流程；靠 `needs_design`、roster 与 objectives
checklist 勾选选型（release 另读 `has_dev`；不靠 `0,0` 发明开发阶段）。

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Resolve | 约束 | 解析策略；先核 PR 恢复，再锁定 owner | 参数、目标、记录、路径 | 锁定2；截止5；start 返回1 | 低分6；失败交接；死硬停 |
| 2 | Select | 约束 | 先核 until；PR 恢复优先，再选步骤 | 记录、进度、截止点 | 截止或完成5；交接结束；并行4；其他3 | 待确认6；其余保留现场 |
| 3 | Execute | 约束 | 按原 intent 续办单阶段 | 原流程证据 | PR 等待留子流程；完成2；截止5 | 待确认6；其余按原流程交接 |
| 4 | Parallel | Subagent | 分派、核路径并等待交接 | 各路提交与勾选意向 | 交接2；截止5 | 待确认6；其余保留现场 |
| 5 | Report | 约束 | 核对范围、Goal 与收尾清理 | 截止证据或实际 Git 结果 | 结束 | 清理低分6；缺证据报告实际状态 |
| 6 | Confirm decision | 约束 | 展示操作范围与确认原因（入口确认或评分） | 答复、返回位置 | 确认返回；修改重评 | 拒绝按原流程；未决留 6 |

## 术语与数据结构

清单止于 consolidate，github-flow release 还包含 publish。前置全勾后按 `delivery route` 选择下一阶段。走 pr 的交付还须核对 [PR 恢复状态](pr.md#恢复路由与返工上下文)。
以固定 H 从新鲜远端 target 可达为准。通过后按 workflow 选择适用 publish 或 close-out。
已完成收口须有 finish-gitflow 的实际完成证据，不以 checklist 全勾跳过续办。

Select 读取 `delivery route` 的 `next` 与 `state`：

- support hotfix 合入后，从主 worktree 用 `delivery route --source <原分支> --version <version>` 续办。
- 返回 `publish` 或 `sync-changelog` 时先核 until，再传同一 `source` 与 `version` 委托对应 intent。
  子阶段完成后重新 route；只有交付状态 `completed` 才进入步骤 5。

- `--yolo` 下 design 为 `ready`；非 yolo 的 design 为 `awaiting_design_approval`。
- needs_design 为 yes 且 objectives 没有 design 清单行时，delivery route 停止并说明缺 design 项，不跳到下一项。
- 清单勾完后 `delivery route` 依据 tracking ref 建议下一阶段，走 pr 时以 CLI 刷新的结果为准。
- local 通过目标合并历史、适用的 tag 和实际 source refs 核验收口。
- `delivery complete-stage` 只自动完成 verify，且须在 owner worktree、无进行中的 merge。

### 目标与持续授权

调用 `$mdf deliver [<target>] [--until <intent>] [--yolo]` 授权连续推进本次交付。
除 pr、close-out 入口确认外，默认自动裁定其他 decision，直到指定 intent 之前；无截止点时直到最后阶段完成。

- 授权含截止点之前尚未完成的 start、本地提交、并行委托与集成；允许进入 close-out 时含 Gitflow 操作。
- target 是唯一位置参数，不是 `--` option；option 可在其前或后，option 的值不算 target。
- target 与这些 option 都省略时仍是 deliver。

完成范围：

- 无截止点时，gitflow 的 local feature/bugfix/adhoc 完成本地 develop 合并。
  - github-flow 的 local 主线交付合入 `workflow.trunk`，support hotfix 合回维护线，不使用 develop。
  - 走 pr 的交付核对远端目标合并与清理。release/hotfix 包含 publish 的 tag 与发版推送，以及 close-out 的适用回合。
- 只完成当前一个交付，不自动启动下一个 PRP、Bug 或 release。
- 用户明确限制提交、推送或只读时遵守限制。
  - 与 close-out 完成条件冲突时说明并询问，不能声称完成。

确认与暂停：

- 已有有效确认继续适用。
- 除 pr、close-out 入口确认外，其他 decision 按下方 confidence 策略处理，包括目标选择、clarify、设计、roster、测试修改批准与目标调整。
- 低 confidence 需要用户决定时暂停，收到回答后从本次暂停处续办，不要求用户重复调用每个阶段。
- 步骤 6 保存原步骤、内部 intent/subagent、具体 decision 与端点；答复只授权该 decision。
  - 回复后先核现场；端点、方案或范围已变化则重新评分，不复用过时确认。
  - 只拒绝 squash 等可选操作时按原 intent 跳过；拒绝本次交付才保留现场并停止。
- 截止点是本次调用的正常完成边界，不是等待确认；不得自动越过或自动续办被排除的 intent。

步骤 1 先解析策略参数并只读判定路径，核对该路径的 until 合法性；随后才能委托 start 或写入。
走 pr 的交付先只读核原 source 的平台 PR；已命中者进入步骤 2 的恢复路由，不先运行普通身份检查。
未命中且已锁定 adhoc 时先运行 adhoc-status；detached 传入已知 slug，completed 进入 2 的完成路由。
其余情况解析目标 Git 根并运行 check entry、branch，要求 ready。按下列顺序锁定交付：

1. 先由当前 feature/qa/dev、bugfix、hotfix、release 或 adhoc 分支推导在途交付。
   - 任一 kind 的 qa/dev 角色分支归属其 owner；使用 `delivery status` 返回的 `worktrees.owner.path`。
   - 其他分支使用 `git worktree list --porcelain` 中完整分支名对应的已有路径。
2. 再解析本次调用的 target（见下）；有唯一对象时按下文 target 规则锁定或停止。
3. 无 target 时优先锁定用户在对话中指定的交付，否则沿用当前已锁定的交付。

- 从其他目录进入时，只有上下文明确唯一交付目标才可切到它。
  - 多个候选按 confidence 策略选择，不按最近目录猜测；证据仍无法锁定唯一交付则停止并报告。

尚未存在本次交付时委托 `references/start.md`：

- 委托前先核 until；until start 直接进入 5，只报告解析结果，不创建 worktree。
- 已由 target 或用户指定 kind 与 PRP/Bug/版本则直接使用；未指定则按其步骤 1 列出候选。
- 主 Agent 按仓库证据与对话上下文选定唯一目标，按 confidence 策略裁定。
- 不调用初始化或规划流程，不发明 release 版本；hotfix 按 [版本规则](hotfix-version.md) 定版。
- start 成功后回到 1；collab-mode 尚待接手由步骤 2 交接；start 失败或停止则按其交接结束，不回 1。
  - start 内部到 until 时直接进入 5，不重复委托 start；已完成的启动产物如实保留。

已有交付与 start 返回后：

- ❌ 已有交付缺少 worktree 时停止，不能重新 start、抢占 checkout 或临时创建另一套分支绕过。
  - 该限制用于仍需 owner 写入或补验的交付；PR 已合并后的清理、发布或 backmerge 核对平台和 Git 后从主路径续办。
- start 返回后使用其 owner 与 roles，再创建 Goal。
- 记录 owner 分支与仓库的绝对路径、Git common dir，以及不会被 close-out 删除的主 worktree 路径。

### target

位置参数至多一个；第二个及以后的非 option token 停止并询问。

已知 option 为 `--manual`、`--until`、`--stop-at`、`--yolo` 与下表各项。
除这些外，以 `--` 开头的 token 不是 target，视为未知调用参数并停止。

| option | 取值 |
| --- | --- |
| `--external <roles或all>` / `--no-external` | 互斥；按 Hub 规则转交各 intent，并在已启动交付中覆盖本次选人 |
| `--roster` | `solo` / `min-tdd` / `competing-pair` / `coop-pair` |
| `--qa-strategy` / `--dev-strategy` / `--review-strategy` | 后跟一个取值 |
| `--design-model` / `--design-review-model` / `--write-tests-model` / `--implement-model` / `--code-review-model` | 每个 `--*-model` 后跟一个 token |

- 尚未 start 时把 `--roster` 转交给 start；已有交付再带 `--roster` 则停止。
- 按受托 intent 接受的参数原样转交细项。`--design-model` 与 `--design-review-model` 只转交给 start 和 design。
- `--manual` 与 target 互斥；已有交付仅当 `manual: true` 时允许沿用该参数，否则停止。
- 省略 target 时不在此步选型，继续上方既有锁定规则。

按下列顺序自动分辨 Proposal 与 Bug，命中唯一对象即停止：

1. 完整 ID：符合 `prp-<4 位字符>` 则为 Proposal；符合 `bug-<4 位字符>` 则为 Bug。
2. 否则运行 `list --repo "$REPO_ROOT"`（proposal 与 bug，不限 status），在返回的 `id` 中精确匹配。
   - 仍无则用去掉 `prp-`/`bug-` 前缀的本体、以及 `path` 文件名中的 slug 各匹配一次。
   - 不匹配 title，不把 jot ID、SemVer 或路径当成功值。
3. 按唯一命中的对象处理：
   - 唯一命中 Proposal → feature，将该 PRP ID 交给 start。Proposal 对象
     已有在途交付则报告错误并停止，不续办、不重新 start；以 `list` 的 `in_progress` 为准。
   - 唯一命中 Bug：本地已存在 `bugfix/<Bug ID>` 或其 worktree 时，该 bugfix 为在途交付；
     若当前已锁定另一交付则报告错误并停止，不续办、不重新 start。
   - 已锁定 github-flow support hotfix 时不改维护线 Bug 副本。需修改 Bug 或补证时停止并交回 trunk，不切换 worktree。
     已有 trunk 修复的移植仍按 [Pick 已有修复](fix-pick.md) 续办。
   - 已锁定 release 或 gitflow hotfix、无上述 bugfix 分支时，不 start、不改绑。
     将 active `open` Bug 记入本次剩余开发工作。需补齐复现/恢复测试的 `fixed` Bug 交回 Select，按下文「已修复 Bug 补证」处理。
   - 唯一命中 Bug 的其他情况 → bugfix，将该 Bug ID 交给 start。

- 零命中、跨类型或多对象命中时按 confidence 策略裁定；关键事实缺失时停止，不猜测。
- 完整 ID 形态合法但 `list` 无此对象时报告缺失并停止。
- target 与当前已锁定的另一交付冲突时报告错误并停止，不改绑。

### 截止点与自动裁定

入口先读取 `references/deliver-policy.md`，解析 until / stop-at / yolo，再执行任何委托。
在每次内部委托、并行分派和 decision 前应用同一策略；传入当前事件、调用栈与有效截止点。
同步传递本次有效 yolo 模式、阶段实耗、目标和返回点，直至接管、审批返回及嵌套返工结束。
Jev 可选加速与 confidence 的输入、阈值、fallback 和确认返回均由该策略规定。

### Goal

Goal 指宿主提供的目标/待办设施（如 Cursor 的 CreateGoal/UpdateGoal）。
宿主没有该设施时跳过本节全部 Goal 操作，改在步骤 5 的最终报告中说明进度与完成判据。

- 锁定交付与 owner 后，为本次调用创建 Goal；until start 不创建 owner 或交付 Goal。
- objective 写明交付标识、有效 until 与完成判据；含父 intent 内部被截止的实际子步骤。
- 每次 deliver 会话只创建一次；同范围续办时不重建。已有同一交付、同一范围的未完成 Goal 时复用。
- 已有其他或更大范围的 active Goal 时不覆盖、不提前完成、不另建冲突 Goal；只报告本次范围进度。
  - 允许进入 pr 时，按 [Goal 与持续推进](pr.md#goal-与持续推进) 核验阶段完成或复用父 Goal。
  - 更大范围 Goal 纳入本次收口及完成判据，保留其余目标；close-out 完成不代表父 Goal 完成。
- 内部委托传入该 Goal，子 intent 不得提前将它置 complete；正常等待保持 active；暂停、预算限制与阻塞按宿主规则处理，不假称完成。
- verify 失败后，保契约路径尚未穷尽且满足任一条件（普通模式未触线或有效 yolo 委托）时，不得将 Goal 标记为 `blocked`。
  自动续办须核查剩余保契约修复路径，不得仅凭同一份失败报告标记 `blocked`。
- 仅本次创建或同范围复用的 Goal 可在步骤 5 置 complete：核验允许工作已完成且未越过截止点。
  无截止点时核对 close-out 实际成功后才置 complete；证据不足或部分失败时保持 active。
- 到 until 仅表示本次范围完成，不声称交付已收口，也不勾选因内部截止而未完成的父 intent。

### 从当前证据选择剩余工作

步骤 2 结合 `objectives.md` 勾选、`delivery.json` 身份、对话确认、未完成子步骤、
产物、Git 历史及执行者状态判断。按下表自上而下命中即停止，不并行套用多行。
先应用 until 截止点，再查表；进入 pr、close-out 前按 deliver-policy 核用户确认；任何表内委托、回退或重试都不得越过截止点。

- **进度只认 objectives 勾选**；未完成子步骤同时读取同一 objectives 的准备说明，不以 gate 或一次 check 选型。
  - 存在「start 步骤 5 未完成」时，即使 start 已勾也先按 [Post-start check](start.md#post-start-check) 恢复。
  - 不重新 start 或重跑 hook；先应用 until，排除 start 时只报告未完成，不跳到后续阶段。
  - report（code-review.md / verification-report.json / fact-audit.md）只证明做过与声称结果。
- 角色尚在时从对应 qa/dev worktree 读取各路提交与交接说明，不因 owner 尚未合入就重复分派。
- 角色已集成并清理时读取 owner 的两路证据，不把正常清理当作缺失而重建角色。
- 已有执行者先接续并等待，不另起第二个 Agent 操作同一角色 worktree。

选型含语义 decision 时按上方 confidence 策略评分；objectives 已明确的确定性选型直接查表。

- Execute 已打开 verify 小 loop 时，先恢复其原 scope/选题与待修绿/待复审状态，完成后才返回 Select。
- 不因 code-review 退勾提前选择该 intent；原 verify 负责先修绿再按[单人增量规则](code-review-sharding.md)派增量审查。
- 恢复使用已有调用栈、objectives 续办备注或草稿，不新增 gate；无法恢复原范围时停止报告。
- PR 已提交但尚未完成收口时，即使 objectives 全勾，也按 PR 恢复路由续办，不进入完成报告。
- PR 返工上下文优先于普通选择表；每次仍先核当前 until，再补齐该父流程的未完成子步骤。
  - 保留原 PR/MR 与返回位置；补审补测完成后恢复 pr 更新原 PR 并轮询，不重新准备整套发布材料。
  - 原 source 已删除或 owner detached 的清理恢复从主 worktree 带原 source 续办，不要求缺失的 owner branch。


| 当前状态 | 后续处理 |
| --- | --- |
| start 未完成 | 含准备说明中的「start 步骤 5 未完成」；续办原步骤，锁定已有 owner |
| release 缺 integrate checklist 项或正文未写工作线 | 停止；须有 integrate 项且工作线四选一 |
| release collab-mode 联调未完成且尚待接手 | 按 `collab-mode.md` 交接并结束；保留未完成进度与 Goal |
| release integrate 未勾 | 执行 `$mdf integrate`；同 worktree / collab-mode 不开通道；不联调不得留未勾 |
| pick 未勾 | 在 owner 委托 [Pick 已有修复](fix-pick.md)，完成后返回 Select |
| `needs_design: yes` 且 design 未勾 | 在 owner 委托 `references/design.md` |
| roster ≥1、未完成路数 ≥2 且前置满足 | 并行委托 write-tests / implement |
| roster ≥1 且全部 qa/dev 中恰好一路未完成 | 主 Agent 用 git -C 续办，不切会话 |
| `needs_design: yes` 且 roster `0,0`，write-tests/implement 未勾 | owner 串行 write-tests → implement |
| objectives 的 owner 开发项未勾 | owner 按 objectives 完成开发（`has_dev: no` 时该项须已由 start 预勾） |
| owner 开发（或等价开发项）已勾且 converge 未勾 | 在 owner 委托 `references/converge.md` |
| release 或 gitflow hotfix 有待补证的 `fixed` Bug，consolidate 未勾 | 在 owner 执行下文「已修复 Bug 补证」，完成后回 Select |
| release 跨 worktree 联调且对端验收未通过 | 保持通道，send 本端结果并等对端；不进入审查 |
| release 联调且尚未确认计划内开发与联调改动已完成 | 按所选模式确认两端冻结；collab-mode 由接手 Agent 核实；不进入审查 |
| converge 已勾（或无未勾 converge 项）、lint 未勾 | owner 委托 `references/lint.md` |
| lint 已勾、code-review 未勾 | owner 委托 `code-review.md`（release 另须 integrate 已勾） |
| code-review 已勾、verify branch 未勾 | 委托 `references/verify.md`（branch；失败现场修到绿） |
| verify branch 已勾、配置了 hook 但尚未执行 | 按 pre-gitflow-finish 执行；按实际改动补审补测或进入 fact |
| verify branch 已勾、fact audit 未勾且无待修复结论 | 核 hook 状态；委托 fact-audit，返回 Select |
| fact audit 已报告可修 finding，尚未通过 | 核 until 后委托 fact-update，按其内部审阅交接 |
| catch-up 未勾 | 委托 `references/catch-up.md`，同步远端同名分支并增量验收 |
| consolidate 未勾 | 委托 `references/consolidate.md`，收敛材料和对象状态 |
| github-flow release 且 publish 未完成 | 委托 `references/publish.md` |
| merge/pr 未完成 | 按模式委托 `references/merge.md` 或 `references/pr.md`，内部完成 target 集成与增量验收 |
| Gitflow 发布交付已 merged，publish 未完成 | 委托 `references/publish.md`，发布实际 merge commit |
| 合入及所有适用前置阶段已完成，close-out 尚未实际完成 | 委托 `references/close-out.md`，核验、回合及清理 |
| support hotfix 已 merge，publish 未完成 | 使用原 source 和固定 version 委托 publish |
| support hotfix 已发布，PR mode 记录未同步 | 委托 `references/sync-changelog.md`，完成后再 close-out |

剩余工作与失败处理：

- fact 前的 hook 读取 [pre-gitflow-finish](pre-gitflow-finish.md)；失败仅汇报，
  非文档改动退勾后回到本表补审补测；已执行的 hook 不因补测或 fact 重审而重跑。
- 修复 Bug 时（含 `bugfix` 交付与 release / gitflow hotfix 直接修复）按 [Bug test 契约](known-bug-tests.md) 执行，改生产实现前确认有效红灯，标为 `fixed` 前恢复测试并验证。
- release/hotfix 可修 Bug，不另开 bugfix，不写 bugfix child Change。support hotfix 只读 Bug，不执行 Bug 记录写入或补证。
- 步骤 3 的被委托 intent 完成后返回 2；各 intent 的“结束”只结束该次内部委托，不结束 deliver。
- merge/pr 的 target 前进、review/CI 反馈与冲突，在该调用内继续 incremental-integration。
  增量验收通过后更新原 PR/MR 或重试本地 merge，保留已通过的基线步骤。
- close-out 的 backmerge 返工按 pr-close-out 的回合验收规则续办，完成后继续核验和清理。

- 内部委托到 until 时逐层返回截止点与未完成子步骤，直接进入 5；不把截止当作失败或自动重试。
- fact audit 的可修 finding 交回 Select；外部阻塞、缺证据或低 confidence 待确认不擅自启动 fact update。
- 步骤失败按 [返工预算与挂起](deliver-policy.md#返工预算) 核实阶段与会话计数，普通模式触线即停写并交接五段摘要。
  yolo 继续记录实耗，免业务返工轮数限制。等待到期、用户停止、不可恢复阻塞和上下文缺失仍按原规则挂起。

### 已修复 Bug 补证

本节处理 release 或 gitflow hotfix 在首次 consolidate 通过前收到的补证请求，沿用原 owner 和版本。
已完成 consolidate 的返工仍走原父流程的增量验收，不退勾已完成的主线。

1. 将 target 或 consolidate 交回的 Bug ID、缺失证据和返回位置记入 objectives 续办备注，同一项不重复添加。
   退勾 lint 至 consolidate，不改 `has_dev`，不重开开发或 converge。
2. 按 [Bug test 契约](known-bug-tests.md) 在 owner 补齐复现命令或恢复测试，核对红灯证据并完成回归与 smart 验证。
   仅恢复已通过的测试时不改生产实现。补证失败时保留备注并停止，不重试 consolidate。
3. 提交补证结果并清除对应待办，提交说明含完整 Bug ID，保留 `fixed`。回 Select 完成 lint、code-review、verify branch、fact 和 catch-up，
   不重跑已执行的 hook。回到原 consolidate 续办 bug close，通过后才可关闭 Bug。

### 并行委托与 worktree 身份

并行阶段读取 `references/write-tests.md` 与 `references/implement.md`。

步骤 4：所有在 until 边界内、当前可并行且互不依赖的 intent 必须分别交给 subagent，不由主 Agent 串行代做。

- roster ≥1 时并行组合为全部 qa 的 write-tests 与全部 dev 的 implement。
  - 须已确认并提交同一 design 与共享底座。
- qa 与 dev 互不传入路径；同侧多路亦互不传入兄弟路径。
- 两路已有一条运行时，等待其结果并启动另一条可执行的空闲路；不得重复创建执行者。
- 仅一路未完成走步骤 3，由主 Agent 用该角色绝对路径与 `git -C` 续办，不走步骤 4。
  - 禁止把主 Agent 会话切离 owner，禁止 `move_agent_to_root`。
- 步骤 4 的 subagent 按其 intent 用角色绝对路径操作，不切会话根；禁止新建
  worktree、禁止切到 owner、禁止要求用户切换；禁止 `move_agent_to_root`。
  - roster `0,0` 不走步骤 4。
- 不把有前后依赖的 converge、code-review、fact update、close-out 并行；同一可写 worktree 不并发派工。
  - code-review 的 reviewer 严格只读，通过会话返回独立报告；全部齐全后 main Agent 才核实、修复。
- design 与 converge 不走步骤 4；由各 intent 自行启动恰好 1 个 owner subagent。
  - design 在 Baseline 提交后另派恰好 1 个只读 design-review，不建角色 worktree。
  - 主 Agent 委托原 intent 后等待其完成，期间不写入 owner。
- code-review 内部按其契约的本轮应派人数启动独立 subagent 审查，按其契约执行，主 Agent 汇总修复。
  - reviewer 不写文件、不运行 tests；main Agent 核实 finding 并构建 failing test。
- 分派时只把该 intent 在 roster.models 中的值写入对应任务，按口语描述现场解析（可多个模型）。
  - 没有该键则该路不提模型或 effort。
  - 不得把其他 intent 的模型写入本路任务。
- 资源不足时等待已有执行者释放；无法提供所需 subagent 能力时报告阻塞，不悄悄降级串行。

分派前主 Agent 从 owner 的 `delivery status` 取得现有绝对路径与分支名：

- 规范化后的 owner、qa、dev 路径必须两两不同，且与 Git worktree 清单中的分支绑定一致。
- 固定本轮 owner 的 design 基线提交；并行期间不推进 owner，不修改目标、设计或共享底座。
- 步骤 4 每槽先填 [公共派工头](dispatch-header.md)，传入固定设计提交、阶段余额、本槽独占额度与 intent，再附角色材料。

| subagent | 必须使用的路径与分支 | 写入职责 |
| --- | --- | --- |
| write-tests | `worktrees.qa` 项的 path/branch（index 1 如 `qa/feature/<slug>`） | 测试、配置及阶段证据 |
| implement | `worktrees.dev` 项的 path/branch（index 1 如 `dev/feature/<slug>`） | 实现及阶段证据 |
| code-review 的审查者 | owner 的同一绝对路径与固定 review_head | 严格只读；不运行 tests，由 main Agent 落盘报告，不建立角色 worktree |

主 Agent 分派前，以及 qa/dev 首次操作时运行内部 CLI：

- `worktree-check --repo <角色绝对路径> --owner <owner绝对路径> --role <qa|dev> [--index N]`。
- 脚本核对 Git 根、完整分支名、worktree 清单绑定与 Git common dir；不匹配则停止，不写入。
- 角色依原 intent no-ff merge owner 后，追加 `--design-commit <固定设计提交>`
  再检查共同基线与 fingerprint。
- main Agent 替审查者核对 `--role owner --expected-head <review_head>`；reviewer 仅接收只读任务。

路径约束：

- 所有命令显式指定该 worktree 的工作目录或 `git -C`，文件写入使用该 worktree 下的绝对路径。
- 不得假设 subagent 继承主 Agent cwd；工具自动分配的其他 worktree 不替代 MDF 角色树。
- 仅 Cursor 主 Agent 可按 `common.md` 调用 `move_agent_to_root`；其他宿主与
  subagent 一律绝对路径绑定，横幅随绑定的 worktree 更新。
- 不能绑定并验证指定路径时停止，不在默认目录开工。
- main Agent 验证 reviewer 的 owner 与 review_head；reviewer 严格只读，main Agent 负责复现与报告落盘。

### 等待、交接与收口

等待：

- 用宿主的完成通知或有界阻塞等待已派任务 ID；slot 满时等已有任务完成，不主动 sleep、循环查询或重复派工。
- 保存任务 ID、worktree、预期分支/head、已收到的报告和绝对截止时间。宿主单次返回后用原句柄和剩余预算续接。
- 总预算默认一小时。到期保留在途执行者，报告未交接任务和恢复位置；收到续等授权后再开启新预算。
- 宿主缺少通知或阻塞等待能力时报告阻塞。恢复后核验交接身份，已完成的角色不重派。
- 主 Agent 等待所有已派阶段完成或明确阻塞，不在任一路仍运行时执行 converge 或删除角色 worktree。
- 任一路到 until 时，先等其他已派写入者完成或暂停到可交接点，再进入 Report；不跨界续办。
- 子 intent 的低 confidence decision 返回主 Agent 的步骤 6；保留其任务与精确 resume 位置。
  - 无依赖的其他路可继续；共用设计、目标或测试契约的 decision 未决时，先暂停受影响的写入者。
  - 用户确认后 resume 同一 subagent，不创建第二个执行者，也不由主 Agent 代写。
- 非 yolo 的步骤 3、4 进入步骤 6，且 Hub 写任务已无独立工作时，按 Hub 审批暂停冻结该路余额。
  只读分片、独立 intent、PR 与联调等待、`--yolo` 不冻结。请求、heartbeat 或 blocked 本身不冻结。
- 原范围获批后复核现场，resume 原执行者，只使用剩余时间。审批耗时本身不要求第二次续等授权。
- 重入先查 `hub status`。`active[T]` 缺失时停止重放，核实终态；不得凭孤立归档重派或授予写权。
- 一条失败时保留另一条已完成产物；如需修改共同设计，先暂停所有仍在写入的执行者。

交接：

- 各路交接报告实际绝对路径、分支、最终提交 hash、验证/自检结果及未解决项。
- 主 Agent 对各路再次调用同一 worktree-check，传入固定设计提交并追加 `--handoff`。
  - 脚本检查 clean、共同设计，以及 tests（qa）或 implementation（dev）内容是否已提交。
  - ❌ 不以 gate 文件是否存在判定阶段完成。
- 失败保留现场，不以 subagent 的“完成”摘要替代检查；全部交接通过后返回 2 进入 converge。
  - owner 在进入 converge 前确认 write-tests / implement 已在 objectives 勾选。
- implement 以未决交回测试争议时由主 Agent 按 confidence 策略裁定，
  按裁定续办对应路；改测试按 `delivery-contract.md`「修改与提交权限」取得批准。
- 合并、测试修改批准、worktree 清理均委托 converge 原流程，不手工 cherry-pick 或删除角色来冒充集成。

完成判定：到 until 与交付实际收口分别核验，单阶段结束不能代替其余范围的完成证据。

- 到 until 时核对允许操作的证据与仍在运行的执行者，报告已完成阶段、截止点与剩余工作。
  - 内部截止时列出尚未完成的父 intent 与 resume 子步骤，不要求父 intent 冒充完成。
  - 不勾选被排除 intent、不声称交付已收口。不自动调用 next 或另开 deliver 越过截止点。
- 无截止点时，步骤 5 必须取得 close-out 的实际成功结果。support hotfix 还须确认 publish 与适用的 sync-changelog 已成功。
  - 按分支核对合并、源分支删除，以及 release/hotfix 的 tag 和推送；owner 仍存在时核对其 detached 状态。
  - 走 pr 的交付另核远端 source 已删除及 remote_deleted=true；远端清理失败或不确定时不完成 Goal、不删除保留的 owner。
  - owner 已被外部删除时如实报告，以平台与实际 Git 完成证据核收口，不重建工作区，也不再执行删除。
  - 用步骤 1 固定的主 worktree 核对，不依赖 owner 的分支身份。
- 若 close-out 部分失败，记录已完成操作与未完成项，按其恢复规则交接，不重放已经发生的发布操作。
- 报告本次完成的阶段、验证、Git 结果或具体阻塞，以及所有仍存活的 subagent 和未完成交接。
- 仅在实际 close-out 完成且核验、Goal 与报告完成后，默认删除本次临时 owner 和 backmerge worktree，不再单独确认。
  - 按 [工作区清理](close-out.md#工作区清理) 核对保护对象和失败现场；不再使用 confidence 策略。
  - 到 until 时不清理尚在交付中的 worktree；用户明确要求保留时遵从。
  - 从主 worktree 将清理作为最后一次 tool call，报告实际结果并结束本对话。
- 上下文恢复时用上述现有产物与实际 Git 状态重新核验，不依赖未落地的内存完成标志。

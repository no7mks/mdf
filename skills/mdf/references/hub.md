# 本机 Hub

前提为同机、同一 OS 用户、互信会话。无跨机认证或进程沙箱。
主仓库 `.mdf/tmp/hub/` 供全部 worktree 共用。单份 `state.json` 决定授权，目录和孤立结果均不授予执行权。

## 决策树

```text
┌──────────────────────┐
│ 1 Dispatch           │
└──────────┬───────────┘
           ├──── 未获授权 ────→ [停止]
           ▼ 已授权
┌──────────────────────┐
│ 2 Accept             │
└──────────┬───────────┘
           ├──── 完成 ────→ [返回]
           └──── 中断 ────→ [保留现场]
```

## 工作流（唯一执行契约）

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Dispatch | 脚本 | 核对在途并登记资源 | 授权与输入摘要 | 2 | 保留现场 |
| 2 | Accept | 约束 | 等待交卷，核对阶段证据并释放 | 回执与阶段证据 | 结束 | 按中断规则续办 |

## 选人和续办

命令统一使用 `python3 -B "$MDF_ROOT/scripts/mdf.py" hub <action> --repo "$OWNER"`。
外部会话按 [Worker](worker.md) 等待。裸 Agent 可直接运行 claim 并按返回的 shared 和 local 执行。

1. 进入 deliver、独立 intent 或单路续办时，先用 `status` 查占用，`workers [--delivery <slug>]` 查在线声明。
   有在途先找回 task_id 和 attempt，不重派。没有外部 Worker 且未强制外部时，沿用原生人选、流程和账本。
2. 先按原 intent 决定实际人数、模型和范围。审查按[分片计划](code-review-sharding.md)派发。只读旁路禁用 Hub。
   只给每槽自己的输入，禁止复制兄弟 reviewer 或 best-of-n 的上下文、正文和报告。
3. 每个 designer、baseline、design-review、reviewer、qa、dev 和 converge 都先 dispatch。按精确槽位、角色池、原生顺序选人。
   仅 `created=true` 且 `worker_id=native` 时启动一次原生执行者。queued 只等待。找回旧任务时按其状态续办。
   外派槽由 owner 执行 dispatch、wait、验收与中断处理；用户启动的 Worker 执行 claim。代启新的外部进程须用户单独授权。
   禁止 owner 为填补 queued 槽调用 `hub serve`、`hub claim` 或自行拉起外部 Agent 进程；`--yolo` 的超时、失败及 fallback 沿用下方中断契约。
4. `--external reviewer,qa` 或 `--external all` 强制相应可外派槽等待。逐槽传入匹配的参数。
   显式选择一组角色时，其余槽 dispatch 用 `--auto` 恢复自动选人；省略选择则沿用 start 配置。
   无对应槽位、模型不符或与 `--no-external` 同时指定则停止。后者只给新任务选原生，不能绕过已有占用。
5. start 在本机分支 config 保存交付 instance 和外派选择；独立无账本审查在 payload 自行提供 instance。
   强制 designer 同时覆盖 baseline。后续调用的显式选择覆盖本次路由。独立 baseline Worker 优先，其次是同轮原 designer，再匹配其他 designer。
6. 草稿只读。主 Agent 核对报告并确认方案后才派发 baseline，在 payload 提供 confirmed_design 原文。
   配置 roster.models.design 时，主 Agent 按冻结描述选定具体模型。model_request 传描述原文，model 传解析后的宿主模型标识。
   Core 核对冻结描述与 Worker 声明。designer 领取 baseline 时仍按该描述核对，不改用 design-review。
   Baseline 验收后另派 design-review/design-review。该槽只核对 roster.models.design-review；没有该键则任务不带模型。
7. design-review 的 confirmed_design 必须与已验收 Baseline 收到的方案原文一致。
   同一 output SHA 在未 cancelled 且未 failed 时不能再派。这两种结果之后可以再派该 SHA。新的 Baseline 提交可以再派。
   没有 `roster.models.design-review` 时，payload 不得含 model、model_request 或 effort。

## 派发输入

- dispatch 仅在有效委托时加 `--yolo`，默认普通模式。同轮同槽、输入、local 与模式均相同才原样返回 `created=false`。
  模式冲突时核对返回的任务身份与状态，不改在途 attempt。已验收保留回执，queued 可按原规则取消再派，禁止为刷新计数重建任务。
- `shared.yolo` 是当前 attempt 的布尔值。直接派工、Hub native 与外部 Worker 的额度表示一致。
  普通模式两项均为非负整数，yolo 均为 `unlimited`，不能据此扩大权限。

```bash
python3 -B "$MDF_ROOT/scripts/mdf.py" hub dispatch --repo "$OWNER" \
  --kind code-review --slot reviewer-1 --payload-file "$INPUT" --external reviewer
```

`payload.instructions` 必须以填好的 [公共派工头](dispatch-header.md) 开始，后接本槽任务正文。
Code Review 和 design-review 仅传本槽正文，Hub 按 [Code](code-review.md#独立审查) 或 [Design](design.md#design-review-opening) 自动填头和固定段。
首派 decision 写清 orchestration、until、yolo、额度和已排除路径。派工头不能替代已核实的父裁定。

错标保留 ID、原回执和反证，禁止代改。直接原生由责任槽纠正。Hub 未 release 且现场不变时 resume 原槽并计实耗。
漂移须确认停写，适用时 release --discard --confirm-stopped，重新准备，不刷新额度。

- 已 release 为 accepted 且未封存时，在原固定输入上派发纠正。payload.correction_task 指向错标槽已释放的 task_id。
  Hub 按原计划与该 task、attempt、回执摘要派生 round，重试复用。保留旧任务、历史与用量，沿用隔离、外派和预算。
- 2A 改交后重建 boundary，受影响的已释放 2B 使用同一 correction_task 重验，再裁定。不要重领旧任务、空修复或代改状态。
- 已封存或输入变化时保留原链，回原入口重审。

- 主 Agent 首派在 `payload.decision` 填本 attempt 的 stage_remaining、slot_quota 和已排除路径。
  若 Owner 明确转授本槽一次性动作，在此列范围与跳过项；instructions 只引用本 attempt 的 decision。
- resume、takeover、fallback 均用 `--reason` 传入重新结算后的实值和当次决议。Core 用它整体替换 decision。
  前一 attempt 的权限与额度随之失效。缺额度按 0，缺 Owner 当次授权按常规门禁。

输入为 UTF-8 JSON 对象。放在 checkout 外或已忽略的临时目录。payload 的所有字段都计入 input_digest，模式单独比对。

| 字段 | 内容 |
| --- | --- |
| delivery_slug、instance、round | 交付名、交付实例和本轮标识，均为非空字符串 |
| instructions | 本槽完整任务、操作顺序、限制、验收要求和报告格式 |
| design_commit | qa/dev 固定设计 SHA，省略时取当前 owner HEAD |
| run_dir、left、head | 仅实际派发后使用的 review-packet 目录及固定端点，先按[派发响应](code-review-sharding.md#派发响应)分流 |
| plan_sha256、snapshot_digest | 取自 plan.json，Hub 在 owner 重算计划和快照，按授权槽注入 packet |
| single_incremental | 与本轮计划一致。禁止自报人数、范围、规则、packet 或 patch |

- 保全旧审查包后，Hub 对新完整轮和它的每层 repair 分别用本层计划摘要作为 round。
  同一输入重试继续原任务。派发提交前发现旧包已移动或切换中时返回 stale_head，先核对当前目录和计划再续办。
- 2A 依次用 code-review / reviewer-1 至 reviewer-S。2B 用 code-review-boundary / reviewer-(S+1)，先验收 2A。
  - 2A 的 patch_sha256 取本槽 shard_digest。dirty 交卷与 release 都要复核分层文件和 snapshot_digest。
- 只按重算的实际计划判定隔离复领。standard 的 1+24 与 1+25 均禁止同一 Worker 从 2A 再领本轮 2B。
  - 强制外派须另派 Worker 或按原授权与等待预算显式 hub fallback。非强制无合适 Worker 走 native，不能省略 2B。
  - 派发前按最长合法 worker_id 核对完整 claim 封装。后续 worker_id 最长 96 个 ASCII 字符，实际领取时再次实测。
  - 多页仍为一个逻辑槽。owner 将 pages 按页落盘、逐页验收后再 release。每次投递核对完整 JSON，2B 为 128 KiB。
- 分片可分波或逐槽 wait → 验收 → release。wait 有完成片即返回，未完槽继续等，所有片和 2B 共用等待预算。
- 仅重算为 sharded、槽位互斥且宿主声明隔离时可同轮复领。replicate、best-of-n 仍须独立执行者。

`kind/slot` 可用 `design/designer`、`baseline/baseline`、`design-review/design-review`、`write-tests/qa-1`、`implement/dev-1`、`converge/converge`。
规则指纹沿用审查协议版本语义。输入另含 HEAD、index、tracked 和未忽略 untracked 内容摘要。
修改输入时先处理原授权，再开新轮。

## 交接

原生执行者使用 worker_id 为 native，和外部执行者遵循同一交接。Worker 参数为
`--task <id> --attempt <N> --worker-id <id>`。owner 侧 release 和 pause 省略 worker-id。

1. qa/dev 派发及开工先核身份。在首次合入前调用 `prepare`，仅合入返回的固定 owner SHA。
   合入后调用 `prepared`，核对设计基线和 owner 祖先关系，再执行原 intent。
2. `submit --status done --result-file -` 从 stdin 读 JSON。也可用本任务目录下 `staging/` 的文件。
   写入者加 `--output-sha <实际 HEAD>`。交卷后保持占用，原样重交才幂等。
3. owner 用 `wait --task <id> [--task <id> ...] [--timeout 3600]` 阻塞等报告。
   审查按原契约复核范围和静态证据。写入核对 objectives、测试和交接 SHA，多路由 owner 汇总勾选。
4. 验收后 `release --task <id> --attempt <N>`。reviewer 复核内容快照，qa/dev 再核设计与 handoff。
   全部只读槽释放后才能修复。回执不代替阶段验收、code-review.md 或验证报告。
5. converge 在 PR squash 前登记整组写权。用 `delivery roster-join --hub-task <id> --hub-attempt <N> --hub-worker-id <id>` 合入。
   squash 计划附 `hub_task` 、整数 `hub_attempt` 和 `hub_worker_id`，使用同一授权。
   续办沿用同组。仅接受已验证、tree 相同的 PR squash。其余漂移停止，保留现场。完成原验收后交卷并释放。

## 中断

- wait 遇 blocked、failed、暂停确认、pending 待决请求或超时即返回各路状态、待完成 ID 和剩余秒数。
  任务仍 active 且有 pending 请求时，wait 返回该请求，任务继续计时并留在 pending ID 中。
  heartbeat 不续期。`wait --renew` 只重置已标记 timed_out 的任务预算。全部未超时时返回 invalid_arguments。
  `wait` 与 `wait --renew` 都不得给 paused 初始化或改写 deadline。共同决策先逐路 pause，等写入者确认 paused。
- 非 `--yolo` 的 deliver 在步骤 3、4 进入步骤 6，且写任务已无独立工作时，才使用审批暂停。
  只读分片、独立 intent、PR 与联调等待、`--yolo` 不引入审批冻结。请求本身不冻结。
- 当前 active 写入者用 `heartbeat --request-file <JSON>` 上报。JSON 含本 attempt 唯一 `id` 与 `scope`、`return_to`、`evidence`。
  新请求限 active。原 worker 在 active、pausing、paused 可重传原请求，只读返回请求 state 和当前 status，不代签停写。
- active 或 pausing 到期优先返回 timed_out，保留首次 prior。
  每个 attempt 同时最多一条 pending。同 id 同内容回读原状态；同 id 异内容、并发第二条或重开已处理 id 均拒绝。
- Worker 用 `heartbeat --await-decision <id> --timeout <秒>` 有界等待本轮该请求。与上报、`--paused` 互斥。
  等待不持 state.lock，不起算、不续期。调用时限先到只返回 pending。禁止 sleep 或循环查 status。
- 无需人工暂停时，主 Agent 用 `resolve --task <id> --attempt <N> --request-id <id> --outcome continue|stop --reason <决议>`。
  仅匹配的 active pending 可处理。相同裁定重放只读回执，冲突拒绝。任务仍 active，deadline 不变。
- 须等 Owner 时，对每个受影响写任务执行 `pause --approval-file <JSON>`，保存 approval 并进入 pausing。
  有 pending 时材料须与该请求一致。无 pending 时须使用本 attempt 未用过的 id。只读或 yolo 任务拒绝审批标记。
  无该参数是普通 pause，不生成 approval。普通中断优先时将 pending 标为 interrupted。两种 pausing 都仍计时。
- 原 Worker 确认停写后执行 `heartbeat --paused`。主 Agent 不代签。已 paused 时原身份可读回 paused，不刷新 heartbeat。
  审批确认写入 stop_snapshot、确认时刻和余额，并清空活动 deadline。普通确认不存审批余额。
- `queued`/`active`/`pausing` 且 deadline 非空时，`now >= D` 归超时。超时正常返回，exit 0 且 `ok=true`，调用方须检查 result。
  pause 过期返回 `status=timed_out` 的 task。`heartbeat --paused` 过期返回字符串 `timed_out`。不得把超时当成停写成功。
- resume、takeover、fallback 在入口和最终切换都检查写任务是否到期。到期不换轮、不重置 D、不授予写权。
  仅入口已是 timed_out 时，才按原授权 takeover 或 fallback。resume 不能从 timed_out 直接续办。
- 审批 paused 恢复时按确认余额计算新 deadline。`queued`/`active`/`pausing` 写任务合法转交继承原 D。
  只读审查分片不套用该继承规则。普通 paused、已交卷、failed 或 blocked 换轮后 D 为空。
- 每次成功换轮先完整归档旧轮，再清除 approval、stop_snapshot、request、回执、已用 id 与冻结字段。
  `wait --renew` 保持同一 attempt，不清理这些字段。孤立归档或 envelope 不代表已切换。
- `claim` 先在独立 transaction 结算全部过期 queued 写任务，再匹配和 forced 的 strict 校验。其他槽报错不得回滚已结算项。
  过期项不返回 envelope。submit 在接收新交卷和写 result_ref 前检查到期；截止前已成功提交的原样重交仍幂等。
- `resume --task <id> --expected-attempt <N> --reason <决议>` 把占用直接交给原执行者的新轮次。
  换人使用 `takeover` 和相同参数，并在确认停写后加 `--confirm-stopped`。
- `status`、`wait` 返回任务累计的 failures 与 rejections。普通模式 failed 后 resume、takeover、fallback 共用 10 次失败重跑。
  done 或 done_pending_accept 经 resume 打回最多 4 次。只检查本次动作对应计数，成功换轮才递增。
  yolo 两项免限，仍记录实耗。切回普通按累计值判断，不影响验收、查询、停写或释放。
  主 Agent 将新增失败重试和验收打回计入所属阶段返工预算。paused 续办、timed_out 接管或降级不消耗失败重试次数。

- resume、takeover、fallback 可传互斥的 `--yolo` 或 `--no-yolo`。省略时沿用原任务模式。
  新委托接管或模式变化必须显式选择，普通接管旧 yolo 用 `--no-yolo`。不得从 `--reason` 推断模式。
  仍须核验原停写与审批快照、锁、轮次和 deadline。新 attempt 按本次模式判断额度、审批和 fallback。失败不切换、不扣费。
- reviewer、designer 与 design-review 在 done、failed、blocked、timed_out 或 paused 时快照漂移，确认停止后用 `release --discard --confirm-stopped` 作废报告并释放。
- converge 的 release、resume、takeover、fallback 与 `heartbeat --paused` 和在途合流、squash 共用 join.lock；锁忙时保留原授权。
  审批 paused 换轮前复核 stop_snapshot，包括未 joined 角色与 winner。现场漂移则停止，保留余额，不写新授权。
- 已获授权的 failed 写任务在 release、resume 前须确认子进程均停写并加 `--confirm-stopped`。
- 排队取消用 release。同轮同槽可重新 dispatch，已验收的任务仅同模式复用原回执。已开工超时仍保留占用，确认停写后才可释放或转交。
- 失败、超时或预检不通过时，显式外派先阻塞询问。确认后用 `fallback` 加 resume 的参数和 `--confirm`。
  已开工写入仍须 `--confirm-stopped`。仅本次有效模式为 yolo 时 reviewer 可直接 fallback，由主 Agent 补审。
  在最终报告与 code-review.md 明示 fallback 的槽位和原因。
- `status` 返回 active 任务、native 命令占用和 pins 交接记录。native 的 running 表示进程锁是否仍被持有。
- 原生命令中断后可重试原命令。若放弃续办，确认相关子进程也已停写，再用 `recover-native --key <key> --confirm-stopped` 释放占用。
- `gc` 清理终结满 7 天且未被交接引用的任务，以及超过 7 天的离线 Worker 声明和空闲锁文件。状态损坏时停止，不得重建空记录。

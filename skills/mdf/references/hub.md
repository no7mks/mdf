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

```bash
python3 -B "$MDF_ROOT/scripts/mdf.py" hub dispatch --repo "$OWNER" \
  --kind code-review --slot reviewer-1 --payload-file "$INPUT" --external reviewer
```

`payload.instructions` 必须以填好的 [公共派工头](dispatch-header.md) 开始，后接本槽任务正文。

- 主 Agent 首派在 `payload.decision` 填本 attempt 的 stage_remaining、slot_quota 和已排除路径。
  若 Owner 明确转授本槽一次性动作，在此列范围与跳过项；instructions 只引用本 attempt 的 decision。
- resume、takeover、fallback 均用 `--reason` 传入重新结算后的实值和当次决议。Core 用它整体替换 decision。
  前一 attempt 的权限与额度随之失效。缺当次额度按 0，缺 Owner 当次授权按常规门禁。

输入为 UTF-8 JSON 对象。放在 checkout 外或已忽略的临时目录。所有字段都计入 input_digest。

| 字段 | 内容 |
| --- | --- |
| delivery_slug、instance、round | 交付名、交付实例和本轮标识，均为非空字符串 |
| instructions | 本槽完整任务、操作顺序、限制、验收要求和报告格式 |
| design_commit | qa/dev 固定设计 SHA，省略时取当前 owner HEAD |
| run_dir、left、head | 普通 reviewer 使用的 review-packet 目录及固定端点 |
| plan_sha256、snapshot_digest | 取自 plan.json，Hub 在 owner 重算计划和快照，按授权槽注入 packet |
| single_incremental | 与本轮计划一致。禁止自报人数、范围、规则、packet 或 patch |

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

- wait 遇 blocked、failed、暂停确认或超时即返回各路状态、待完成 ID 和剩余秒数。
  heartbeat 不续期。`wait --renew` 只重置已标记 timed_out 的任务预算。全部未超时时返回 invalid_arguments。共同决策先逐路 pause，等写入者确认 paused。
- `resume --task <id> --expected-attempt <N> --reason <决议>` 把占用直接交给原执行者的新轮次。
  验收打回最多两轮。换人使用 `takeover` 和相同参数，并在确认停写后加 `--confirm-stopped`。
- `status`、`wait` 返回任务累计的 failures 与 rejections。failed 后 resume、takeover、fallback 共用五次失败重试。
  主 Agent 将新增失败重试和验收打回计入所属阶段返工预算。paused 续办、timed_out 接管或降级不消耗失败重试次数。

- reviewer、designer 与 design-review 在 done、failed、blocked、timed_out 或 paused 时快照漂移，确认停止后用 `release --discard --confirm-stopped` 作废报告并释放。
- converge 的 release、resume、takeover 与 fallback 和在途合流、squash 共用 join.lock；锁忙时保留原授权。
- 已获授权的 failed 写任务在 release、resume 前须确认子进程均停写并加 `--confirm-stopped`。
- 排队取消用 release。同轮同槽可重新 dispatch，已验收的任务仍返回原回执。已开工超时仍保留占用，确认停写后才可释放或转交。
- 失败、超时或预检不通过时，显式外派先阻塞询问。确认后用 `fallback` 加 resume 的参数和 `--confirm`。
  已开工写入仍须 `--confirm-stopped`。派发带 `--yolo` 时 reviewer 可直接 fallback，由主 Agent 补审。
  在最终报告与 code-review.md 明示 fallback 的槽位和原因。
- `status` 返回 active 任务、native 命令占用和 pins 交接记录。native 的 running 表示进程锁是否仍被持有。
- 原生命令中断后可重试原命令。若放弃续办，确认相关子进程也已停写，再用 `recover-native --key <key> --confirm-stopped` 释放占用。
- `gc` 清理终结满 7 天且未被交接引用的任务，以及超过 7 天的离线 Worker 声明和空闲锁文件。状态损坏时停止，不得重建空记录。

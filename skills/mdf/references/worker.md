# Worker

`$mdf worker <slot|role> [--delivery <slug>] [--once]` 只用于本机同一 OS 用户的互信会话。
角色是 designer、baseline、design-review、reviewer、qa、dev 或 converge。精确槽位写作 reviewer-1、qa-1 或 dev-2。

## 决策树

```text
┌──────────────────────┐
│ 1 Claim              │
└──────────┬───────────┘
           ├──── 未获授权 ────→ [停止]
           ▼ 已授权
┌──────────────────────┐
│ 2 Execute            │
└──────────┬───────────┘
           ├──── 完成 ────→ [返回]
           └──── 中断 ────→ [保留现场]
```

## 工作流（唯一执行契约）

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Claim | 脚本 | 阻塞等待本槽授权 | 本轮输入 | 2 | 无任务则结束 |
| 2 | Execute | 约束 | 按授权执行并交卷 | 交卷回执 | 单次结束，否则 1 | 停写并报告 |

## 接单

1. 确认 clone、Git 根和引导给出的 MDF_ROOT。为本会话生成一次 UUID 作为 worker_id，续办沿用。
2. 运行下列命令。仅按调用传入 delivery；有模型要求时用 `--model` 如实声明当前模型。
3. 支持完成通知的宿主在后台运行命令并结束 turn。禁止 LLM sleep 或轮询。
   无 stdout 表示未获授权。收到 JSON 只执行本次返回的任务，不读其他任务或历史材料。

```bash
python3 -B "$MDF_ROOT/scripts/mdf.py" hub claim --repo "$REPO_ROOT" \
  --worker-id "$ID" --role "$ROLE" --wait
```

## 执行

- 按 `result.shared.payload.instructions` 执行，固定 `shared.task_id`、`attempt`、`input_sha` 和 `input_digest`。
  核对 `local` 的路径、分支和 Git common dir。每个 Worker 只接触本槽上下文。
- 经 Hub 获单的执行者只从本 attempt 的 `payload.decision` 取可用返工额度与 Owner 显式授权。
  核对 `shared.yolo`。普通模式两项为非负整数，仅 true 时两项均为 `unlimited` 才免业务轮数限制。
  缺额度按 0，缺授权按常规门禁。需更多额度或模式不符先交回主 Agent。交卷报告实耗、失败签名、未用额度与未决项。

- designer 提交只读草稿与待决问题。baseline 按 confirmed_design 在 owner 提交基线，再以实际 HEAD 交卷。
- design-review 只读审 Baseline 刚提交的设计稿与底座。不改文件，不重写方案，不在槽内 grilling。
- converge 按授权执行 squash、合流与清理，传递当前 Worker 身份和 attempt。
- reviewer 严格只读。只可用免日志 Hub 命令，禁止测试、编辑、提交和写入其他日志。
- qa/dev 在目标树按 [交接步骤](hub.md#交接) 执行。每个写操作前用 heartbeat 核对授权。
  收到 pausing 时停止所有写入，待子进程停写再用 `heartbeat --paused` 确认。旧授权失效立即停止。
- 待批动作须立即停下，先完成安全独立工作。无可打断宿主通知时，用 `heartbeat --request-file` 上报，再用 `--await-decision` 有界等待。
  请求本身不冻结。收到 pausing 后确认 paused。确认丢响应时用原身份读回 paused，不恢复写权。
- `hub serve` 子进程在上报后须存活至获裁定，并按裁定执行、交卷或确认 paused。已 paused 后退出，父进程不得补报 failed。
- 用 `local.submit` 参数数组，替换 worker_id、status 和适用的 SHA。从 stdin 交 JSON 报告。
  done 表示完成本槽，blocked 报待决事项，failed 报失败原因。失败或阻塞可省略 output-sha。
- 无头 Worker 使用 `hub serve --repo <root> --role <role> --exec "<程序 参数>" [--once]`。子进程在目标树运行，从 stdin 读取 grant JSON，并用 local.submit 交卷。
  该入口仅由用户或获单独授权的脚本启动，不得由 owner 为填补 queued 槽代启。
  子进程退出尚未交卷时由 serve 上报 failed。异常后确认后台子进程全部停写再续办或释放。
- `--once` 交卷后结束。否则用同一 ID 再次阻塞接单。宿主无法隔离任务上下文时只接一单。
  仅能保证任务间隔离的宿主可在 claim 或 serve 加 `--isolated`，按 [Hub](hub.md) 规则复领互斥分片。

## 边界分页

- code-review-boundary 一次 claim 领取一个逻辑槽。按 boundary_dir 顺序读取 boundary-<i>.json，按 index_dir 读取授权索引。
- 一次只读取一页，按[边界汇总](code-review-sharding.md#step-2b-边界汇总)核对并连续编号。单页直接交回执，多页提交含有序 pages 数组的 JSON。
- 每次输入限 128 KiB。同一外部会话不能保证页间上下文重置，单页预算不代表整个会话的累计上限。

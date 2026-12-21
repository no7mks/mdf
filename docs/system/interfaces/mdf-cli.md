# MDF 确定性 CLI 参考

`skills/mdf/scripts/mdf.py` 是 MDF intent 调用的确定性 CLI，供 MDF 仓库维护者审阅与测试。
本页给出调用约定与命令总表；各命令的参数和实际效果按类分在
[只读命令](mdf-cli-inspect.md)、[仓库写入命令](mdf-cli-write.md)、[交付生命周期与发布命令](mdf-cli-lifecycle.md)、
[交付阶段与验证](mdf-cli-delivery.md)、[PR 与审查](mdf-cli-review.md) 及 [Reconcile CLI](mdf-cli-reconcile.md)。

它不是安装后交付给最终用户的 Skill 材料，也不是
`$mdf <intent>` 的用户帮助。后者是用户 intent；本文件中的 command
是 intent 在需要确定性操作时调用的内部接口。

## 调用约定

同机 [Hub](../../../skills/mdf/references/hub.md) 的 `hub` 子命令在解析参数前绕过 RunLog。
`hub dispatch` 可带 `--yolo`。resume、takeover、fallback 可传互斥的 `--yolo` 或 `--no-yolo`，省略沿用任务模式。
`hub claim` 返回的 `shared.yolo` 表示当前 attempt 的模式。
`hub claim` 空闲或等待超时无 stdout。接单时返回本槽输入和本机执行绑定。
审批暂停使用 `pause --approval-file`、`heartbeat --request-file`、`heartbeat --await-decision` 与 `resolve`。
写任务到期时相关命令仍 exit 0 且 `ok=true`，调用方检查 `result` 中的 `timed_out`。

```bash
python3 skills/mdf/scripts/mdf.py <command> [options]
```

- 输出与错误：
  - 成功时命令向 stdout 输出 JSON。`tree --markdown` 输出可直接展示的 Markdown。
  - 业务规则拒绝时 stderr 最后一行为 JSON 错误，并以非零状态退出。
  - `check`、`validate`、`fact-audit` 向 stderr 实时输出检查阶段与阶段用时。
    「检查结束」仅表示阶段执行完毕，是否通过仍以 JSON findings 为准。
  - 开始列出全局阶段清单（check entry 1 阶段、validate 1 阶段、fact-audit 4 阶段）。
    阶段内每行保留当前全局阶段与已完成阶段数，并行子检查也继承该位置；阶段数不代表耗时比例。
  - 契约检查先列检查组总数；文档扫描后报告局部计数组总数（1 组文档汇总 + 每页 1 组 evidence）。
    各页 evidence 总量在读取该页后确定；无法解析的页面明确报告该组跳过。
  - 局部计数组共享稳定编号；validate 预登记契约检查与文档汇总，fact-audit 另预登记文档结构检查。
    扫描后为逐页 evidence 追加编号，显示组数变化与完整清单；扫描前标为后续分组待扫描。
  - 每条局部计数显示组编号及全局组数汇总：完成、运行、待开始、中断、跳过，并列出运行组编号。
    各状态数量之和等于总组数；运行与待开始之和表示尚未结束的组数，全局阶段不计入局部组数。
  - 事实与 evidence 检查显示已检查数量、总数及当前路径；generated 显示当前检查项。
  - 配置检查后独立检查组并行，事实文档按页并行；fact-audit 的四类文档结构检查也并行。
    每个线程池最多 4 个 worker；进度按实际完成顺序显示，JSON findings 仍按原检查及路径顺序汇总。
  - 长验证（`verify`、`release-closeout`）期间 stderr 可含进度行与子进程原文。
  - 解析失败时取 stderr 最后一行 JSON；失败细节也可读落盘证据中的
    `stdout_tail` / `stderr_tail`。
- 调用日志（hub 除外）：
  - 每次调用在主仓库 `.mdf/logs/<时间戳>-<命令>/` 写日志；参数错误也记录。
  内容为 `stdout.log`、`stderr.log` 与 `meta.json`（argv、cwd、退出码、用时、`tool_revision`、`mdf_root`）。
  - 尚无 `.mdf/` 或主仓库日志目录不可写时回退到 `MDF_LOG_DIR`，未设时为 `~/.mdf/logs/`。
  - 所有候选日志目录均不可写时以 `log_dir_unwritable` 失败（`log` 为 `null`）。
  - 失败 JSON 带 `log` 路径；内部异常先把 traceback 写入 stderr。
  - 每次调用清理 `.mdf/logs/` 与当前仓库 `.mdf/reports/` 中 7 天前的条目。
- suite 预算：
  - suite 命令受预算限时（默认 quick 30、smoke 500 秒，可由 `verification.budgets` 覆盖）。
  - lint、build 与未设预算的 release 不限时。
  - 超出预算按 process group 终止并失败，错误 details 含已捕获的
    `stdout_tail` / `stderr_tail`。
- `--repo` 接受目标仓库路径。
  - 命令会按自身需要检查 Git 根、MDF manifest 或 clean worktree；以下除外：
    `info`、`run`、`make-id --type bug`、`make-jot-id`、`branch --name`、
    `semver-check` 和 `prepare-git`。
  - `run` 只要求 `--repo` 是目录；不要求 Git 根、manifest 或 clean worktree。
  - `prepare-git` 接受普通目录；已是其他仓库内部路径时失败，不嵌套 `git init`。
  - `make-id --type proposal` 需要 Git 根且当前分支符合模型：gitflow 为 `planning`，github-flow 为配置的 trunk。
  - `detach`、`contract-switch`、`integrate`、`to` 与 `sync` 要求 Git 根。
    `contract-switch` 另要求 clean worktree，且当前分支为 workflow trunk。
    `sync` 另要求占用三大 trunk 的 worktree（及必要时主 worktree）干净。
- 提交：
  - 对象写入类 CLI 本身不创建提交。
  - 外层写入型 intent 允许并鼓励主动本地提交，包括如实标注状态的阶段成果；
    不夹带无关改动，不替代用户确认或验收。
  - 以下命令按各自协议做提交、集成或远端操作：
    - start、delivery roster-join、finish-gitflow、planning、pm。
    - detach、`contract-switch`、`sync` 与 `merge-no-ff`。
- `--dry-run` 只在 `archive`、`prp-split`、`release-closeout` 和
  `detach` 中有效。项目本体 `mdf upgrade --dry-run` 见 [项目入口](mdf-launcher.md)。

## 命令表

按命令名查找职责与对应的参数说明。

| 命令 | 类别 | 页面 |
| --- | --- | --- |
| `fast-lane` | 分级、单模块验证与合入 | [交付命令](mdf-cli-delivery.md) |
| `release-commits` | 固定区间的 commit 清单 | [交付生命周期](mdf-cli-lifecycle.md#commit-来源的发版说明) |
| `info` | 版本信息 | [只读命令](mdf-cli-inspect.md) |
| `run` | 代跑任意命令并落盘 | [只读命令](mdf-cli-inspect.md) |
| `project-rules` | 项目阶段 rule 原文加载 | [只读命令](mdf-cli-inspect.md) |
| `audit-push` | trunk push 事后审计 | [PR mode 与 CI reviewer](mdf-cli-review.md) |
| `review-context` | 固定 Git 审查上下文 | [PR mode 与 CI reviewer](mdf-cli-review.md) |
| `review-report-check` | 外部复核报告校验 | [PR mode 与 CI reviewer](mdf-cli-review.md) |
| `review-recovery` | 本地审查预算与独立补审 | [审查 CLI](mdf-cli-review.md) |
| `review-packet` | 两阶段隔离审查载荷 | [审查 CLI](mdf-cli-review.md) |
| `review-prepare` | 审查左端点、未审增量与体积 | [PR mode 与 CI reviewer](mdf-cli-review.md) |
| `review-record` | 记录完整审查通过的 clean commit | [PR mode 与 CI reviewer](mdf-cli-review.md) |
| `incremental-integration-plan` | 基线之后 review/verify/fact 三路动作 | [交付阶段与验证](mdf-cli-delivery.md) |
| `check` | 仓库状态 | [只读命令](mdf-cli-inspect.md) |
| `prepare-git` | 非 Git 目录初始化为 master | [仓库写入命令](mdf-cli-write.md) |
| `merge-no-ff` | 在当前分支 no-ff 合并指定提交 | [仓库写入命令](mdf-cli-write.md) |
| `init` | 初始化写入 | [仓库写入命令](mdf-cli-write.md) |
| `validate` | 确定性校验 | [只读命令](mdf-cli-inspect.md) |
| `evidence-lock` | 记录复核、清理失效条目与解决冲突 | [仓库写入命令](mdf-cli-write.md) |
| `fact-audit-report-check` | 独立事实 report 校验 | [只读命令](mdf-cli-inspect.md) |
| `fact-audit` | 确定性审计与独立 commit context | [只读命令](mdf-cli-inspect.md) |
| `make-id` | 对象 ID | [只读命令](mdf-cli-inspect.md) |
| `make-jot-id` | Jot ID | [只读命令](mdf-cli-inspect.md) |
| `branch` | 分支解析 | [只读命令](mdf-cli-inspect.md) |
| `semver-check` | 版本校验 | [只读命令](mdf-cli-inspect.md) |
| `archive` | 对象归档 | [仓库写入命令](mdf-cli-write.md) |
| `release-closeout` | 版本收口 | [交付生命周期](mdf-cli-lifecycle.md#release-closeout) |
| `start` | 创建分支 | [交付生命周期](mdf-cli-lifecycle.md#start) |
| `list` | 对象清单 | [只读命令](mdf-cli-inspect.md) |
| `tree` | draft/ready 混态依赖视图 | [交付阶段与验证](mdf-cli-delivery.md) |
| `prp-split` | 未开工 PRP 拆分 | [交付阶段与验证](mdf-cli-delivery.md) |
| `prp-review` | 校验 PRP 确认稿并更新状态 | [仓库写入命令](mdf-cli-write.md) |
| `delivery` | 交付辅助（配置快照/并行；非进度关口） | [交付阶段与验证](mdf-cli-delivery.md) |
| `worktree-check` | 分派路径、角色与交接核验 | [交付阶段与验证](mdf-cli-delivery.md) |
| `bug close` | 验收后的 Bug 关闭写入 | [仓库写入命令](mdf-cli-write.md) |
| `verify` | module 级验证（smart / branch / named） | [交付阶段与验证](mdf-cli-delivery.md) |
| `planning` | gitflow 规划工作区 | [仓库写入命令](mdf-cli-write.md#planning) |
| `pm` | github-flow 项目记录 | [仓库写入命令](mdf-cli-write.md#pm) |
| `to` | 解析别名并确保目标 worktree | [仓库写入命令](mdf-cli-write.md) |
| `dev-pr` | 保全 develop 到 adhoc 并 reset 对齐远端 | [PR 与审查](mdf-cli-review.md) |
| `trunk-pr` | github-flow 下保全 trunk 本地提交并对齐远端 | [PR 与审查](mdf-cli-review.md) |
| `pr-watch` | 等待 PR/MR、review 与关联 CI，fetch 目标 ref 核验合并 | [PR 与审查](mdf-cli-review.md) |
| `incremental-integration` | merge/pr 内部合回 target 与增量验收 | [交付生命周期](mdf-cli-lifecycle.md#incremental-integration) |
| `workflow` | 空闲态切换分支模型/trunk、渲染 CI 分支 | [仓库写入命令](mdf-cli-write.md) |
| `sync` | 三大 trunk 预览确认后同步 | [仓库写入命令](mdf-cli-write.md) |
| `catch-up` | 同步远端同名分支并增量验收 | [同名分支同步](#远端同名分支同步) |
| `reconcile` | 无账本发布接管与历史补账 | [Reconcile CLI](mdf-cli-reconcile.md) |
| `consolidate` | 收敛交付文档、对象和版本材料 | [交付生命周期](mdf-cli-lifecycle.md#consolidate) |
| `merge` | local target 集成、增量验收与实际合入 | [交付生命周期](mdf-cli-lifecycle.md#merge-与-finish-gitflow) |
| `sync-changelog` | 准备或核验 support patch 的记录同步 PR | [交付生命周期](mdf-cli-lifecycle.md#sync-changelog) |
| `publish` | 发布带本版说明的 annotated tag | [交付生命周期](mdf-cli-lifecycle.md#publish) |
| `finish-gitflow` | 核验、回合与分支清理 | [交付生命周期](mdf-cli-lifecycle.md#merge-与-finish-gitflow) |
| `pre-gitflow-finish` | fact 前执行 hook 或检查其改动 | [交付生命周期](mdf-cli-lifecycle.md#pre-gitflow-finish) |
| `detach` | 移除仓内 Skill 副本 | [仓库写入命令](mdf-cli-write.md) |
| `contract-switch` | 只改 schema_version 一行 | [仓库写入命令](mdf-cli-write.md) |
| `integrate` | 联调 inbox 与可选 HTTP | [交付阶段与验证](mdf-cli-delivery.md) |
| `hub` | 本机 Worker 派发、交卷、占用查询与恢复 | [Hub](../../../skills/mdf/references/hub.md) |

## 与 intent 的关系

deliver 是外层 Agent 协调 intent，复用现有 start、delivery 与 close-out 流程，不新增 deliver CLI。

- deliver 负责从尚未 start 起持续委托、并行 subagent 的 worktree 身份核验与结果交接。
- design 的 Baseline、只读 design-review 与 converge 的 subagent 由各 intent 启动，CLI 不介入。
- 位置参数 target 与 `--until`（别名 `--stop-at`）、`--yolo` 由 intent 解释，不是 CLI 参数。
  默认走完交付的最后一个阶段。非 yolo 在 pr、close-out 前分别取得用户确认。其他 decision 按 deliver 的 confidence 契约裁定。

CLI 不负责询问用户、判定文档语义或决定交付范围。它由 intent 在完成这些判断后调用：

| intent | 使用的 CLI | 参考 |
| --- | --- | --- |
| `init`、`bootstrap`、`migrate` | `check` 与 `init` | — |
| `tree` | 只读 `tree` CLI，展示 draft/ready 混态依赖视图 | [交付阶段与验证](mdf-cli-delivery.md) |
| `intake`、`prp create`、`prp review` 与 `prp split` | `check`、`planning` 或 `pm`、`list` 与 `make-id` | — |
| `prp review` | 用 `prp-review` 校验确认稿并更新 Markdown 的状态 | — |
| `bug create` | `check`、`list` 与 `make-id` | [交付阶段与验证](mdf-cli-delivery.md) |
| `jot` | `make-jot-id`；`jot promote` 另用 `list` 查重 | [交付阶段与验证](mdf-cli-delivery.md) |
| `archive` | `list` 与 `archive` | [仓库写入命令](mdf-cli-write.md) |
| `start` | `list` 与 `start` | [交付生命周期](mdf-cli-lifecycle.md#start) |
| `adhoc` | `start --kind adhoc --name`、`verify smart` 与 `finish-gitflow` | [交付生命周期](mdf-cli-lifecycle.md#merge-与-finish-gitflow) |
| `upgrade` | 项目本体 `mdf upgrade`，不经过 `mdf.py` | [项目入口](mdf-launcher.md) |
| `to` | `to --target`：规划 ensure、develop 复用、deploy 按 workflow 创建或复用、已有分支可建树 | [仓库写入命令](mdf-cli-write.md) |
| `dev-pr` | 保全 develop 到 adhoc 并 reset 对齐远端 | [PR 与审查](mdf-cli-review.md) |
| `trunk-pr` | `trunk-pr`：github-flow 下保全 trunk 本地提交并对齐远端 | [PR 与审查](mdf-cli-review.md) |
| `sync` | `sync`：三大 trunk 预览确认后同步；多余分支只报告 | [仓库写入命令](mdf-cli-write.md) |
| `pr` | `pr` 提交和核验合并，`pr-watch` 等待平台状态；通过后交给 close-out | [PR mode](mdf-cli-review.md) |
| `close-out` | 调用 `finish-gitflow` 核验并清理已完成的交付 | [交付生命周期](mdf-cli-lifecycle.md#merge-与-finish-gitflow) |

- `next` intent 在 feature 交付分支上续办该 feature，否则优先续办在途流程，无在途时内部委托 tree。
- `$mdf next?` 直接进入 tree，不走 next。

`fact-audit`、`validate`、`semver-check` 与 `info` 提供可重复的状态、契约与版本判断。
它们是 intent 和测试的确定性基础，不是面向最终用户的直接产品入口。

## 独立发布

`mdf.py publish --repo <repo>` 在 github-flow release 的基线完成后创建并推送 final tag，
该路径发布后进入 merge/pr。Gitflow 在实际 merge 后 publish，再进入 close-out。
github-flow support hotfix 在 merge 后用 `publish --source <原分支> --version <version>` 发布实际合入 commit。执行契约见
[publish](../../../skills/mdf/references/publish.md)。

## 远端同名分支同步

`mdf.py catch-up --repo <repo>` 同步 github-flow release 的远端同名分支并返回增量 plan。
补检后使用 `--complete --reviewed-head <sha> --summary <结论>` 完成阶段，随后 publish 核对该同步点并原子推送。
执行契约见 [catch-up](../../../skills/mdf/references/catch-up.md)。

# MDF CLI：交付阶段与验证

调用约定与命令总表见 [MDF 确定性 CLI 参考](mdf-cli.md)。

## Feature 阶段 CLI

本节列出 feature 与 release 交付阶段使用的 CLI。

- feature start 要求 `--proposal <ID> --objectives-file <文件>`，不接受 `--name`；
  slug 取自 PRP 文件名。
  - 确认的目标文本先从文件读取，新分支记录固定起点与 slug，写入材料并提交，不 push。
  - 缺 PRP、依赖阻塞或已开工时拒绝。
- release start 要求 `--version <semver> --objectives-file <文件>`。
  - 确认的发布目标写入 `changes/unreleased/<semver>/`，不 push。
- GitHub Flow 的 bugfix/hotfix 可通过可重复的 `--pick-commit <完整 SHA>` 冻结已有修复。
  - 两种方向均可省略 `--bug`；bugfix 须指定 `--pick-from support/<major.minor>`，无 Bug 时分支为 `bugfix/pick-<首个完整 SHA>`。
  - 有 origin 时核对其实际来源分支 tip，否则使用同名本地分支。
  - start 核对 commit 在来源分支可达，写入 `delivery.json.pick`，生成从 pick 开始的待办清单。
- adhoc start 使用 `--kind adhoc --name <名称>`，CLI 规范化 slug 并直接生成七项 objectives。
  - 不接受 PRP、Bug、版本、`--manual` 或 `--objectives-file`；固定 roster `0,0,1`、`needs_design: false`。
  - 创建 `adhoc/<slug>` 与同级独立 worktree；merge no-ff 合入目标，close-out 核对并清理。
  - Change 的 `change_kind` 可用 adhoc 或 fix；fix 表示小范围修正，仍要求 `proposals: []`。

### `delivery`

`delivery <action> --repo <仓库>`：

| action | 输入与效果 |
| --- | --- |
| status | 只读列出交付身份、roster、材料位置、可选阶段快照与 owner/qa/dev worktree 路径 |
| check | `--stage` 指定阶段或 finish/close-out；**非进度关口**（见下） |
| record | `--stage` 与非空 `--summary`，写入配置/指纹快照；**禁止**当作进度通行证 |
| roster-join | 按 roster strategy 合流 qa/dev；best-of-n 且 n≥2 须 winner；partition 全合后清理角色 |
| roster | 更新 strategy / 按 intent 的 models；design 完成后不能改 qa/dev strategy |
| resolve-version | hotfix owner 固定发布版本；可传 `--version <semver>`，返回 version 与 tag |
| route | 只读；按 `objectives.md` 首个未勾步骤返回 state、next、pending 与 `auto_completable`；`--yolo` 免 pr/close-out 入口确认 |
| complete-stage | `--stage verify`；证据充分时自勾并只提交本阶段文件，见下 |

- `objectives.md` 记录 checklist 进度。PR mode 的 pr 与 close-out 按实际状态续办；主链不使用 `record/check` 选型。
  - 完整文件只读唯一的 `## 步骤` 区，止于下一个 H1 或 H2。顶格 `-` 或 `*` 后接 `[ ]`、`[x]` 或 `[X]`。
    名称区分大小写，允许一段完整全角括号尾注。保留原说明，只改勾符。
  - route 遇到空区、重复步骤或缺少适用的 design 时停止。CI 和合流人工基线分别读取固定提交中的清单。
- 仅在 qa/dev strategy 改值且需要 design 时，roster 检查 owner 当前清单。勾选锁定，退勾解锁，同值、review 和 model 调整不受此锁限制。
  - 只有工作区与 HEAD 均无本次账本时，才可仅更新冻结的分支配置。账本丢失、损坏或归属不明时停止。
- design record 需要 `--policy-file <JSON>`，必须同时给出 `protected_paths` 与 named suite 列表 `suites`。
  - 例如 `{"protected_paths":["tests/"],"suites":["billing"]}`。
  - suite 名不得为 lint/build/quick/smoke/release/coverage/full。
  - 写入的是 **配置快照**，不是进度 gate。
- converge / roster-join 的测试规则变更需要 `--test-approval <用户确认记录>`。
  - 该文本是授权证据，不是自动授权。
- 阶段值为 design、write-tests、implement、converge（无 code-review / fact-update 阶段文件）。
- `check --stage finish`：仅核对交付材料存在（objectives/delivery.json；needs_design 时另须
  design.md）；**不**读 converge 或其他 `gates/*.json`。
- close-out 查 report 交没交（有文件且声称通过）；不做 commit 对齐审判。
- `resolve-version` 要求 clean；写入后提交 `delivery.json`，再关闭 Bug 和生成版本材料。
  - 自动定版、无 tag 阻断与重试规则见 [Hotfix 版本](../../../skills/mdf/references/hotfix-version.md)。

### `tree`

`tree` CLI 不识别或推进 workflow；在途判断与原流程委托由 next intent 完成。

- `tree --repo <目标目录> [--depth N] [--markdown]` 从目标目录定位 Git 根并执行只读查询。
  - `--depth` 默认 3，必须为正整数。非法依赖以非零状态退出。
  - `--markdown` 把 `diagram` 放入 `text` 围栏，再附上 `table`。省略时返回下表的 JSON 字段。

| 输出 | 内容 |
| --- | --- |
| `trees` | draft 与 ready 的混态森林，规则见下 |
| `index` | `{groups, ungrouped}`，规则见下 |
| `diagram` | unicode 混态树 |
| `table` | Markdown 索引表，无归属行在前，末行报 hidden |

- `trees` 的子节点只挂在未满足的 active PRP 下。
  - milestone 依赖留在 `blocked_by`，不展开为成员边。
- 根按 milestone 组排序：
  - 无 milestone 依赖的无归属根在前。
  - 被依赖的组在上，组内按 PRP ID。
- `index` 每项含 `status`、`depends_on` 与 `blocked_by`。
  - 有 milestone 的按值分组，无归属放入 `ungrouped`。

### `prp-split`

`prp-split --repo <仓库> --spec-file <JSON> [--dry-run]` 要求当前分支为 gitflow 的 `planning` 或 github-flow 的 trunk，
在完整预检后一次写入拆分结果。

- 输入包含 source、children、downstream、rationale。
  - children 每项含 filename、id、depends_on、body。
  - downstream 是全部原下游 ID 到所需子 ID 列表的映射。
- 预览输出候选文件全文，失败不留下部分拆分。
- 子 PRP 继承原 PRP 的可选 `milestone`；原 PRP 未声明时省略该字段，不写 `null`。

## 分派与验证脚本

本节列出分派、验证、报告与恢复相关的 CLI。

### 批量 ID 与 worktree 核验

交付准备时可批量计算 Proposal ID，并在分派前核验角色 worktree。

- `make-id --type proposal --repo <仓库> --slug <子一> --slug <子二>` 支持重复 slug 参数，
  一次只读计算连续编号。
  - 多项返回 `items`，单项返回 `id` 与 `filename`。
  - 不预占编号；拆分使用该批候选构造 spec，后续身份冲突由预检拒绝，不提前写占位对象。
- `worktree-check` 只读核验 Git 根、分支绑定、common dir。
  - 调用：`worktree-check --repo <角色路径> --owner <owner路径> --role <owner|qa|dev> [--index N]`。
  - `--design-commit <hash>` 另核验共同设计。
  - `--handoff` 要求 clean 与有效阶段指纹。
  - main Agent 替审查者用 `--expected-head <hash>` 固定只读对象。

- `route` 的 state：`awaiting_design_approval`（下一步为 design，非 yolo）、`awaiting_manual_work`（人工工作）、
  `awaiting_decision_confirmation`（非 yolo 的 pr/close-out）、`ready`、`complete`；`--yolo` 下 design 为 `ready`，人工工作不豁免。
  - 清单勾完后，PR mode 返回 `next: pr`，由 Agent 根据平台和收口结果决定是否需要继续。
  - local 核对目标 Git 历史。
- `complete-stage` 仅支持纯证据可判定的阶段，其余返回 `invalid_stage`：
  - `verify`：`all_passed` 为真，`branch` 等于交付分支，`scope` 与步骤一致。
    - `verify branch` 与人工 feature 的 `verify smoke` 都用 branch scope。adhoc 的 `verify smart` 用 smart scope。
    - `branch` 还须覆盖必选 suite；`smart` 的 `results` 须非空且逐项通过。
    - 缺失或不符为 `stage_evidence_missing`。`verification-report.md` 存在时随报告一并提交。
  - catch-up 与 incremental-integration 使用各自 --complete 入口，并核对 reviewed-head 与验收摘要。
  - 须在 owner worktree 执行。存在 MERGE_HEAD 时返回 `unfinished_merge`。
  - verify 的前置步骤未全部勾选时为 `stage_prerequisite`（details.pending）。
  - lint、code-review、fact 需要外部执行或 LLM 判断，不属于纯证据阶段，返回 `invalid_stage`。
  - 执行前 index 含本阶段文件之外的暂存改动，立即返回 `unrelated_staged_changes`（details.paths），不改工作区与 index。
  - 仅暂存并提交本阶段白名单（objectives，verify 另含报告）；暂存集超出白名单时撤回并报错。
  - 已勾选且证据一致返回 `already_completed: true`，不产生空提交。

### `incremental-integration-plan`

`incremental-integration-plan --repo <仓库> [--base <integration_base>]`：只读，返回 base、head、merges、own_commits、incoming_commits 与三路动作。

- 显式 --base 优先，缺省取当前 incremental-integration 记录。
- 无记录时依次取 objectives 的 incremental-integration 基线、PR 返工左端点、首次勾 fact 的提交。
- 无法确定时返回 missing_integration_base。
- merges 逐个给出 kind（`upstream` 为第二父可达目标分支，其余 `internal`）与 `--remerge-diff` 冲突解决路径；无法取得（含 octopus）记为未知。
- merges 无法取得冲突解决改动时（含 octopus），`resolution_paths` 退化为 `M^1..M` 的整段改动，三路均按保守处理。
- `review`：`skip` 须无冲突解决净改动、无基线后代码改动（含无 module 的根脚本、CI 与 lockfile）、无上游交互、无 module 接口层交互且规则/契约未变；否则 `focused`。
  - module 接口层交互：本分支与上游改动所属 module 同名，或一方沿 `depends_on` 传递依赖另一方（reason `module_interaction`）。
  - `review.interaction` 给出 `files`、`modules` 与本分支落在这些 module 内的 `branch_paths`。
- `verify` 给出 action、modules、paths、depends_on_declared 和 reasons。
- `fact` 给出 action、implementation、facts、rules_changed 与 conflicting_facts，按条件返回 path_inputs 或 audit_argv。
- 预览不可派工。正式计划的分派、参数和证据对账见[增量验收](../../../skills/mdf/references/incremental-integration.md#增量验收)。

### `verify`

`verify [arg] --repo <仓库>`：arg 为 smart/branch/named 时按 scope 解析，
其他值按 named suite 名解析。也可显式使用 `--scope smart|branch|named`。
位置参数不与 `--scope` 同用；仅 `named` 可带 `--suites`。

**branch**

- 始终跑 lint、build、quick。
- 再加 smoke（feature/bugfix/hotfix）或 release（仅 release）。
- 证据 `suites` 为 `quick` 加后者。
- 须在 Gitflow 交付分支。dirty 时实跑且不更新 clear commit。
- bugfix 须有 `changes/unreleased/<slug>/suites.json` 关联 named suite。
  - 缺失返回 `missing_delivery_suite`；Core 不执行 named suite。
- 证据文件损坏返回 `invalid_delivery`。
- 运行期间 stderr 输出：
  - `[i/N] start <id>`、子进程原文。
  - 可选 30 秒心跳 `[i/N] running <id> (Ns)`。
  - 以及 `[i/N] done exit=<code> (Ns)`。
- suite 超出预算即终止 process group 并失败，details 含 partial tail。
  - 预算默认 quick 30、smoke 500，可由 `verification.budgets` 覆盖。
  - lint、build 与未设预算的 release 不限时。
- 结果写入 `changes/unreleased/<slug>/verification-report.json`，含 `suites`，不含 commit。
  - feature/bugfix 与 slug hotfix 的 `<slug>` 为交付 slug；release 与 SemVer hotfix 为分支版本。
- 同入口多命令：默认串行；`modules.yaml` 中 quick/smoke/release 可设
  `parallel: true`（命令数 >5 返回 `too_many_parallel_commands`）。

**smart**

- 不要求交付分支或交付材料；detached HEAD 返回 `detached_head`。
- `result.branch` 保留原名，`result.kind` 按[工作区分支规则](mdf-cli-inspect.md#branch)分类。
  - 常驻分支（含自定义 trunk）为 `permanent`，即使工作区 manifest 尚未提交。
  - 未启用的保留名、qa/dev 角色分支及 backmerge 为 `unsupported`。
  - 结果不含 `supported`、`slug`、`version`。
- 常驻分支不创建或覆盖本分支的 `changes/unreleased/<trunk>/verification-report.json`。
  `--report-file` 指向该文件或分支名规范化后的同名报告时返回 `invalid_arguments`。
- 须至少一个 `--module` 或可由 `--paths` 推断的 module。
- 跑涉及 module 的 lint、build、quick；可选 `--test` 追加点名命令。
- 不写 `verification-report.json`；stdout 返回结果 JSON。
- adhoc 例外：smart 成败均保存 `verification-report.json`，scope 仍为 smart。
  - 只跑涉及 module 的 lint/build/quick 与选题，不要求 smoke 或 branch scope。
  - 包括无账本分支；使用 adhoc-status 的材料目录，允许独立 slug，不创建 delivery/objectives。
- smoke 与 release 各自从 `clear-commits.json` 读取通过节点。clean 且相关内容相同时，
  命中项返回 `clear_commit`，不再执行该 suite。dirty 或 `--force` 时执行。
  clean 下强制重跑同内容时，旧记录失效，实跑通过后重新记录。
  - 文档仅在不命中任何 module 的 sourceset、tests、extra_inputs、固定输入、规则或 lockfile 时复用。
    module 或该 suite 声明 external_state 时不复用；未知实现路径变化仍实跑。
  - branch 的 lint、build、quick 分别实跑，不借用慢 suite 的通过记录；fact 与 consolidate 独立检查。
  - 入口声明与产物规则见 [modules](../../../skills/mdf/references/modules.md)。
- `--report-file <路径>`：smart 成败结果仅写入指定文件，替代上述默认写入位置；用于 incremental-integration 保留基线报告。
  - 相对路径以 repo 为根；必须留在仓库内且不含符号链接，执行验证前检查路径。
  - branch/named 使用该参数返回 `invalid_verify_scope`。

**named**

- 需要 `--suites <名>[,<名>…]`（五个必选入口或 `module.named` 中的真 named）。
- 不要求交付分支；不写 `verification-report.json`。
- 固定入口：命令来自 `.mdf/modules.yaml`（override 或按 module 展开）。
- 真 named：命令来自 `docs/system/testing/<name>.md` frontmatter 的
  `commands`（或简写 `command`）；可选 `parallel: true`（>5 报错）。
- suite 之间按 `--suites` 顺序串行；suite 内可并行。
- 真 named 有归属的 playbook 时可省略命令；命令与 playbook 都没有时返回 `invalid_named_suite`。

**smoke / release 的 coverage**

- branch 与 named 按 [Module 配置](../../../skills/mdf/references/modules.md) 校验对应 suite。quick 不启用。
- `MDF_COVERAGE=1` 时同一命令还须写 `$MDF_REPORT_DIR/coverage.json`。Core 另写 `coverage-summary.json`，
  在结果中并列保留 JUnit `report`、`coverage_targets` 和 `coverage`。不达标返回 `coverage_failed`。
- 未配置或调试跳过时传 `MDF_COVERAGE=0`。仅独立 `verify smoke` 或 `verify release` 接受 `--no-coverage`，
  不读写 clear commit，不与 `--record` 同用。缓存命中时从 Git common dir 的快照回填实测结果。

**playbook pending 与 `--record`**

- release 与真 named 可含 `tests/playbooks/` 下的 playbook。
  - 归属与格式见 [Playbook](../../../skills/mdf/references/testing-contract.md#playbook)；格式错误返回 `invalid_playbook`，`validate` 记 `playbooks.invalid`。
- 全部命令通过且所需 suite 有 playbook 时，输出 `operation: verify-pending`，`all_passed: false`。
  - 为每个此类 suite 新建 `.mdf/reports/<时间戳>-<suite>-playbooks/`，写 `pending.json`：
    scope、suite、branch、HEAD、playbook 步骤清单与命令结果；named 另保存 tracked 状态摘要。
  - 结果 `pending` 含 `report_dir` 与 playbook 路径；branch 同时写入未通过的 `verification-report.json`。
  - 命令失败时照常返回 `verify_command_failed`，不生成 pending。
- `--record <report_dir>` 仅用于 branch 与 named（named 只接受单个 suite），smart 返回 `invalid_verify_scope`。
- 以下情况返回 `invalid_playbook_report`：
  - 目录不在 `.mdf/reports/` 下、为符号链接或缺 `pending.json`。
  - scope、suite 或分支与 pending 不一致。
  - HEAD 已变化，或 named 的 tracked 状态与创建 pending 时不同。
  - testcase 与 playbook 步骤不能一一对应。
- branch 收录时，worktree 除本交付的 `verification-report.json` 外须干净。
- 通过后按「测试报告」解析并写 `summary.json`。
  - 每个 playbook 记为 `id` 与 `command` 都是 `playbook:<路径>` 的结果，接在命令结果之后。
  - branch 重写 `verification-report.json`。
- branch 的期望结果序列为 lint、build、quick、release 命令，再接 release 的 playbook（按路径排序）。
- 独立脚本：`python3 skills/mdf/scripts/playbook_junit.py --report-dir <目录> --playbook <仓库相对路径> --results <观察JSON>`。
  - 三个参数均必填；读取目录内 `pending.json`，按完整 playbook 路径的 SHA-256 命名 XML，stdout 输出 `{"report": "路径"}`。
  - 退出码 `0` 表示报告生成成功（可含测试 failure）；参数、输入或文件读写错误为 `2`，stderr 说明原因。
  - 观察 JSON 格式与执行规则见 [Playbook 执行](../../../skills/mdf/references/verify-playbooks.md)。

### 测试报告

`verify` 与 `release-closeout` 执行 quick、smoke、release 与 named 时：

1. 为每次运行新建 `.mdf/reports/<时间戳>-<suite>/`，以 `MDF_REPORT_DIR` 传给命令。
2. 命令结束后解析其中的 JUnit XML，写入 `summary.json`。
3. 把路径与 test case 级汇总记入结果的 `report`。

- lint 与 build 也各建运行目录。
- 每个运行目录保存完整的 `stdout.log`、`stderr.log`，路径记入结果的 `log`。
- `.mdf/reports/` 由仓库根 `.gitignore` 忽略，保留 7 天。

以下情况即使退出码为 0 也判失败：

| 情况 | 返回 |
| --- | --- |
| 缺报告 | `missing_test_report` |
| 无法解析 | `invalid_test_report` |
| 不含 test | `empty_test_report` |
| 含 failure、error 或 skipped | `test_report_failed` |

### 集成与发布恢复

恢复交付时用已保存的角色提交与 Git 发布状态核验进度。

- `delivery roster-join` 在清理前提交 `gates/roster-join.json`，固定各角色最终提交、
  winner 列表及设计指纹。
  - 重复调用核验同一合流后只完成剩余清理。
  - 角色引用改变或无法证明已合流时停止。
- release/hotfix 的 `finish-gitflow` 按 Git merge、annotated tag 与远端 ref 核验发布结果。
  github-flow release 须先执行 publish；finish-gitflow 只核验现有 final tag 并完成主线集成收尾。
  - 源 worktree 已移除时，可从主 worktree 使用 `--source <原分支>`。涉及同名 PR 时显式传 `--pull <id>`。

### `integrate`

使用 integrate 建立联调通道并在两端收发消息。

```bash
python3 skills/mdf/scripts/mdf.py integrate init --repo /path/to/repository
python3 skills/mdf/scripts/mdf.py integrate peer --repo /path/to/repository \
  --name backend --target /absolute/peer
python3 skills/mdf/scripts/mdf.py integrate send --repo /path/to/repository \
  --to backend --body "看到超时"
python3 skills/mdf/scripts/mdf.py integrate poll --repo /path/to/repository
python3 skills/mdf/scripts/mdf.py integrate listen --repo /path/to/repository
python3 skills/mdf/scripts/mdf.py integrate status --repo /path/to/repository
```

要求 Git 根，不要求 manifest 或 clean worktree，不创建提交。
这些子命令只用于跨 worktree 消息模式；同 worktree 与 collab-mode 不调用它们。

- Agent 使用其支持的后台 Shell 启动 poll 与 listen，保留会话句柄并读取同一后台 Shell 的输出。

| 子命令 | 行为 |
| --- | --- |
| `init` | 创建 `.integration/inbox/` 与 session token，并在 `.gitignore` 写入 `.integration/` |
| `peer` | `--target` 接受绝对路径、`http://host:port`，或本仓 worktree 的分支名 |
| `send` | 省略 `--kind` 时种类为 `send`；本机 path 对端把消息原子写入对方 inbox |
| `listen` | 默认绑 `127.0.0.1:8765`，只接受 POST，把请求落成 inbox 文件后返回已写入 |
| `poll` | 有界等待本侧 inbox；stdout 打可读行，见下 |

- `listen` 鉴权：`ping` 不校验 token，其余种类的 `auth` 必须等于本侧 token。
  - listen 保持服务，收到 `end` 不退出。
- `poll` / `send` 的 stdout：时间、谁发给谁、kind，正文单独成行。
  - 空 inbox 与正常 heartbeat 静默。连续三个周期缺少对端 heartbeat 时提示通道失联。
  - 用 `integrate received --repo <本侧> --id <消息ID>` 确认处理结果，中断恢复时重放未确认业务消息。
  - send 打印「发出」。
  - 一个进程只 poll 本侧 `--repo` 的 inbox；不得同时 poll 对端。
  - `--timeout` 指定新预算的秒数，默认 3600。恢复时沿用原截止时间，总超时后由用户授权 `--renew`。
  - `--wait` 指定 heartbeat 周期（秒），省略为 60。显式传值必须是有限正数；`--wait 0` 返回 `invalid_arguments`。
- 开始独立联调时用 `integrate init --new-round` 清除上一轮等待记录；活跃 poll 持锁时返回 `watch_busy`。
  普通 `init` 可用于续办。两种入口都保留 token、inbox 和消息确认记录。
- `courtesy` / `ack` / `heartbeat` 可空正文；`ack` 必须带 `--reply-to`。
- 业务消息确认互等时，Agent 提示主导方，见[互等处理](../../../skills/mdf/references/integration-heartbeat.md)。
- `bug-request` 需要 `--observed`、`--expected`、`--repro`、`--impact`。
- 监听不创建 Bug，也不解释 `send` 正文。

## 单模块快车道

`fast-lane classify --repo <repo> --policy-ref <目标> --head <候选> [--source <分支>]` 输出 tier 与实际依据。
`start --slug <slug>` 建 worktree，`check` 运行相关 module 的检查，`finish [--message <提交说明>]` 验收并合入或提交 PR。
`promote --work <描述>` 在原分支建立 adhoc 材料。各操作均接受 `--repo`。见[快车道](../../../skills/mdf/references/fast-lane.md)。

## 提交后核对材料

- `delivery resolve-version` 自动准备 slug 定版证明。交付 Bug 关闭使用[关闭原件](../../../skills/mdf/references/bug-close.md#主链交付的原件)。
- `delivery seal-materials --repo <owner>` 在 clean 提交后核对实际 Git 变化，只发布尚未关联的准备件。
  `--prepare-closed <id>` 仅用于同版本已关闭对象的记录追加，附 --delivery-record、--reproduction 和 --review。
- 合回前补封只用原始成功结果。consolidate 按本次 strict 与提交树另行发布证明。两类记录不可互相补签。

# Help

`$mdf help` 展示完整目录；`$mdf help <intent>` 展示该条用法要点。
裸 `$mdf` 与未知调用按本流程执行。不读取其他 intent、不检查仓库、不写入。

## 决策树

先识别调用形态，再选择输出范围。

```text
┌──────────────────────────────────┐
│ 1 Parse call                     │
└────────────────┬─────────────────┘
                 │
                 ├──── 材料缺失 ────→ [停止]
                 │
                 ▼ 调用可解析
┌──────────────────────────────────┐
│ 2 Render output                  │
└────────────────┬─────────────────┘
                 │
                 ├──── 通过 ─────────→ [结束]
                 └──── 失败/缺失 ────→ [停止]
```

## 工作流（唯一执行契约）

表中操作与证据按下方同名条目核对；顺序与跳转只由本表规定。

不读取 `references/` 中的其他流程，不调用 CLI，不解析 Git 根。
入口已完成的 CLI 版本检查不重复；裸或未知调用不补做该检查。
仅按根 SKILL.md 读取 `common.md` 的横幅条款，不执行其公共 workflow。

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Parse call | 约束 | 识别裸调用、help 或 help 主题 | 调用形态 | 2 | 停止 |
| 2 | Render output | 约束 | 原样输出本页目录或 [Help 主题](help-topics.md) 中的对应条目 | 完整展示 | 结束 | 停止 |

## 术语与数据结构

以下规则定义输入的解析方式与输出的固定内容。

### 调用与展示

按调用形态选择展示完整目录或单条主题。

<a id="s1"></a>

**解析**

识别本次调用：

- 裸 `$mdf`、未知调用或 `$mdf help`：展示「目录」
- `$mdf help <intent>`：按主题键读取并原样输出 [Help 主题](help-topics.md) 中的对应条目
- 主题名按空格或连字符等价，如 `fact update` 与 `fact-update`；
  `tree`、`prp tree`、`next?` 与 `next？` 等价

未知主题时先输出一行 `未知 intent：<原文>`，再展示完整「目录」。
不得猜测未列出的 intent。

验收：调用形态唯一。

通过条件：进入展示。异常与交接：所需的目录或主题正文缺失则停止。

<a id="s2"></a>

**展示**

按调用形态输出本页目录或 [Help 主题](help-topics.md) 中的对应正文。保留原分组、标题、列表与示例，
不得改写成另一套表，不得补充未写入的命令。主题命中时只输出该条目，
并附一行 `完整目录：$mdf help`。
正文结束后按根 SKILL.md 的横幅规则输出当前横幅，作为最后一行。

验收：输出与对应的固定正文一致。

通过条件：结束。异常与交接：正文缺失则停止。

### 目录

以下目录按工作阶段分组，交付主线为 `start → [design?] → work → converge → lint → code-review → verify branch → fact audit → close-out`。

#### 起步

选择适合新项目或已有项目的接入命令。

- `$mdf bootstrap`：为全新或几乎全新的项目建立 MDF 起点
- `$mdf init`：接入已有项目或调整配置；新项目转入 bootstrap，已有项目转入 migrate
- `$mdf init migrate`：将已有项目材料与布局收敛到当前结构；也可 `$mdf migrate`

#### 规划

使用以下命令记录、评审和拆分工作。

- `$mdf intake`：将外部想法分诊为 Bug 和/或多个 Proposal
- `$mdf jot`：追加一条未分诊的随手记录
- `$mdf jot promote`：提升一条 Jot 为 Proposal 或 Bug
- `$mdf bug create`：按已确认内容手动创建 open Bug
- `$mdf prp create`：按已确认内容手动创建 draft Proposal
- `$mdf prp review`：修订 PRP，用户确认 Markdown 后将原文件标为 ready
- `$mdf prp split`：拆分未开工 PRP，并完整改写依赖
- `$mdf tree [--depth N]`：按 milestone 分组画出 draft/ready PRP 依赖树；也可
  `$mdf prp tree` 或 `$mdf next?`
- `$mdf clarify <议题>`：压力测试计划、决策或想法

#### 交付

使用以下命令启动、推进和收口交付。

- `$mdf worker <slot|role> [--delivery <slug>] [--once]`：同机等待并接单，如 `$mdf worker reviewer --once`。
- `$mdf next [--depth N]`：续办在途；adhoc 使用六项账本，无在途时委托 tree
- `$mdf deliver [<target>] [--until <intent>] [--yolo]`：默认推进至 close-out 完成，可显式指定截止 intent；可并行阶段强制 subagent 分别执行
  - owner 可用 `--external reviewer,qa` 或 `--no-external` 选人，见 [Hub](hub.md)。
- `$mdf start`（可带 `--manual`）：按 Gitflow 创建本地交付分支；始终在
  `<repo-name>-worktrees/` 下建立 worktree
- `$mdf fast-lane <操作>`：分级、启动、验证、完成或升舱单模块内部改动
- `$mdf adhoc [<工作描述>]`：自动命名临时 worktree，按六项 objectives 完成工作并按配置收口
- `$mdf design`：确认设计、测试策略和共享代码底座
- `$mdf write-tests`：按目标编写可执行测试；不要求全绿
- `$mdf implement`：按已确认设计实现
- `$mdf converge`：objectives + smart，循环到达成
- `$mdf fix <bug-id> [--yolo]`：github-flow + pr 走 deliver，其他模式原地修复
- `$mdf bug close <bug-id> --fixed-in <version>`：验证与审查 fixed Bug，通过后关闭并写入版本
- `$mdf verify [arg]`：module 级验证；converge 用 smart，主链在
  code-review 后跑 branch；named 用 `--suites`
- `$mdf lint`：运行统一 lint，检查代码规模与项目工具规则
- `$mdf code-review`：审查并修复；收口为无 commit 的 `code-review.md` 终稿（非 gate）
- `$mdf fact update [<path>...] [--scope branch|full|paths]`：按实现对齐当前事实，再修范围内结构；
  普通主链在 verify branch 之后，fact audit 未通过时调用，完成后重审
- `$mdf catch-up`：同步远端同名分支并验收增量
- `$mdf consolidate`：收敛交付文档、对象状态与版本材料
- `$mdf reconcile`：接管无账本发布分支或补齐历史发布记录
- `$mdf incremental-integration`：验收基线之后的集成增量
- `$mdf merge`：验收 target 增量并本地合入
- `$mdf publish`：给固定的发布 commit 打 tag 并推送
- `$mdf sync-changelog`：通过 PR 同步 support patch 的发布记录
- `$mdf pr`
  - 用法：`$mdf pr`
  - PR mode 专用；创建或更新 PR/MR，等待 CI/review，修复反馈，merged 后完成 Goal。
- `$mdf close-out`：材料与 Gitflow 收口（不含 verify branch / fact）
- `$mdf squash [--dry-run]`：定地板与切段并 soft-reset；dry-run 只给建议

#### 维护

使用以下命令维护仓库、事实文档与工作区。

- `$mdf archive`：归档终态 Proposal 及 closed/rejected Bug
- `$mdf fact audit [<path>...] [--scope branch|full|paths]`：只读审阅覆盖、证据、语义与文档结构；
  主链在 verify branch 之后、close-out 之前
- `$mdf check [<path>...] [--scope full|branch|paths]`：运行静态检查
- `$mdf prettify [<path>...] [--scope branch|full|paths]`：把文档改写为列表、表格与图，不改语义
- `$mdf upgrade [--source <url>]`：替换本项目的 MDF 本体并发布项目引导
- `$mdf to <target>`：进 worktree（`plan`/`develop`/`deploy`）
- `$mdf dev-pr [<slug>]`：保全 develop 到 adhoc，reset 对齐远端，审查与 smoke 通过后 PR
- `$mdf trunk-pr [<slug>]`：接管 github-flow 的本地 trunk 提交，按内容进入 `pm/*` 或 `adhoc/*` 并走 PR
- `$mdf sync`：展示关系图，确认后先拉后推三大 trunk；其他分支只报告
- `$mdf integrate`：同仓验收；跨仓才收发消息
- `$mdf help` / `$mdf help <intent>`：目录或单条用法

#### 示例

以下示例展示可直接输入的调用形式。

```text
$mdf help
$mdf help start
$mdf bootstrap
$mdf init
$mdf init migrate
$mdf migrate
$mdf next
$mdf next?
$mdf next --depth 2
$mdf tree
$mdf prp tree
$mdf tree --depth 2
$mdf deliver
$mdf deliver prp-0001
$mdf deliver bug-CD34 --until code-review
$mdf deliver --stop-at close-out
$mdf deliver --yolo
$mdf deliver --yolo --until close-out
$mdf worker reviewer --once
$mdf start
$mdf adhoc 更新配置说明
$mdf jot
$mdf jot promote
$mdf intake
$mdf bug create
$mdf prp create
$mdf prp review
$mdf design
$mdf write-tests
$mdf implement
$mdf converge
$mdf fix bug-CD34
$mdf fix bug-CD34 --yolo
$mdf bug close bug-CD34 --fixed-in 1.2.0
$mdf verify --scope smart
$mdf verify --scope branch
$mdf code-review
$mdf fact update
$mdf fact update --scope full
$mdf incremental-integration
$mdf close-out
$mdf squash
$mdf fact audit
$mdf prettify --scope full
$mdf archive
$mdf prp split
$mdf upgrade
$mdf to plan
$mdf to develop
$mdf sync
$mdf integrate
$mdf clarify 要不要把缓存放到 Redis
```

#### 返工与紧急操作

返工预算与紧急操作按下列规则处理。

- 普通模式同一失败连续 10 轮无进展、单阶段累计 16 轮（PR 回流与联调 20 轮）或会话累计 24 轮返工时挂起。
- 仅 `deliver --yolo` 及其有效委托链免业务返工轮数限制，仍记实耗。等待有时限，不扣轮次。显式 until、范围、权限和验收不变。
- `$mdf !sudo <动作>` 只豁免当次明确范围的 MDF 分支、阶段与门禁，回复列出 `skipped (!sudo)`。引用中的字面量不生效。
  `--yolo` 仍执行阶段与门禁。密钥、未备份数据与宿主权限始终受保护；严禁伪造证据。见 [推进策略](deliver-policy.md)。

### 主题

步骤 2 使用以下主题键索引定位 [Help 主题](help-topics.md) 中的单条用法。

主题键：

- 起步：`bootstrap`、`init`、`init migrate`、`migrate`
- 规划：`intake`、`jot`、`jot promote`、`bug create`、`prp create`、`prp review`、`prp split`；
  `tree`、`prp tree`、`clarify`
- 交付：`next`、`deliver`、`start`、`adhoc`、`fast-lane`、`design`、`write-tests`、`implement`、`converge`、`lint`；
  `worker`、`fix`、`bug close`、`verify`、`code-review`、`squash`、`fact update`、`fact audit`；
  `catch-up`、`consolidate`、`reconcile`、`merge`、`publish`、`sync-changelog`、`incremental-integration`、`pr`、`close-out`
- 维护：`check`、`archive`、`fact audit`、`prettify`、`upgrade`；
  `to`、`dev-pr`、`trunk-pr`、`sync`、`integrate`、`help`

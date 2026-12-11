# MDF CLI：仓库写入命令

调用约定与命令总表见 [MDF 确定性 CLI 参考](mdf-cli.md)。

## `evidence-lock`

```bash
python3 skills/mdf/scripts/mdf.py evidence-lock record --repo <repo> --head <完整SHA> --document <事实页> --evidence <路径> [--anchor <规范键>]
python3 skills/mdf/scripts/mdf.py evidence-lock prune --repo <repo> [--dry-run]
python3 skills/mdf/scripts/mdf.py evidence-lock resolve --repo <repo>
```

- 三者均用临时 Git index 执行 `write-tree`，以已暂存内容决定 OID。输出 `action`、`changed` 与保留记录数 `records`。
- record 检查 HEAD、页面声明、跟踪状态和双方 clean，按锚点幂等更新一条记录，默认 content。禁止自引用与记录文件。
- prune 和 resolve 都要求先暂存新增、修改或删除的事实页。检查失败时保留 lock 和 index。
- prune 清除目标缺失、指纹失配或已恢复至页面提交指纹的精细记录，`--dry-run` 只预览。
- resolve 在 merge、cherry-pick 或 revert 冲突时取 stage 2/3 并集，其余冲突须先解决。
  无冲突时过滤当前记录。仅 resolve 自动暂存 `.mdf/evidence.lock`。三者都不提交。

## `prepare-git`

```bash
python3 skills/mdf/scripts/mdf.py prepare-git --repo /path/to/directory
```

目标已是 Git 根时不改写，JSON `created` 为 false。普通目录执行
`git init --initial-branch=<trunk>`。`--trunk` 缺省为 master，`created` 为 true。
位于其他仓库内部时以 `nested_git` 失败，不嵌套初始化。不提交、不配置用户身份。

## `merge-no-ff`

```bash
python3 skills/mdf/scripts/mdf.py merge-no-ff \
  --repo /path/to/repository --commit develop
```

要求执行合并的 `--repo` 为 Git 根且 worktree clean。来源分支允许有未提交改动。
把 `--commit` 解析出的提交
`--no-ff` 合入当前分支。已是祖先时 `merged` 为 false。冲突保留
`MERGE_HEAD`，以 `merge_conflict` 失败，不 abort。

## `init`

```bash
python3 skills/mdf/scripts/mdf.py init --repo /path/to/repository \
  --latest-release 1.2.3 \
  --lint 'ruff check .' --build 'true' \
  --quick 'python3 -m pytest -m quick' --smoke 'python3 -m pytest -m smoke' \
  --release 'python3 -m pytest -m release' --budget quick=45 \
  --implementation-root src \
  --baseline 'glossary=documented' \
  --baseline 'user_guide=documented' \
  --baseline 'system_boundary=documented' \
  --baseline 'architecture=documented' \
  --baseline 'interfaces=documented' \
  --baseline 'data=documented' \
  --baseline 'operations=documented' \
  --baseline 'deviations=documented'
```

仅接受 Git 根目录，且远端默认分支不能是 `main`。

- `--latest-release` 为稳定 SemVer 或 `none`。
- 必须提供八项 baseline：glossary、user_guide、system_boundary、architecture、
  interfaces、data、operations、deviations。
  - 每项格式为 `NAME=documented[:仓库相对路径]` 或 `NAME=not_applicable:原因`。
- `--implementation-root` 可重复，默认 `src`。
  - 每个根目录都会写入 manifest，并在首次初始化时建立为空目录。
- `--lint`、`--build`、`--quick`、`--smoke`、`--release` 都必须提供非空命令。
  - 没有业务检查的空仓库 lint、build 可使用 `git diff --check`。
  - quick、smoke、release 须写出 JUnit XML，占位命令会以 `missing_test_report` 失败。
- `--budget <suite>=<秒数>` 可重复，只接受 quick、smoke、release 的正整数，
  写入 `verification.budgets`。
- `--workflow gitflow|github-flow` 与 `--trunk <分支>` 写入 manifest 的 `workflow: {model, trunk}`。
  - 省略 workflow 等同 `gitflow` 与 `master`，manifest 不写该块，行为不变。
  - trunk 不得占用保留名（develop、planning、feature/、bugfix/、release/、hotfix/、support/、adhoc/ 等）。
  - 重跑 init 不得静默改变已有 workflow；变更只经 `workflow switch`。
- `--closeout-mode local|pr` 与 `--closeout-provider github|gitlab` 更新对应字段。PR mode 需要 provider。
  省略参数时保留已有配置；托管 `AGENTS.md` 区块按写入的配置渲染。

它创建或更新 MDF 固定 scaffold：

- 包括 `.mdf/manifest.yaml`、托管的 `AGENTS.md` 区块、`docs/system/testing/` 起步页和文档骨架。
- 输出会列出拟创建或更新的文件和 diff。
- 实际写入后 manifest 保持 `initializing`，但会写入提供的 verification 入口，不会切换到 `ready`。
- 后续就绪：
  - migrate intent 经事实复核，bootstrap intent 经起步材料核对。
  - 两者均须校验并取得显式就绪确认，再改 ready、校验并提交。
  - bootstrap 不调用 fact audit。
- Git 化和新旧项目的语义分流由外层 intent 完成，init、bootstrap 与 migrate 共用本 CLI。

## `archive`

```bash
python3 skills/mdf/scripts/mdf.py archive --repo /path/to/repository \
  --epoch 1.2 --dry-run
```

要求 Git 根、有效 manifest、clean worktree 和收口检查无 blocking finding。
`--epoch` 指定一个发布切片。命令计算 Proposal/Bug 的移动，以及仓库内
canonical 链接重写。`--dry-run` 仅返回计划；正常运行会应用移动与重写，随后再次
closeout 静态规则。后校验失败时保留现场，供人工检查。

## `prp-review`

本命令处理未开工的 active Markdown PRP。用户确认由 Agent 取得。

```bash
python3 skills/mdf/scripts/mdf.py prp-review check --repo /path/to/repository --proposal prp-0001
python3 skills/mdf/scripts/mdf.py prp-review ready --repo /path/to/repository --proposal prp-0001 --confirmed-sha256 <SHA256>
python3 skills/mdf/scripts/mdf.py prp-review draft --repo /path/to/repository --proposal prp-0001
```

| action | 输入 | 结果 |
| --- | --- | --- |
| `prepare` | github-flow 的 active draft/ready | 检查目标 PRP 的 Git 状态及未完成的 Git 操作 |
| `check` | draft 或 github-flow 的 ready | 校验并返回 `path` 与 `sha256`，github-flow 同时返回 `status` |
| `ready` | draft、用户确认版本的 `--confirmed-sha256` | 在原文件写入 ready 状态，github-flow 同时返回 ready 稿的 `sha256` |
| `draft` | ready | 在原文件写入 draft 状态 |
| `commit` | github-flow 的 ready、`--ready-sha256`、`--message` | 提交摘要匹配的目标 PRP，返回 `head` 与 `committed` |

- 要求 Git 根、manifest ready、有效对象、依赖和本地链接。
- gitflow 在 planning 执行。github-flow 在 trunk、PR mode 的原 `pm/*` 或普通 `adhoc/*` 执行。
- 摘要不匹配时返回 `review_changed`，保留当前稿件。
- github-flow 允许其他路径有改动。`prepare` 和 `draft` 要求目标 PRP 无未提交改动。
- `ready` 和 `commit` 接受本次评审的未暂存稿件。`commit` 只提交目标文件，保留其他路径的 Git 状态。
- 目标 PRP 已与 HEAD 一致时，`commit` 返回 `committed: false`。
- 状态写入保留文件路径和 Markdown 正文。

## `release-closeout`

```bash
python3 skills/mdf/scripts/mdf.py release-closeout \
  --repo /path/to/repository --release-date 2026-08-04 --dry-run
```

仅接受 `release/<version>`、`hotfix/<version>` 或 `hotfix/<slug>` 当前分支。

- 要求 Git 根、clean worktree、`manifest.state: ready` 与收口检查无 blocking finding。
- 发布范围从上一版本 tag 到当前工作区。首次发布检查全库。
- 必须提供 `--release-date`。
- Core 只验证确定性审计；consolidate 的语义审阅与对象处置属于 intent 的职责。

收口输入：

- release 会从所有 `changes/unreleased/*/CHANGE.md` 汇总对象结果。
- hotfix 必须额外提供 `--hotfix-change-json`。
- 可用 `--closures-json` 覆盖或补充收口结果。
- `--deferred-acceptance-json` 记录 deferred 的接受信息。

正常运行的步骤：

1. 验证：
   - 复用条件：已有 `verification-report.json` 声称通过，且命令序列与当前 lint、build、quick、
     所需 smoke/release suite 一致（不对照 HEAD）。release 序列含 `playbook:<路径>` 条目。
   - 满足时直接复用其结果，输出 `verification.reused` 为证据路径。
   - 否则返回 `verification_report_not_reusable`；不在 closeout 内运行验证命令。
2. 随后保持 worktree clean 后写入版本 Change、归档对象和链接重写。
3. 在锁内用新扫描复验发布范围。后校验失败时 details 含 `findings` 与已写入路径 `written`。

`--dry-run` 不执行验证命令或写入。

## `start`

```bash
python3 skills/mdf/scripts/mdf.py start --repo /path/to/repository \
  --kind feature --proposal prp-0001 --objectives-file /tmp/objectives.md
```

`--kind` 为 `feature`、`bugfix`、`release`、`hotfix` 或 `adhoc`：

| kind | 必需参数 | 禁止 | 基线 |
| --- | --- | --- | --- |
| `feature` | `--proposal` 与 `--objectives-file`；slug 由 PRP 文件名决定 | `--name` | 本地 `develop` |
| `bugfix` | `--bug <Bug ID>`；分支名为 `bugfix/<Bug ID>` | `--name` | 本地 `develop` |
| `release` | 稳定 SemVer 的 `--version` 与 `--objectives-file` | — | 本地 `develop` |
| `hotfix` | `--version <semver>` 或 `--name <slug>`；slug 可另传 `--version` | `--objectives-file` | 本地 `master` |
| `adhoc` | `--name <名称>`；自动生成六项 objectives | PRP、Bug、版本、manual、objectives 文件 | 本地 `develop` |

github-flow（manifest 的 `workflow.model`）下基线改为 `workflow.trunk`，没有 develop：

- feature、bugfix、release、adhoc 从 trunk 建分支并回到 trunk；hotfix 使用 support 维护线。to develop 与 `dev-pr` 被拒绝。
- bugfix / hotfix 移植已有修复时，Bug ID 可选，参数见[交付阶段 CLI](mdf-cli-delivery.md)。
- `--from-commit <sha>`：release 的历史切点。要求位于 trunk 第一父链且晚于上一发布 tag；创建即冻结，之后不随 trunk 前进，
  publish 在 target 集成前以验收完成的发布 commit 打 tag；随后工作分支可继续集成，close-out 核对 tag 已进入 trunk。
- `--support <major.minor>`：hotfix 的维护线。多条发布线并存时必须显式指定。
  - 只有一条已发布线时可省略，自动走该 `support/<major.minor>`。
  - 没有任何发布 tag 时返回 `missing_release_tag`，应改走 `bugfix/*`。
  - 首次切出同步 workflow、closeout，并把 `latest_release` 对齐到切出 tag。
  - support hotfix 只发布到 support 线。`urgent_support_first` 要求 trunk 上 Bug 为 `open`。
  - 维护线不得增删改 `docs/bugs/bug-*.md`。

命令要求本地基线分支存在。workflow 与 closeout 配置取自调用 worktree 的 `HEAD`。
原 worktree 有未提交改动或未完成的 Git 操作时，stderr 输出提示，改动留在原处。
不要求 origin，不 fetch、不 push。
有 origin 时用 `ls-remote` 核对基线。远程提交必须已在本地，本地可以更新。

分支与 worktree：

- 若新分支在本地已存在则失败，不检查远端。
- 始终从基线在仓库同级 `<repo-name>-worktrees/<worktree-name>` 建立 worktree，路径等于分支名。
  - 不在当前目录开分支。
- 成功 JSON 含该 `worktree`、冻结后的 `roster` 与 `roles` 列表。
- roster ≥1 时按人数建立 `qa/<owner>`、`dev/<owner>`，第 2 路起为 `qa/2/<owner>`。
- 创建失败拆除已建 worktree 与分支。
- 每个新 worktree 如有薄入口，start 在执行 hook 前调用它补装固定修订的 Core。
  薄入口指向 worktree 外部或补装失败时，回滚本次创建的 worktree 和分支，包括本次新建且未被推进的本地 support 分支。
- 成功后的可选 hook 见 [post-start](../../../skills/mdf/references/hooks/post-gitflow-start.md)。
  - command 由 Core 执行，rule 以 `hook.status: pending` 交给 Agent；失败只汇报。

roster 参数：

- `--roster` 为 `solo` / `min-tdd` / `competing-pair` / `coop-pair`。
  - feature 默认 `min-tdd`（`1,1,2`）。
  - release 默认 `solo` 但 reviewers 为 3、review 为 `partition`。
  - bugfix 与 hotfix 默认 `solo`（`0,0,1`）。
  - adhoc 固定 `solo`（`0,0,1`），不接受其他人数或 named roster。
- 省略时按 kind 展开；再叠 `--qa` / `--dev` / `--reviewers` 与策略细项。
  - 一侧为 0 另一侧 ≥1 时把 0 抬成 1。
- `--qa-strategy` / `--dev-strategy` 默认 `best-of-n`，可选 `partition`。
- `--review-strategy` 默认 `replicate`，可选 `partition`。
- `--design-model` / `--write-tests-model` / `--implement-model` / `--code-review-model` 各为一句可选口语描述。
  - 可点名一个或多个模型，按 intent 写入 `roster.models`；省略某 flag 则不写该键。
  - 含空格时整句作为一个 token。
- Agent 将 start intent 确认的参数传入本命令冻结。各 intent 接受的参数见[交付契约](../../../skills/mdf/references/delivery-contract.md#intent-参数与-models)。

Git config 与材料：

- 在本地 Git config 的 `branch.<完整分支名>.mdf-start-commit` 保存完整起点 hash，
  供 bugfix/hotfix code-review 读取。
- 并以 `branch.<owner>.mdf-roster` 冻结人数与策略。
- 不设置 upstream。分支删除时配置随分支清理。
- feature 写入 `changes/unreleased/<slug>/objectives.md` 时，把仓根风格的本地链接改成
  相对该目录的路径。
- release 同样写入 `changes/unreleased/<semver>/objectives.md` 与 `delivery.json`，与 roster 无关。

## `planning`

```bash
python3 skills/mdf/scripts/mdf.py planning ensure --repo /path/to/repository
python3 skills/mdf/scripts/mdf.py planning land --repo /path/to/repository
```

- `ensure` 从本地 `master` 创建或复用唯一的 `planning` 分支，以及仓库同级
  `<repo-name>-worktrees/planning` worktree；不在当前目录开分支。
  - 若该 worktree clean，则把 `master` 合入 `planning`。
    可 fast-forward 时用 ff；已分叉时 no-ff。
  - JSON 含 `worktree`、`created`、`synced`。
- `land` 先检查 planning、master、develop 占用者 clean；planning 合入 master，再将 master 合回 develop。
  - 合入前在所有模式下检查 planning 未共享尾段；planning 占用者也须 clean。
  - `squash_required` 时按 [squash 契约](../../../skills/mdf/references/squash.md) 自主分析并执行，再重试 land。
  - planning 无交付 start_commit，squash 计划以安全 floor 为 start_commit；PR mode 先核完整文档历史。
  - 可 fast-forward 时用 ff；已分叉时 no-ff。
  - 规划 worktree clean 时再把 `master` 合回 `planning`，规则相同。
- 两种模式均优先 fast-forward、分叉时 merge，始终 no-PR；未被占用的目标建立独立 worktree。
- 冲突 abort。squash 检查会 fetch remote 分支与 tag 来核对共享边界；不 push。
- `planning` 不是 Gitflow 交付分支。
- `planning ensure` 和 `planning land` 仅适用于 gitflow。

## `pm`

```bash
python3 skills/mdf/scripts/mdf.py pm prepare --repo /path/to/repository
python3 skills/mdf/scripts/mdf.py pm commit --repo /path/to/trunk --message 'docs(pm): 评审 prp-0042'
```

- github-flow 专用。`prepare` 返回已检出 trunk 且干净的主 worktree。
  `prepare --for-prp-review` 允许返回有未提交改动的主 worktree，供 `prp-review` 使用。
- `commit` 只接收已暂存的 `docs/proposals/`、`docs/bugs/`、`docs/JOTS.md` 和 `docs/context/` 改动。
- 两种模式的新项目记录均提交到本地 trunk，返回 `source`、`target`、`head` 和 `worktree`。
  PR mode 用 [trunk-pr](../../../skills/mdf/references/trunk-pr.md) 接管未共享 commit。
- 已接管的批次完成 close-out 前，`prepare` 与新的 trunk 提交返回 `trunk_pr_required`。
- `pm rework --repo <主路径> --source <原 pm 分支>` 创建或复用临时 worktree 和分支，主 worktree 保持检出 trunk。
- 在临时 worktree 执行 `pm commit` 后，从主 worktree 执行
  `pm finish-rework --repo <主路径> --source <原 pm 分支>` 更新源 ref 并清理临时 worktree 和分支。
- 提交及返工命令与 PR、sync 共用仓库级 OS lock，争用时返回 `finish_busy`。

## `workflow`

```bash
python3 skills/mdf/scripts/mdf.py workflow switch --repo /path/to/repository --model github-flow --trunk main
python3 skills/mdf/scripts/mdf.py workflow ci --repo /path/to/repository --provider github
```

- `switch` 只在空闲态执行：当前位于目标 trunk、worktree clean、无在途交付分支；否则拒绝并说明占用者。
  - 新 trunk 必须包含旧 trunk 的全部历史。从 gitflow 切到 github-flow 时，目标 trunk 也须包含已有的 develop 历史；切回 gitflow 要求 develop 已存在。
  - 提交 manifest 的 `workflow` 及已有 `AGENTS.md` 托管区块的规则更新。
    直接改动时的 `CHANGE.md` 规则在 gitflow 指向 develop，在 github-flow 指向 `workflow.trunk`。
    推送规则仅在 github-flow + PR mode 时生成。
- PR mode 的切换分支、平台操作和首次审计见 [Workflow 切换](../../../skills/mdf/references/workflow/switch.md)。
- `ci` 只读，按当前 workflow 返回需触发 CI 的分支（gitflow 为 develop 与 trunk；github-flow 为 trunk 与 `support/*`）
  及对应 provider 的渲染内容。

## `incremental-integration`

```bash
python3 skills/mdf/scripts/mdf.py incremental-integration --repo /path/to/repository
```

把 target 合回当前工作分支并返回增量 plan。解决冲突、incr-cr、verify smart、incr-fa 和适用的
incr-consolidate 完成后，传 `--complete --reviewed-head <sha> --summary <结论>` 记录验收，再继续 merge/pr。
github-flow 发布后的工作分支可以继续前进，final tag 保持固定发布 commit。

## `to`

```bash
python3 skills/mdf/scripts/mdf.py to --repo /path/to/repository --target plan
```

- 要求 Git 根，不要求 manifest 或 clean worktree。
- `plan` / `planning` / `plan-mode` 内部 `planning ensure`。
- `develop` 复用占用 develop 的 worktree，不新建。
- `deploy` 创建或复用 `<repo-name>-worktrees/deploy`。
  - github-flow 首次基于本地 trunk 创建 detached HEAD，再次进入保留当前 commit；JSON 的 `branch` 为空字符串。
  - gitflow 检出已有 master；占用与改动检查保持不变。
  - 完整行为见 [To](../../../skills/mdf/references/to.md)。
- 已有 worktree 按分支名或目录名复用；已有本地分支缺树则
  `worktree add` 到 `<repo-name>-worktrees/`。
- ❌ 不创建新分支。
- JSON 含 `target`、`alias`、`branch`、`worktree`、`created`。

## `sync`

```bash
python3 skills/mdf/scripts/mdf.py sync --repo /path/to/repository
```

要求 Git 根与 `origin`；不要求 manifest 或 ready。固定对齐
`master`、`develop`、`planning`：

1. 默认 `fetch --prune` 后仅预览；三大分支本地与 `origin/<branch>` 都必须已存在。
   - JSON `branches` 含所有分支的 local / remote SHA、ahead / behind、relation、graph 与 sync。
   - graph 折叠 commit 路径但始终保留双方 tip；diverged 表示可能 conflict。
   - 用户确认后传 `--confirm <confirmation>` 执行；绑定目标仓库、origin fetch / push URL 与 tip。
     再次 fetch 后任一绑定项变化则以 `sync_plan_changed` 返回新预览，须重新确认。
2. 占用任一 trunk 的 worktree 须干净；某 trunk 无占用者时主 worktree 须干净。
3. 按序对三大分支 pull：远端已是祖先则 noop；可 ff 则 `--ff-only`；已分叉则
   `--no-ff` 合并并提交 `chore(sync): 合并 origin/<branch> 到 <branch>`。
4. 三大分支全部 pull 成功后，以完整 refspec 原子 push 三者，显式 `--no-follow-tags`。
5. 执行 JSON 含各 trunk 的 `pull` / `push`，以及只读的 `extra_local` / `extra_remote`。

PR mode 的受保护增量：

- 默认预览的 `pull_plan` 列出 master/develop 的 PR/MR 计划；普通确认执行返回 `pr_required`。
- `sync --repo <repo> --pr` 预览，带同模式的 `--confirm` 才创建或恢复 PR/MR。
  - confirmation 绑定 PR 模式、目标 tip 与已有 sync source tip。
- JSON `status: waiting_for_pr` 含各 target 的 `pull_requests`；不继续 pull/push 三大 trunk。
- 平台 merge commit 核验后仅同名 ff 本地；所有 PR 完成返回 `ready_to_sync` 与新 `preview`。
  - 按新预览确认，再继续常规 sync；保留 source branch，无 reset 或自动合并 PR。
- 完整边界见 [Sync 契约](../../../skills/mdf/references/sync.md#pr-提交与恢复)。

conflict 保留 MERGE_HEAD 与 checkout；错误 details 含 branch、worktree、conflicts 和 Git 输出。
Agent 先尝试解决并验证，无法处理才询问用户；解决后提交并重新预览，继续剩余同步。
仅本次已授权的 pull 与 resolution 改变 local tip 且 remote 未变时可继续，否则重新确认。

❌ 不操作多余分支，不 rebase，不 force-push，不删除远端或本地分支。

## `pre-gitflow-finish`

```bash
python3 skills/mdf/scripts/mdf.py pre-gitflow-finish --repo /path/to/repository
python3 skills/mdf/scripts/mdf.py pre-gitflow-finish --repo /path/to/repository --after <before_head>
```

- 在 owner 交付分支、manifest ready、clean 时执行；位置在 branch 验证后、fact 前。
- 详见 [hook 契约](../../../skills/mdf/references/hooks/pre-gitflow-finish.md)。
- JSON 含 `before_head`、`hook`；rule 返回 `hook.status: pending`，交给 Agent 执行。
- command 完成（含失败）后返回 `changed_paths` 与 `needs_recheck`；失败不令 CLI 非零退出。
- `--after` 只比较原 commit 到当前实际改动，不执行 hook，不要求 clean；供 rule 执行后核对。
- 仅普通 Markdown 文档改动可直接进入 fact；其他改动由 Agent 补 code-review 与 branch 验证。
- CLI 不创建提交或执行补审补测；主链 Agent 汇报结果，续办按上下文或 CLI 日志确认已执行，不重跑 hook。
- 不要求新建 Markdown 执行记录；没有实际改动时不制造文档或提交。
- `finish-gitflow` 不触发此 hook；独立 fact 维护与 migrate 不触发。

## `merge` 与 `finish-gitflow`

```bash
python3 skills/mdf/scripts/mdf.py merge --repo /path/to/repository
python3 skills/mdf/scripts/mdf.py finish-gitflow --repo /path/to/repository [--source <source>]
```

- merge 为 local 的实际合入入口，先把 target 合回工作分支，有增量则返回 incremental-integration。
- 验收完成后 no-ff 合入目标。发布交付推送实际主线 merge commit，保留 source 与 owner worktree。
- feature / bugfix 合入后进入 close-out；Gitflow 发布交付先 publish，github-flow release 在 merge 前 publish，support hotfix 在 merge 后发布 tag，PR mode 同步记录后再 close-out。
- finish-gitflow 核验已完成的合入和适用的远端 annotated tag，完成 Gitflow develop 回合，再清理 source。
- 交付走 PR 时由 pr 实际合入，finish-gitflow 只接受已 merged 的恢复。
- github-flow support hotfix 始终走 merge，包括项目启用 PR mode 时。
- 清理前核对 source tip 和目标拓扑，脏工作区、未完成 Git 操作或并发新增 source 提交均保留现场。
- CLI 保留临时 worktree 供结果核验。Agent 按 [工作区清理](../../../skills/mdf/references/close-out.md#工作区清理) 完成清理。
- 相同 hotfix slug 的不同版本保留独立 merge 记录；恢复旧版本可传 --version 或 PR 的 --pull。

## `consolidate`

```bash
python3 skills/mdf/scripts/mdf.py consolidate --repo /path/to/repository [--incremental]
```

- 整理并提交前置准备好的 Change、总结、对象状态与版本材料。
- feature 的 PRP 准备 implemented；已验证 Bug 准备 fixed。
- release / hotfix 的版本聚合调用 release-closeout，可传发布日期、closures 和 hotfix 实际结果 JSON。
- 校验文档与对象一致性，提交本次拥有的路径，自勾 consolidate，保留其他写入者的改动。
- release 在版本根已存在、且还没有 `v<version>` tag 时，读取 `release-notes.json` 并写入 `release-notes-<version>.html`。
  缺少 JSON 时返回 `release_notes_required`。hotfix 首次 consolidate 即生成同名格式的页面，无 JSON 时展示本版 CHANGELOG，有 JSON 时使用业务说明。
- `--incremental` 用于 merge/pr 内的 incr-consolidate，更新当前交付材料后记录本轮收敛结果。
- feature、bugfix、release、hotfix 提交材料后对该 HEAD 执行全库 strict 校验。
  成功返回 `strict.head` 与 `strict.findings`；error 返回 `post_validation_failed`，修复后可重试。

## `publish`

```bash
python3 skills/mdf/scripts/mdf.py publish --repo /path/to/repository [--source <source>] [--pull <id>]
```

- Gitflow 和 github-flow support hotfix 给实际 merge commit 打 tag。github-flow release 给已完成 consolidate 的工作分支 commit 打 tag。
- annotated tag 正文取固定 commit 的本版 CHANGELOG，空章节、空条目或不符的已有 tag 均拒绝发布。
- github-flow release 原子推送工作分支和 tag，并核对同名远端的 expected SHA 与实际 pre-push 更新清单。
- Gitflow 在 merge 之后推送 tag。github-flow support hotfix 在 merge 之后从 owner 或主 worktree 传 `--source <原分支> --version <version>` 推送 tag。

## `detach`

```bash
python3 "$MDF_ROOT/scripts/mdf.py" detach --repo /path/to/repository [--dry-run]
```

- 用 `git rm -r` 移除六个宿主目录下已跟踪的完整 `skills/mdf` 副本，保留项目薄入口。
- 副本有本地修改或未跟踪文件时返回 `detach_dirty`，不写入。
- 路径一旦越出这些副本，或命中 `.mdf/`、`docs/`，返回 `detach_forbidden_path`。
- 按当前模板重渲染已有托管块，并 `commit --only`。不 push。
- 没有副本时 `action` 为 `none`。

## `contract-switch`

```bash
python3 "$MDF_ROOT/scripts/mdf.py" contract-switch --repo /path/to/repository
```

- 要求 Git 根、clean worktree，且当前分支为 workflow trunk。
- 只把 `schema_version` 一行改成工具的 `SCHEMA_VERSION`。
- 声明值更高时返回 `contract_tool_outdated`。相等时 `changed` 为 false。
- PR mode 在 `codex/contract-switch` 提交。不跑其他门禁。不 push。

项目本体的替换见 [项目入口](mdf-launcher.md)。

## `bug close`

`bug close <bug-id> --fixed-in <version> --repo <仓库>` 是 bug close intent 验收完成后的状态写入。

- intent 先完成复现验证与修复代码审查；Core 不执行这些语义验收。
- 要求 ready、active fixed Bug、稳定 SemVer；release 上须与分支版本一致，hotfix 须与已固定发布版本一致。
- 写入 status: closed 与 fixed_in，保留 found_in，不提交或归档。

## 无 PRP 的人工 feature

`start --repo <repo> --kind feature --manual --name <slug> --objectives-file <file>`

- `--manual` 仅支持 feature，与 `--proposal`、`--bug`、`--version` 互斥。
- `--name` 为已确认的 kebab-case slug；roster 固定 `0,0,1`。
- objectives 依次为 start、人工工作、lint、code-review、verify smoke、fact update、catch-up、consolidate。
  start 时仅 start 已勾；人工工作由用户显式勾选。
- 创建 owner worktree，写入 `manual: true` 与 `needs_design: false`，不写 proposal。
- merge/pr 要求前置清单完成；人工 feature 的 Change 不引用 PRP，实际合入保持其他 PRP 状态。

## `sync-changelog`

```bash
python3 skills/mdf/scripts/mdf.py sync-changelog --repo /path/to/hotfix [--source hotfix/name] [--version 1.2.1] [--complete]
```

- 仅 github-flow + PR 的 support hotfix；merge 与 publish 完成后、hotfix close-out 前执行。
- 默认核验发布来源，从远端 trunk 创建或恢复 `pm/patch-record-<version>` 与独立 worktree，提交本版记录。
- 返回 `source`、`worktree`、`target` 与 `next_intent`；Agent 按 [intent](../../../skills/mdf/references/sync-changelog.md) 执行 PR 轮询与清理。
- `--complete` 在 PR、关联 CI 与 pm 清理结束后执行，核验远端实际记录并保存完成回执。
- 全程不改变 Agent root；CLI 的 `--repo` 与外部命令的执行路径须显式指定。

## Commit 来源的发版说明

`release-commits --repo <repo> --base <sha> --head <sha>` 列出落地提交、归属 child 与 breaking 标记。
`release-closeout` 和 `consolidate` 接受内联 `--commit-notes-json`，对应键为 base、head 和 commits。
未被 child 覆盖的 SHA 按 included 或 excluded 逐项对账。版本目录归档 `commit-notes.json` 和 `release-reconciliation.md`。

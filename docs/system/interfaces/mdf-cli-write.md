# MDF CLI：仓库写入命令

本页说明仓库维护与对象写入命令，调用约定与命令总表见 [MDF 确定性 CLI 参考](mdf-cli.md)。

## `evidence-lock`

用 evidence lock 记录复核结果、清理失效记录或解决合并冲突。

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

为普通目录初始化 Git 仓库，并报告是否创建了仓库。

```bash
python3 skills/mdf/scripts/mdf.py prepare-git --repo /path/to/directory
```

目标已是 Git 根时不改写，JSON `created` 为 false。普通目录执行
`git init --initial-branch=<trunk>`。`--trunk` 缺省为 master，`created` 为 true。
位于其他仓库内部时以 `nested_git` 失败，不嵌套初始化。不提交、不配置用户身份。

## `merge-no-ff`

将指定 commit 以 no-ff 方式合入当前分支。

```bash
python3 skills/mdf/scripts/mdf.py merge-no-ff \
  --repo /path/to/repository --commit develop
```

要求执行合并的 `--repo` 为 Git 根且 worktree clean。来源分支允许有未提交改动。
把 `--commit` 解析出的提交
`--no-ff` 合入当前分支。已是祖先时 `merged` 为 false。冲突保留
`MERGE_HEAD`，以 `merge_conflict` 失败，不 abort。

## `init`

按给定的 baseline、验证入口和 workflow 配置写入 MDF 项目骨架。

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

按发布切片归档对象，并重写指向归档对象的链接。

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

## `planning`

在 gitflow 中准备或合入规划 worktree。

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

在 github-flow 中准备或收口项目记录的工作区。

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

切换 workflow，或按当前配置渲染 CI 分支。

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

## `to`

解析目标别名或分支，并返回可进入的 worktree。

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

预览三大 trunk 的本地与远端关系，取得确认后执行同步。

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

## `detach`

移除 Git 跟踪的完整 Skill 副本，并更新项目引导。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" detach --repo /path/to/repository [--dry-run]
```

- 用 `git rm -r` 移除六个宿主目录下已跟踪的完整 `skills/mdf` 副本，保留项目薄入口。
- 副本有本地修改或未跟踪文件时返回 `detach_dirty`，不写入。
- 路径一旦越出这些副本，或命中 `.mdf/`、`docs/`，返回 `detach_forbidden_path`。
- 按当前模板重渲染已有托管块，并 `commit --only`。不 push。
- 没有副本时 `action` 为 `none`。

## `contract-switch`

把 manifest 的 schema_version 对齐到当前工具版本。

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

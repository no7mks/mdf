# MDF CLI：交付生命周期与发布命令

本页说明从启动交付到发布收口的命令，调用约定见 [MDF 确定性 CLI 参考](mdf-cli.md)，仓库维护与对象写入见 [仓库写入命令](mdf-cli-write.md)。

## `start`

从适用的基线创建交付分支与 worktree，并冻结本次交付的 roster。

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
- `--design-model` / `--design-review-model` / `--write-tests-model` / `--implement-model` / `--code-review-model` 各为一句可选口语描述。
  - 可点名一个或多个模型，按 intent 写入 `roster.models`；省略某 flag 则不写该键。
  - `--design-review-model` 写入 `design-review`。start 与 `delivery roster` 接受它。没有该键不影响派工。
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

### 无 PRP 的人工 feature

用已确认的 slug 与 objectives 启动无需 PRP 的人工 feature。

`start --repo <repo> --kind feature --manual --name <slug> --objectives-file <file>`

- `--manual` 仅支持 feature，与 `--proposal`、`--bug`、`--version` 互斥。
- `--name` 为已确认的 kebab-case slug；roster 固定 `0,0,1`。
- objectives 依次为 start、人工工作、lint、code-review、verify smoke、fact update、catch-up、consolidate。
  start 时仅 start 已勾；人工工作由用户显式勾选。
- 创建 owner worktree，写入 `manual: true` 与 `needs_design: false`，不写 proposal。
- merge/pr 要求前置清单完成；人工 feature 的 Change 不引用 PRP，实际合入保持其他 PRP 状态。

## `pre-gitflow-finish`

在 branch 验证与 fact 之间运行 hook，或核对执行后的改动。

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

## `consolidate`

收敛本次交付的材料与对象状态，并校验其一致性。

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

## `release-closeout`

核验既有验证结果，写入版本材料并归档本次发布涉及的对象。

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

## `incremental-integration`

将 target 合回当前工作分支并记录新增改动的验收结果。

```bash
python3 skills/mdf/scripts/mdf.py incremental-integration --repo /path/to/repository
```

把 target 合回当前工作分支并返回增量 plan。解决冲突、incr-cr、verify smart、incr-fa 和适用的
incr-consolidate 完成后，传 `--complete --reviewed-head <sha> --summary <结论>` 记录验收，再继续 merge/pr。
github-flow 发布后的工作分支可以继续前进，final tag 保持固定发布 commit。

## `merge` 与 `finish-gitflow`

用 merge 完成本地合入，用 finish-gitflow 核验合入结果并完成收尾。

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

## `publish`

为本次发布选定的 commit 创建并推送 annotated tag。

```bash
python3 skills/mdf/scripts/mdf.py publish --repo /path/to/repository [--source <source>] [--pull <id>]
```

- Gitflow 和 github-flow support hotfix 给实际 merge commit 打 tag。github-flow release 给已完成 consolidate 的工作分支 commit 打 tag。
- annotated tag 正文取固定 commit 的本版 CHANGELOG，空章节、空条目或不符的已有 tag 均拒绝发布。
- github-flow release 原子推送工作分支和 tag，并核对同名远端的 expected SHA 与实际 pre-push 更新清单。
- Gitflow 在 merge 之后推送 tag。github-flow support hotfix 在 merge 之后从 owner 或主 worktree 传 `--source <原分支> --version <version>` 推送 tag。

## `sync-changelog`

通过 PR 将已发布的 support patch 记录同步到 trunk。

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

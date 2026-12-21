---
name: mdf
description: >-
  管理 Git 仓库的版本化文档与交付流程：项目起步、初始化、已有项目迁移、规划、分诊、
  随手记录、审计、收口、归档、帮助、自升级与压力测试。
disable-model-invocation: true
---

# Mars Development Flow

调用示例写作 `$mdf <intent>`；Cursor 使用 `/mdf`，Codex 使用 `$mdf`。
裸 `$mdf` 与 `$mdf help` 显示帮助目录。

### 仓内副本升级交接

从已跟踪的仓内副本重读本文件时，如果本轮仍在完成已确认的 `$mdf upgrade`，
先完成安装交接，再报告升级完成。使用替换结果中的 `source` 和 `new_commit`，
以及对应已替换副本的绝对路径。这是本次替换的最后一步，沿用本轮升级确认。

```bash
python3 -B "<已替换副本>/scripts/mdf_launcher.py" complete-upgrade \
  --repo "<项目根>" --payload "<已替换副本>" --revision "<new_commit>" --source "<source>"
```

- CLI 成功后，运行输出中 `entry` 指定的脚本。确认它打印本次安装的 `root`，再从该目录读取 `SKILL.md`。
- 报告已暂存删除的旧副本和项目引导位置。将新入口和仓库根 `.gitignore` 随删除项提交。
- 失败时报告实际错误并停止。没有本轮替换结果时，本节不授权写入。

横幅只按 `references/common.md` 的 `s-banner` 条款计算与输出，所有 intent（含 help/clarify/upgrade）均适用。
仅读取横幅条款，不执行 common 的其他规则或重新进入业务 workflow。

## 选择树

```text
┌──────────────────────────────────┐
│ 1 Accept call                    │
└────────────────┬─────────────────┘
                 │
                 ├──── Owner 当次明确豁免 ────────────────────→ 3 Dispatch
                 ├──── 裸调用、未知 intent ───────────────────→ [帮助并结束]
                 ├──── 已知非 tree intent 带未知 -- token ────→ [停止询问]
                 │
                 ▼ 已确定 intent
┌──────────────────────────────────┐
│ 2 Check CLI                      │
└────────────────┬─────────────────┘
                 │
                 ├──── 失败/缺失 ────→ [停止]
                 │
                 ▼ 通过
┌──────────────────────────────────┐
│ 3 Dispatch                       │
└────────────────┬─────────────────┘
                 │
                 ├──── 边界不明 ──────────────────────────────────────────→ 3 Dispatch
                 ├──── 材料缺失 ──────────────────────────────────────────→ [停止并报告]
                 │
                 ├──── bootstrap ─────────────────────────────────────────→ references/bootstrap.md
                 ├──── init migrate / migrate ────────────────────────────→ references/migrate.md
                 ├──── init ──────────────────────────────────────────────→ references/init.md
                 ├──── intake ────────────────────────────────────────────→ references/intake.md
                 ├──── tree [--depth N] ──────────────────────────────────→ references/tree.md
                 ├──── prp tree ──────────────────────────────────────────→ references/tree.md
                 ├──── next? / next？ ────────────────────────────────────→ references/tree.md
                 ├──── next [--depth N] ──────────────────────────────────→ references/next.md
                 ├──── deliver [<target>] [--until <intent>] [--yolo] ────→ references/deliver.md
                 ├──── worker <slot|role> ────────────────────────────────→ references/worker.md
                 ├──── start ─────────────────────────────────────────────→ references/start.md
                 ├──── fast-lane <操作> ──────────────────────────────────→ references/fast-lane.md
                 ├──── adhoc [<工作描述>] ────────────────────────────────→ references/adhoc.md
                 ├──── design ────────────────────────────────────────────→ references/design.md
                 ├──── write-tests ───────────────────────────────────────→ references/write-tests.md
                 ├──── implement ─────────────────────────────────────────→ references/implement.md
                 ├──── converge ──────────────────────────────────────────→ references/converge.md
                 ├──── lint ──────────────────────────────────────────────→ references/lint.md
                 ├──── fix <bug-id> [--yolo] ─────────────────────────────→ references/deliver.md 或 references/fix.md（见步骤 3）
                 ├──── bug close <bug-id> --fixed-in <version> ───────────→ references/bug-close.md
                 ├──── code-review ───────────────────────────────────────→ references/code-review.md
                 ├──── verify ────────────────────────────────────────────→ references/verify.md
                 ├──── check ─────────────────────────────────────────────→ references/check.md
                 ├──── fact update ───────────────────────────────────────→ references/fact-update.md
                 ├──── fact audit ────────────────────────────────────────→ references/fact-audit.md
                 ├──── catch-up ──────────────────────────────────────────→ references/catch-up.md
                 ├──── consolidate ───────────────────────────────────────→ references/consolidate.md
                 ├──── reconcile ─────────────────────────────────────────→ references/reconcile.md
                 ├──── merge ─────────────────────────────────────────────→ references/merge.md
                 ├──── sync-changelog ────────────────────────────────────→ references/sync-changelog.md
                 ├──── publish ───────────────────────────────────────────→ references/publish.md
                 ├──── incremental-integration ───────────────────────────→ references/incremental-integration.md
                 ├──── prp split ─────────────────────────────────────────→ references/prp-split.md
                 ├──── pr ────────────────────────────────────────────────→ references/pr.md
                 ├──── close-out ─────────────────────────────────────────→ references/close-out.md
                 ├──── squash [--dry-run] ────────────────────────────────→ references/squash.md
                 ├──── prettify ──────────────────────────────────────────→ references/prettify.md
                 ├──── clarify <议题> ────────────────────────────────────→ references/clarify.md
                 ├──── bug create ────────────────────────────────────────→ references/bug-create.md
                 ├──── prp create ────────────────────────────────────────→ references/prp-create.md
                 ├──── prp review ────────────────────────────────────────→ references/prp-review.md
                 ├──── archive ───────────────────────────────────────────→ references/archive.md
                 ├──── jot / jot promote ─────────────────────────────────→ references/jot.md
                 ├──── help / help <intent> ──────────────────────────────→ references/help.md
                 ├──── upgrade ───────────────────────────────────────────→ references/upgrade.md
                 ├──── to <target> ───────────────────────────────────────→ references/to.md
                 ├──── dev-pr [<slug>] ───────────────────────────────────→ references/dev-pr.md
                 ├──── trunk-pr [<slug>] ─────────────────────────────────→ references/trunk-pr.md
                 ├──── sync ──────────────────────────────────────────────→ references/sync.md
                 └──── integrate ─────────────────────────────────────────→ references/integrate.md
```

## 工作流（唯一执行契约）

入口与各 intent 只按编号工作流执行；图示仅用于路由。

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Accept call | 约束 | 识别当次 Owner 豁免或 intent | 当次授权范围或已知 intent | 豁免直达 3；常规 2 | 裸或未知则帮助；非 tree 的未知 option 则询问 |
| 2 | Check CLI | 脚本 | 核对引导给出的 MDF_ROOT，运行 info | mdf_root 相同且三个版本为 3 | 3 | 停止 |
| 3 | Dispatch | 约束 | 执行当次豁免动作或核根后按选择树执行 | 目标根或豁免、流程结果 | 按选择树返回 | 不明回 3；缺材料停止并报告 |

## 术语与数据结构

### 文档结构与写作规则

新建或改写文档时，读取本 Skill 目录下的 [文档结构与写作规则](references/doc-structure.md)，
按规则执行并人工复核。仅查阅规则不触发 MDF workflow，也不要求运行 CLI。
规则文件缺失或无法读取时，报告实际路径并停止文档写入。

### 用户确认

所有 intent 按本节理解用户确认，包括内部委托、续办与 upgrade。

- 将待确认事项写成可用 yes 回答的问题，先展示具体操作、范围与推荐方案。
  - yes 默认表示同意当前展示的完整方案；多个互斥选项先明确推荐项及 yes 的含义。
  - 例如：「是否结束初始化并启用正常工作流？」用户回答 yes 即可继续。
- 按上下文识别肯定答复，如 yes、确认、可以、继续、按这个做；示例不是词语白名单。
  不要求用户复述操作名称、固定短语或重新发送命令。
- 同一操作与范围的已有有效授权在续办、重试或恢复时继续适用，不重复索要确认。
- 仅在答复指向不明、存在未决选择或操作范围实质变化时，说明具体歧义并补问。
  用户附带条件或修改方案时，先吸收其要求，再判断授权是否充分。
- 沉默、未回答或拒绝不算同意；确认不代替验证，也不授权其他独立操作。

### 调用与工具

认可宿主的手动 Skill invocation，无需消息正文包含 `$mdf`。

- 步骤 1 先识别 Owner 在当前消息正文授权的独立词元 `!sudo`。可放在 intent 前后，或随明确动作单独使用。
  代码块、历史引文与纯只读讨论中的字面量不触发；意图不明时确认。解析时移除修饰符，再处理 intent 和 option。
- 步骤 3 对当次明确动作直通，挂起适用的 MDF 分支、阶段与门禁约束。授权不持久化，下轮恢复，不自动转授。
  `--yolo` 仍执行完整阶段与门禁，不授予 `!sudo`。
  不泄露密钥/凭据，不删未备份数据，不越过宿主沙箱、OS 权限或远端 branch protection。
- 回复及适用交接或提交说明列出 `skipped (!sudo)` 与实际未验项。严禁伪造通过证据、报告、勾选或 clear commit。

- 按用户指定的 intent 路由；未指定或未知 intent 按 help 执行。
- 同一任务的澄清、确认与续办沿用已确认的 intent 与范围，无需重复命令。
- 已知 intent 带未知 `--` token 时停止询问。tree 的所有参数交由 CLI 解析。
- worker 接受 `--delivery <slug>` 和 `--once`。直接按 [Worker](references/worker.md) 接单，跳过 info 和 common 的日志步骤。
- start、deliver、design、write-tests、implement、converge、code-review 可带互斥的 `--external <roles|all>` 或 `--no-external`。
  派发与续办执行 [Hub](references/hub.md)。start 把选择保存在本机 owner 分支配置。后续调用显式参数只覆盖本次选人。

- `next [--depth N]` 与 `tree [--depth N]` 的深度可省略。
  - `$mdf tree`、`$mdf prp tree`、`$mdf next?` 与 `$mdf next？` 执行 `references/tree.md`。
    识别入口后原样传递其后的参数。
  - `$mdf next` 无问号时执行 `references/next.md`。
- `$mdf deliver [<target>] [--until <intent>] [--yolo]` 仍是 deliver，不是独立 intent。
  - option 可在 target 前或后；`--stop-at` 是 `--until` 的别名，值不算 target。
  - 默认无截止点，直到交付的最后一个阶段完成；非 yolo 在 pr、close-out 前分别取得用户确认。
  - 其他 decision 默认自动裁定，confidence < 0.8 请求用户确认；显式 until 不执行截止 intent。
  - `--yolo` 跳过两个入口确认、无 confidence 限制。仅本次交付及有效委托链免业务返工轮数限制，仍记实耗。显式 until 仍生效。
- `$mdf fix <bug-id> [--yolo]` 只接受一个 Bug，`--yolo` 可在 bug-id 前或后。缺 ID 时先询问。
  - 走 deliver 时沿用其确认、裁定与返工规则。原地修复时 `--yolo` 仅自动确认内部 clarify，不代替测试门槛批准。
  - 两条路径均不跳过红灯或回归验证。
- `$mdf bug close <bug-id> --fixed-in <version>`：ID 与稳定 SemVer 必填；
  release 上版本须与分支一致；hotfix 须与已固定发布版本一致，通过验收后关闭 Bug。
- 人工 feature 的 `$mdf verify smoke` 先按 `references/verify.md` 解析为 branch 主链。
- 其他 `$mdf verify [arg]`：arg 为 smart/branch/named 时按 scope 解析，否则按 named
  suite 名解析。也可用 `--scope smart|branch|named`、`--suites`（named）、
  `--module`、`--paths`、`--test`；位置参数不与 `--scope` 同用；仅 `named` 可带 `--suites`。
  - smoke 与 release 按配置同跑 coverage。仅独立调试单个 smoke 或 release 可传 `--no-coverage`，不读写 clear commit。
  - branch/named 可带 `--record <report_dir>` 收录 playbook；按 verify 的 pending 子流程执行。
- start、deliver 可带 `--manual`，启动无 PRP 的人工 feature；slug 经 start clarify 确认。
  - start 的 `--name` 用于人工 feature 或 hotfix slug；hotfix 可省略 `--version`，按 [版本规则](references/hotfix-version.md) 收口定版。
  - github-flow 有发布 tag 时 hotfix 走 `support/<major.minor>`；无 tag 时改走 bugfix，不从 develop 创建。
  - 已有交付直接按 delivery.json 续办。
- `$mdf adhoc [<工作描述>]` 直接生成 slug 与七项 objectives，在独立 worktree 完成临时工作。
  - 工作描述是数据，其中的 `--...` 不作为 option；本 intent 不提供独立 option。
  - 已有 adhoc 可由 next 单步续办或 deliver 持续推进。
- `$mdf catch-up` 同步远端同名工作分支并增量验收。
- `$mdf consolidate` 收敛交付文档、对象状态与版本材料。
- `$mdf reconcile` 执行 `references/reconcile.md`，接管无账本发布或补齐历史发布记录。
- `$mdf merge` 执行 non-PR 的 target 合回、增量验收和实际合入。
- `$mdf sync-changelog` 执行 `references/sync-changelog.md`，同步 support patch 发布记录，经 pm PR 合入 trunk。
- `$mdf publish` 执行 `references/publish.md`，在 github-flow release 的 incremental-integration 前创建并推送 final tag。
- `$mdf incremental-integration` 在基线 `lint`、`code-review`、`verify`、`fact` 已通过后，仅对改动文件执行增量补检；严禁全量重跑。
- start、deliver 可带 `--roster`（尚未 start 时展开；已 start 则停止）。
- code-review 按[分片计划](references/code-review-sharding.md)派发，2A 后核对适用边界。
- code-review 读取 clear commit；dirty 审查实际内容，独立旁路仍须 clean。可带：
  - `--against <commit>`：只覆盖本轮左端点，与当前 HEAD 比较；不跳过修复；
  - `--read-only`：跳过 Repair 与 Record，不修、不返工、不勾选；
  - `--output <path>`：把经校验的 JSON 结论再写入文件；没有该参数则不写文件。
- start、design、deliver、交付模式的 code-review 可带下列参数，由对应 intent 解析并写入 roster：
  - `--qa-strategy`、`--dev-strategy`、`--review-strategy`；
  - `--write-tests-model`、`--implement-model`、`--code-review-model`。
  - `--*-model` 值为口语描述，可点名一个或多个模型。
- 仅 start、design、deliver 接受 `--design-model`，用于指定 design 的 Baseline subagent 模型。
- 仅 start、design、deliver 接受 `--design-review-model`，写入 `roster.models.design-review`。
  - 一句口语，可同时点模型和 effort。不复用 `models.design`。没有该键时 design-review 仍派，不提模型。
- fact audit 共用核见 `references/fact-audit.md`。不强制 clean。可带：
  - `--against <commit>`：覆盖左端点，与当前工作区比较；
  - `--quick`：只跳过 LLM（仅与 against 组合）；
  - `--scope branch`：resolve-base 后等同 against；`full|paths` 为机械入口（与 against 互斥）。
  - `--output <path>`：会话参数，不传给 `fact-audit` CLI。未传不写文件。
    只与 `--against <commit>`、`--quick` 组合。缺少 `--against` 或与 `--scope` 同用则停止，不写文件。
    只走 against 旁路五步，不走六步。校验前不写。
    `fact-audit-report-check` 返回 ok 且 valid 为 true 后，写入报告 JSON。不是 context，也不是信封。
- check 可带 `--scope branch|full|paths` 或列出路径；两者的冲突由 Check intent 处理。
- fact update、prettify 可带 `--scope branch|full|paths`（省略为 branch）。
  - fact update 的 `branch`：resolve-base 后内部委托 `--scope branch --base`（不得 `--quick`）。
  - 也可列出 `<path>...`，即 `--scope paths`；路径与冲突处理由对应 intent 解析。
- upgrade 可带 `--source`。
- `clarify <议题>` 的议题由对应 intent 检查，`help <intent>` 的主题由 help 检查。
- `$mdf to <target>` 仍是 to；空目标由该 intent 列出已知目标后停止。

内部委托遵循各 workflow 的边界：

- 不因缺文档或代码/测试状态自行增加 intent 或扩大当前目标。
- 各 intent 仅在其编号工作流明示的条件下内部委托；主链 verify 的增量 code-review 与审查内部 smart 按各自契约执行。
- init 可按其契约内部转入 bootstrap 或 migrate；`$mdf init migrate` 与 `$mdf migrate` 执行同一流程。
- next 可委托识别出的在途流程，无在途时委托 tree。
- deliver 可内部委托截止点之前从 start 起的剩余交付阶段；默认无截止点。
- adhoc 可内部委托其七项清单的剩余阶段直到 close-out。
- `$mdf incremental-integration` 执行 `references/incremental-integration.md`，在 merge/pr 内先合回 target，再增量补检本轮改动文件。
- `$mdf pr` 执行 `references/pr.md`，只适用于 PR mode。
  - 创建/更新 PR、等待 CI/review、修复并持续等待；merged 且核验通过后完成 pr Goal。
- `$mdf close-out` 执行 `references/close-out.md`。
  - local 完成本地收口；PR mode 仅执行 merged 后的发布、backmerge 与清理。
  - PR mode 在确认 H 从远端 target 可达后完成适用 publish，再进入 close-out。
- `$mdf squash [--dry-run]` 仍是 squash；`--dry-run` 只产出建议、不改写历史。

帮助与 CLI：

- **帮助**：裸调用、未知调用读取并执行 `references/help.md`。
  - help intent 经 CLI 检查后同样执行该流程。
  - 不读取其他 intent、不检查仓库、不写入。
- **MDF_ROOT**：引导 Skill 返回的 `.mdf/cache/mdf-core/<commit>` 绝对路径。本文件必须位于该目录。
  - `info` 的 `mdf_root` 必须等于该目录。不一致则停止。
  - 同一次调用的后续 Core 都使用这个目录。下一次调用由引导 Skill 重新给出。
  - code-review 的 `--read-only` 或 `--against`，以及 fact audit 带 `--against` 时，在 info 前先核 Git 根并设置该 checkout 外的 `MDF_LOG_DIR`。
    后续复用该根与日志目录；目录无法安全确认则停止，不在被审 checkout 落盘。
    `--output` 不豁免日志落点。日志、context 与草稿仍在 checkout 外。调用方路径可在仓内外。
  - 确认 `scripts/mdf.py` 后运行 `python3 -B "$MDF_ROOT/scripts/mdf.py" info`；
    协议、工具与 schema 版本均须为数字 `3`。
  - 上述调用的后续 Core 调用同样使用 `python3 -B`，避免在被审 checkout 内生成 bytecode。
  - ❌ 工具缺失或检查失败时停止，不得模拟 CLI。

步骤 3 的执行顺序：

1. 先核对目标根（或该 intent 的豁免）。tree 直接把当前目标目录交给 CLI 定位 Git 根。
   其他 intent 的目标边界不明时，澄清后回到 3。
2. 对 `fix` 先核对目标仓库的 `.mdf/manifest.yaml`，仅当 `workflow.model: github-flow` 且 `closeout.mode: pr` 时转入交付。
   - 省略 `workflow` 视同 `gitflow`，省略 `closeout` 视同 `local`；仅在文件缺失、不可读或配置非法时停止并报告。
   - 转入交付时保留完整 Bug ID。简写用 `list --repo "$REPO_ROOT" --type bug` 按去前缀本体或文件名 slug 解析为唯一 Bug 的完整 ID。
     无匹配或有歧义时停止询问。
   - 按 `$mdf deliver <bug-id> [--yolo]` 直接执行 `references/deliver.md`，仅在原调用带 `--yolo` 时传入，不再执行原地修复。
   - 原地 fix 与 reconcile 即使带 `--yolo` 也使用普通返工配额。
   - 其他组合执行 `references/fix.md`。
3. 完整读取命中 intent，只按其声明条件读取公共引用；缺失材料时停止并报告。

- 按 intent 用 Markdown 与 `manifest` 留下可验证的演进记录。
- code-review 的 `--read-only` 与 fact audit 的 against、`--quick`、`--output` 只核 Git 根并执行自身只读契约，不读取 common.md。
  code-review 单独 `--against` 仍读 common.md。fact audit 的 `--output` 不读交付前置。
- 除上述只读调用、quick 模式及 help、clarify、upgrade 外，公开 intent 均读取 `references/common.md`。
  - help 与 clarify 不核 Git 根；upgrade 见 `references/upgrade.md`。

内部路由与 CLI 形式：

- 以下调用均由选择树路由：
  - `$mdf bug <action>`、`$mdf prp <action>`、`$mdf jot promote`；
  - `$mdf init migrate`、`$mdf help <intent>`、`$mdf to <target>` 与 `$mdf integrate`。
  - integrate 的 init、peer、send、poll、received、listen、status 不是独立 intent。
- 这些内部材料不是独立 Skill。
- CLI 形式为 `python3 "$MDF_ROOT/scripts/mdf.py" <command>`；command 与用户 intent 不要求一一对应。
- CLI 统一解析目标 Git 根，不假设当前目录就是目标仓库。

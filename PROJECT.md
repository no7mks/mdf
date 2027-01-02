# 维护 MDF v5

本规程只用于 `no7mks/mdf` 的 `v5` 开发。
用 `git`、`gh` 和 `uv`。用 Owner 账号登录 `gh`，确认有 `repo` 和 `workflow` scope。
用 [AGENTS.md](AGENTS.md) 核对约束。用 [GLOSSARY.md](GLOSSARY.md) 查术语。

本仓 PR 不跑 GitHub CI。自动合入 workflow 只负责 Merge。
本仓不套用下游的 Squash 或 Delivery Context 要求。
不要将本仓策略用于下游项目、试验仓、候选包或发布资产。

## 目录与路由

| 位置 | 用途 |
| --- | --- |
| `skills/` | 分发给用户的 Skill |
| [skills/mdf/SKILL.md](skills/mdf/SKILL.md) | 英文 Skill 入口和路由表 |
| `skills/mdf/intents/` | 按任务加载的 Intent |
| `skills/mdf/references/` | Intent 引用的操作资料 |
| `skills/mdf/guidelines/` | 通用要求和 Review 指引 |
| `skills/mdf/assets/templates/` | 面向下游项目的模板 |
| `scripts/` | 本仓维护工具和统一自检入口，不随 Skill 分发 |
| `tests/` | 本仓自动化测试，不随 Skill 分发 |
| `.github/workflows/` | GitHub Actions workflow |
| `.logs/` | 当前 worktree 的本地日志，Git 忽略此目录 |

在 `SKILL.md` 中分列 Intents、References 和 Guidelines。
未实现的路由只写 `Not available`。不要写预期路径。
实现路由时改用相对路径的行内链接，例如 `[init](intents/init.md)`。
删除对应目录的 `.gitkeep`。按需新增、改名或拆分路由。
并行 PR 修改同一张表时，保留双方改动。

## 本地自检

在 worktree 根目录运行 `uv run --script scripts/check.py`。
首次运行需联网。`uv` 按 PEP 723 使用 Python 3.11+ 和 `pyyaml==6.0.3`。
这项选择仅用于本仓维护。产品 CLI 的运行时和 YAML 库由 `D2` 决定。
`S14` 可保留或替换脚本。后续本地检查都接入同一入口。

脚本检查 `git ls-files -co --exclude-standard` 列出的现存文件。

- 解析每份 YAML 的所有文档。只查语法。
- 检查 Markdown 的 UTF-8 编码和代码围栏。
- 检查 Skill 入口及其 YAML front matter。`name` 和 `description` 均须为非空字符串。
- 核对行内链接、图片和引用式定义的本地目标。忽略围栏代码块、行内代码、外链和 anchor。用围栏写代码块。
  `/` 表示仓根。相对路径从当前文件所在目录算起。
  目标须存在且在仓内。Skill 的链接须留在 `skills/mdf/` 内。
- 从 Skill 入口沿链接查找每份 Intent、Reference 和 Guideline。
  跳过 `skills/mdf/assets/` 内的死链与可达性检查。

脚本还运行 `tests/test_git_flow.py`。
测试在临时仓库中验证 Reference 的 Git 命令。
要单独运行这组测试，执行 `python3 tests/test_git_flow.py`。

脚本还运行 `tests/test_verification.py`。
测试在临时目录中实跑 Verification Reference 的 Capture 命令。
要单独运行这组测试，执行 `python3 tests/test_verification.py`。

脚本还运行 `tests/test_coverage.py`。
测试核对模板和样例中 Repo 与 Module 的可选 Coverage 配置。
要单独运行这组测试，执行 `uv run --no-project --with pyyaml==6.0.3 python tests/test_coverage.py`。

脚本报告各项数量和 `path:line: message`。通过时返回 0，失败时返回 1。
在 `.logs/check-<时间戳>.log` 查看 HEAD、工作区状态、检查结果和退出码。
脚本不检查排版和书写规则。新增检查时同时验证正常流程。

所有验证都要先保存完整 stdout、stderr 和退出码，再截取展示。
失败时先读原日志。下面的 Bash 函数为每次执行单独存档。

```bash
capture() {
  local dir rc=0
  dir=$(mktemp -d .logs/run.XXXXXXXX) || return 1
  "$@" >"$dir/stdout" 2>"$dir/stderr" || rc=$?
  echo "$rc" >"$dir/exit"
  echo "$dir"
  return "$rc"
}
```

## 交付一个 PR Step

按顺序执行。遇到不符预期的结果就停下核查。
下文用 `REPO` 表示仓库，用 `B` 表示临时分支，用 `WT` 表示独立 worktree 的绝对路径。
从主仓执行第一步。后续命令沿用同一组变量。

### 1. 查授权、依赖和已有工作

```bash
REPO=no7mks/mdf
MAIN=$(git rev-parse --show-toplevel)
gh issue view 231 -R "$REPO"
gh pr list -R "$REPO" --base v5 --state open
gh pr list -R "$REPO" --base v5 --state merged --limit 100
git fetch origin refs/heads/v5:refs/remotes/origin/v5
git log --oneline origin/v5
```

核对[总计划](https://github.com/no7mks/mdf/issues/231)顶部授权、前置决定和 §4–5。
若缺授权或前置决定，保持只读。有在途 PR 时接续原工作。
若已合入但漏勾，先核实可达性和清理结果，再补填。
每个 PR Step 交付一个 PR。`S11`、`S21`、`S23` 是检查点，不建空 PR。

先把本步实现计划保存在本地，再交给实现者。
在[总计划](https://github.com/no7mks/mdf/issues/231)中只保留授权、决策和进度。不要在那里发布每步的实现计划。

### 2. 建分支和 Draft PR

选定 `B` 和 `WT`。若 Orca 已从最新 `origin/v5` 创建两者，跳过第一条命令。
核对分支和起点。

```bash
git worktree add --no-track -b "$B" "$WT" origin/v5
cd "$WT"
git branch --show-current
git rev-parse HEAD origin/v5
mkdir -p .logs
```

用中文写 Conventional Commit 描述。仅用 `Refs #...` 引用 Issue。
禁用关闭关键词和界面关联。公开内容不得泄露私有仓信息、内部日志或非公开链接。
在 `.logs/pr-body.md` 写明目的、范围、排除项、授权链接和 `Refs #231`。
准备好 PR 标题 `TITLE`、Commit 标题 `SUBJECT` 和本次文件列表 `FILES`（Bash 数组）。

完成首个实质改动后立即提交、推送并建 Draft PR。不要创建空 Commit。

```bash
git add -- "${FILES[@]}"
git commit -m "$SUBJECT" -m 'Refs #231'
git push origin "HEAD:refs/heads/${B}"
gh pr create -R "$REPO" --draft --base v5 --head "$B" \
  --title "$TITLE" --body-file .logs/pr-body.md
```

记下 PR 编号 `N`。若创建结果不明，先查已有 PR。
建好 Draft PR 后，把本步实现计划作为一条 Comment 发到该 PR。
保留计划作者的署名。在 PR Body 中补上这条 Comment 的链接。

在原分支追加实现和修复。需要集成上游时用 `git merge --no-ff origin/v5`。
禁用 rebase。非同名分支禁用 ff-only merge。

### 3. 验证和独立 Review

追加 Commit 后推送。在干净工作区验证最终候选。

```bash
git push origin "HEAD:refs/heads/${B}"
git status --porcelain
git rev-parse HEAD
capture uv run --script scripts/check.py
```

1. 在验证 Comment 写明完整 `HEAD_SHA`、命令、结果、覆盖范围和未验项。
   附上自检日志及本步所需实测证据。公开前先脱敏。
2. 由未参与编写的 Reviewer 对照 Final 和本步计划审阅 Diff。
   重跑自检。用正反例核对 Skill 的加载和行为。
3. Reviewer 每轮发普通 Review Comment。写明 Reviewer、完整 `HEAD_SHA`、结论、问题和书写检查结果。
   角色共用 Owner 账号，不用 `gh pr review` 自批。裁决也记在 PR 上。

```bash
gh pr comment "$N" -R "$REPO" --body-file .logs/verify.md
# Reviewer 在独立 Review 后执行
gh pr comment "$N" -R "$REPO" --body-file .logs/review.md
```

若需修改，追加 Commit。对新 Head 重做验证、发布结果并交增量复审。

### 4. 核对 Head 并转 Ready

取最新通过的 Review Comment 中的完整 `HEAD_SHA` 作为 `H`。
确认同一 `H` 的验证 Comment 也通过。核对后立即转 Ready，期间不要推送。
若 Head 不符，查明差异并按需补审补测。

```bash
test "$(git rev-parse HEAD)" = "$H" &&
test -z "$(git status --porcelain)" &&
test "$(gh pr view "$N" -R "$REPO" --json baseRefName,headRefOid,isDraft,state \
  --jq '[.baseRefName,.headRefOid,(.isDraft|tostring),.state]|join(" ")')" = "v5 $H true OPEN" &&
gh pr ready "$N" -R "$REPO"
```

### 5. 等待自动合入

[v5 merge](.github/workflows/v5-merge.yml) 只监听 `pull_request` 的 `opened` 和 `ready_for_review`。
向 Ready PR 追加 Push 或重开 PR 都不会触发合入。
只有同时满足以下条件，job 才会运行。

- 来源与目标均为 `no7mks/mdf`，目标分支为 `v5`。
- PR 已脱离 Draft。
- PR 作者和事件触发者均为 Owner。

workflow 不 checkout 或运行 PR 代码。它用事件 Head 绑定 Merge API 的 `sha`，以 `merge_method=merge` 保留祖先。
`pull_request` 使用 PR 一侧的 workflow。有写权限的人能修改条件。
`GITHUB_TOKEN` 合入不会触发后续 `push` workflow。`S18` 设计发布时需考虑此限制。

```bash
gh run list -R "$REPO" --commit "$H" --json databaseId,workflowName,event,status,conclusion
gh run watch "$RUN_ID" -R "$REPO" --exit-status
gh run view "$RUN_ID" -R "$REPO" --log
gh pr view "$N" -R "$REPO" --json state,baseRefName,headRefOid,isDraft,mergedBy,mergeCommit
```

忽略 Draft PR 在 `opened` 时产生的 `skipped` 记录。
从列表取本次 Ready 事件的 `RUN_ID`。普通 PR 等待 workflow 合入。
若 PR 修改 workflow 文件（含改名移出），job 会提示并跳过 Merge。
`GITHUB_TOKEN` 缺少修改 workflow 的权限。此时核对日志和 PR 状态。
仅在目标仍为 `v5`、Head 为 `H` 且 PR 为非 Draft 的 OPEN 状态时，用 Owner 账号执行下列命令。

```bash
gh pr merge "$N" -R "$REPO" --merge --match-head-commit "$H" --subject "chore: 合入 PR #$N"
```

失败时不自动重试。用 `gh run view "$RUN_ID" -R "$REPO" --log-failed` 查原因。
冲突可导致事件未触发。核实 PR 状态，已合入则继续收尾。
若未合入或 Ready 后需要修改，先执行 `gh pr ready "$N" -R "$REPO" --undo`。
解决问题后重新验证、Review 并转 Ready。权限错误原因不明时报告 Owner。
不要使用 `--admin`、`--auto` 或 `--delete-branch`。

### 6. 核验、同步与清理

回读 PR。确认状态为 `MERGED` 且最终 Head 等于 `H`。
首次自动合入时，确认 `gh pr view` 返回的 `mergedBy.login` 为 `app/github-actions`。
取 `mergeCommit.oid` 为 `M`。确认 `M` 有两个 parent，第二个为 `H`。
确认 `H` 从最新 `origin/v5` 可达。
若 `v5` 已检出，在该 worktree 内快进同步。

```bash
gh pr view "$N" -R "$REPO" --json state,mergedBy,mergeCommit,headRefOid
git fetch origin refs/heads/v5:refs/remotes/origin/v5
git rev-list --parents -n 1 "$M"
git merge-base --is-ancestor "$H" origin/v5
V5_WT=$(git for-each-ref --format='%(worktreepath)' refs/heads/v5)
if [ -n "$V5_WT" ]; then
  git -C "$V5_WT" pull --ff-only --no-tags origin v5
else
  git fetch origin refs/heads/v5:refs/heads/v5
fi
git merge-base --is-ancestor "$M" v5
git status --porcelain --ignored
```

若本地 `v5` 分叉或同步失败，保留现场。
只清理本次独占的资源。确认临时分支仍指向 `H`。
除 `.logs/` 和 `.DS_Store` 外，若有其他改动或 ignored 文件，保留 worktree 并报告。
先归档日志。仅在复制成功后用精确 lease 删除远端分支。

```bash
L="$(git rev-parse --path-format=absolute --git-common-dir)/v5-logs/$B"
mkdir -p "$L" && cp -R "$WT/.logs/." "$L/"
git push --force-with-lease="refs/heads/${B}:${H}" origin ":refs/heads/${B}"
cd "$MAIN"
```

用 Orca 移除它管理的 worktree。其他 worktree 用 `git worktree remove "$WT"`。
若本地临时分支仍在，执行 `git branch -u origin/v5 "$B" && git branch -d "$B"`。

核对时间线。确认转 Ready 晚于验证和 Review。
在合入后 Comment 记录时间顺序、run 链接、合入者、`H`、`M` 及其 parent、可达性、同步和清理结果。
附上本步特有的核验结果。

```bash
gh api --paginate "repos/$REPO/issues/$N/timeline"
gh pr comment "$N" -R "$REPO" --body-file "$L/evidence.md"
```

### 7. 回填总计划

收尾后再勾选步骤。并行工作由协调方串行回填。
读取最新 Body 和 `updated_at`。仅修改对应步骤、PR 编号和进度计数。
写回前确认 `updated_at` 未变。若有变化，重新读取并合并改动。
写回后立即回读并比较，保留其他记录、授权状态和 Issue 的 OPEN 状态。

```bash
gh api "repos/$REPO/issues/231" > "$L/before.json"
gh api "repos/$REPO/issues/231" --jq .updated_at
gh issue edit 231 -R "$REPO" --body-file "$L/updated.md"
gh api "repos/$REPO/issues/231" --jq .body > "$L/after.md"
diff -u "$L/updated.md" "$L/after.md"
```

## 书写规则

参照 ASD-STE100 的原则。无需检查工具，也不逐词套用官方词典。
将软件工程术语和术语表词条视为 technical nouns 和 technical verbs。

这些规则适用于以下中英文文本。

- 本仓文档，包括 `AGENTS.md`、`PROJECT.md` 和 `GLOSSARY.md`。
- MDF 发布的 Skill，包括 `skills/mdf/SKILL.md` 以及 `intents/`、`references/`、`guidelines/` 下的文件。
- `assets/templates/` 等模板中由 MDF 编写的文本。

这些规则只放在本文件中。不要把它们写入 Skill 要求下游遵守。
下游项目自己编写的文本不受这些规则约束。

### 英文

1. 用祈使句写指令。一句一个动作。示例为 `Read the project configuration.`
2. 先写条件，再写动作。示例为 `If approval is missing, stop.`
3. 用主动语态。写明执行者。示例为 `The Reviewer examines the diff.`
4. 指令句约 20 词以内，描述句约 25 词以内。一段一个主题，约 6 句以内。
5. 同一概念用同一个词。除固定术语外，名词连用不超过 3 个。
6. 用列表写连续步骤和并列条件。警告先写要求，再写后果。

### 中文

1. 一句一事，一般不超过 40 字。
2. 用主动句写明执行者。用动词开头写指令。
3. 先写条件，再写动作。
4. 与术语表保持一致。同一概念用同一个词。
5. 用具体动词。少用「进行」「加以」等空泛搭配。
6. 三个以上的步骤或条件用列表。

Review 时只把长度当作参考。仅在文字有歧义、误导执行或术语冲突时要求修改。
其他改进作为建议。

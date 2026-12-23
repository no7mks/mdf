# Catch-up

同步 `origin/<当前工作分支>`，在本步骤内完成同步增量验收。适用于 feature、bugfix、release 等交付。

树形：not-tree。

`.mdf/evidence.lock` 冲突时，先解决并暂存其他冲突，暂存全部事实页改动，再运行
`python3 "$MDF_ROOT/scripts/mdf.py" evidence-lock resolve --repo "$REPO_ROOT"`。
命令按待提交树过滤双方记录并暂存结果。禁止手工改 lock 冲突。

## 工作流（唯一执行契约）

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Sync | 脚本 | 执行 catch-up，同步远端同名工作分支 | base、remote、plan | 2 | 解决冲突后续办 1 |
| 2 | Validate | 约束 | 按 plan 执行增量 CR、smart verify、增量 FA | 本轮报告与修复 | 3 | 在本步骤内修复并补检 |
| 3 | Complete | 脚本 | 核对 reviewed-head 与远端，完成同步记录 | 自勾与完成 commit | consolidate | 远端前进回 1 |

## 同步与验收

```bash
python3 "$MDF_ROOT/scripts/mdf.py" catch-up --repo "$REPO_ROOT"
```

- 进入前提交本次改动，保持 clean；先完成必要 squash。
- 远端同名分支存在时 fetch 后合入，线性历史允许 fast-forward，分歧使用 merge。
- 无 origin 或远端同名分支时，以当前已验收内容继续。
- 首轮 base 为同步前的本地 HEAD；未完成的同一轮一直保留 base。
- 上轮完成后再同步，以 completed_head 为新 base。冲突、修复和本轮新增提交都纳入增量。
- 同步前先校验基线与增量计划；计划无法建立时保留原完成记录。开始同步后若中断，保留 pending，续办后重新验收。
- linked worktree 共享 Git common dir 中的本地记录；新 clone 不继承验收记录，不得从 Git 拓扑推导检查通过。
- 按[增量验收](incremental-integration.md#增量验收)执行三路检查、报告对账与材料交接。
- 同步前预检失败时保留原完成记录。同步后以实际 head 为审阅右端，未完成轮保持原 base。
- 原 lint、code-review、verify、fact 已勾项保持 `[x]`。新增验收属于 catch-up，报告追加，验证写独立报告。
- 采用 `catch-up-verification-report.json` 保存本轮验证结果。保留原 `verification-report.json`；若合入使 coverage 证据失效，
  在 complete 前按 [刷新验证证据](incremental-integration.md#刷新验证证据) 更新受影响项并提交。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" catch-up --repo "$REPO_ROOT" \
  --complete --reviewed-head <完整SHA> --summary "本轮增量审查、验证和事实补检结论"
```

- 原样保存 plan.review 并按[合流派发与验收](code-review-sharding.md#合流派发与验收)执行。远端同名身份不能证明上游来源。
  - 首次 freeze 固定父证据 `parent_sha256`、`review_rechecks` 与 `material_proofs`。即使尚未绑定也禁止补链、换根或重选目录。
  - 即使 review.action 为 skip，也先按[派发响应](code-review-sharding.md#派发响应)读 `result.skip_review`。
    true 时不读包、不绑定、不做 packet 验收。按原条件完成其余补检、远端核对和 --complete。
  - 已绑定 run 时须先通过 review-packet --stage verify。即使没有 reference 或边界也须重验到当前 HEAD。
  - 仅从未绑定的轮次保留人工确认入口。缺回执或记录时保留 pending，禁止换目录绕过。
  - 已验合流后的返工从原 accepted_head 或 completed_head 起审，父目录取已验目录的 next，不得把 Recheck 挂回完整根。
- 验收通过后执行 complete，自勾 catch-up。CLI 核对当前 HEAD 与远端包含关系。
- 阶段提交失败时，可续办本次精确的 objectives 改动；重复完成保持幂等。
  - 已绑定时仍复验原 clean HEAD 与全部回执。仅 --complete 的重试允许精确的勾选和基线文本，独立 verify 仍须 clean。
  - 再次同步从上一已验目录的末次 repair 或原目录进入 next。不要跳回完整交付根。
- hook 或并发提交引入额外内容时，保留现场，本轮仍未完成；next/route 继续 catch-up，consolidate/merge 不能越过。
- 已勾 checklist 不覆盖未完成的本轮记录；再次验收新增内容后才可继续，不退勾原 CR、verify、FA。
- 远端再次前进时，在本步骤内重新同步与验收，再进入 consolidate。
- catch-up 完成后允许 consolidate 产生已核验的材料提交。publish 继续核对远端同名分支是否有未纳入的提交。

## 材料证据恢复

主 Agent 在首次合回前沿原请求补封已提交的关闭或定版结果。Core 在写 merge_input 或首次冻结前核实原件。
已冻结的 material_refs、material_proofs、原审查根与 Recheck 链只读。仍按实际计划的 base 和 head 审阅。
不得移动左端、跨 merge 补证，或在尚未绑定时改签冻结记录。

# Incremental integration

返工沿用 [所属阶段的共享预算与挂起规则](deliver-policy.md#返工预算)。

merge/pr 内部的增量验收流程。先把 target 合回工作分支，有 change 时完成本流程，再实际 merge/pr。

树形：not-tree。

`.mdf/evidence.lock` 冲突时，先解决并暂存其他冲突，暂存全部事实页改动，再运行
`python3 "$MDF_ROOT/scripts/mdf.py" evidence-lock resolve --repo "$REPO_ROOT"`。
命令按待提交树过滤双方记录并暂存结果。禁止手工改 lock 冲突。

## 工作流（唯一执行契约）

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Integrate | 脚本 | 执行 incremental-integration，合回最新 target | 固定 base、target、plan | 有 change 2；否则 merge/pr | 解决冲突并提交后续办 |
| 2 | Review | 约束 | incr-cr 审查本轮合入、冲突修复和交互面 | 增量审查结论 | 3 | 修复后续办 2 |
| 3 | Verify | 脚本 | verify smart 验证受影响范围 | 独立增量报告 | 4 | 修复后回 2 |
| 4 | Fact | 约束 | incr-fa 核对并更新受影响事实 | 规则变更走 against，否则 paths | 5 | 修复后回 2 |
| 5 | Consolidate | 约束 | 适用时执行 incr-consolidate | 本轮交付材料提交 | 6 | 修订后继续 |
| 6 | Complete | 脚本 | 确认 reviewed-head、验收结论和最新 target | 增量验收记录 | merge/pr | target 前进回 1 |

## 入口与范围

```bash
python3 "$MDF_ROOT/scripts/mdf.py" incremental-integration --repo "$REPO_ROOT"
```

- target 为本工作分支准备合入的目标；PR mode fetch 远端 target，local 使用已确定的本地 target。
- target → 工作分支使用 no-ff merge；冲突保留现场，解决并提交后继续当前步骤。
- 固定合回前已验收状态为 base。未通过的一轮保留同一 base，范围为 `base..HEAD`。
- 已通过后 target 再次前进或 PR 反馈引入修复，开启下一轮增量验收。
- 原 lint、code-review、verify、fact audit 及 consolidate 保持完成状态。
- incremental-integration 属于 merge/pr 内部，主链 objectives 记录 catch-up 与 consolidate 等独立阶段。

## 增量验收

- 入口在 pending 固定本次目标、合流双亲、交付身份和 refs。预览不能直接派工。
- 按[合流派发与验收](code-review-sharding.md#合流派发与验收)执行。已绑定 run 在 --complete 前须复核 verification.json 和当前 HEAD。
  - 先按[派发响应](code-review-sharding.md#派发响应)读 `result.skip_review`，不能只看 review.action。
    true 时不读包、不绑定、不做 packet 验收。继续适用的 Verify、Fact、增量收敛与目标核查，不产生新父轮。
  - 即使没有 reference、没有 2B 或历史未验证也须复核。仅从未绑定的轮次保留原人工确认。目标再次前进时先合回并补检。
  - 首次冻结及验收尾段按[项目规则](project-rules.md)分别绑定定向审阅。重入和 complete 核对原件，即使尚未绑定派发也验冻结前缀。
    这不豁免 incr-fa。H1 后改规则须按原 base 重验到新 H1。
  - 首次 freeze 固定完整根、已验 Recheck 链与材料证明。合流包从末次已验目录的空 next 派发，范围仍为冻结的 C..D。
  - 父链缺证即停止。已绑定或 superseded 不得退成人工或未绑定完成。
- incr-cr 将 plan.review 原样传给[分片规划](code-review-sharding.md)的 `--paths-file`，审查本轮改动与冲突修复，复核未解决项。
  主 Agent 汇总并复核修复，按 [code-review](code-review.md) 的增量规则追加结论。
- verify smart 按 verify.paths 与 modules 选择目标用例；命令明确传入 `--test`。
  quick 足以覆盖时记录覆盖依据；验证报告写到 `incremental-integration-verification-report.json`。
- incr-fa 只认当前 clean 的正式计划。预览即使可生成也不得派工。
- `fact.action == audit` 且 `rules_changed` 非空时，执行计划给出的 `audit_argv`：
  `fact-audit --repo . --against <plan.base 完整 SHA>`。纯规则与混合变更同一入口。
  禁止改用 paths、full、branch、quick，禁止与 scope/base/路径混用。
- 无规则变化时仍按 [fact-audit](fact-audit.md) 的 paths 范围核对实现与事实页。
- 有 `conflicting_facts` 时先逐页 fact update，计划保持 `update_required` 且无 `audit_argv`。
  更新证据齐全后，有规则仍用同一固定 base 的 against，无规则用 paths。
- 在 H1=`plan.head` 原地保存仓外 context 与报告，report-check 须同时
  `ok=true`、`valid=true`、`decision=pass`。仅出 context 或只跑 quick 不算通过。
- 通过后才追加本轮证据。H1 到完成头 H2 只允许本交付目录既有材料及可核验的
  `consolidate --incremental` 纯材料变化；夹带事实、规则、实现、contract、测试、配置或 lock 即阻断。
  Complete 不自动校验 Fact 回执。必要时执行 fact update，保留原报告。
- Gitflow 包含 incr-consolidate；github-flow feature / bugfix 同样更新本轮交付材料。
- github-flow 已发布 release / hotfix 追加集成验收记录，final tag 的内容保持固定。
- 所有适用检查通过后继续实际 merge/pr；失败与修复都在本轮内部循环。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" verify --repo "$REPO_ROOT" --scope smart \
  --paths <受影响路径> --test "<目标回归命令>" --report-file <独立增量报告路径>
python3 "$MDF_ROOT/scripts/mdf.py" consolidate --repo "$REPO_ROOT" --incremental
python3 "$MDF_ROOT/scripts/mdf.py" incremental-integration --repo "$REPO_ROOT" \
  --complete --reviewed-head <完整SHA> --summary "本轮 incr-cr、verify smart、incr-fa 及适用文档收敛结论"
```

## 增量规划

`incremental-integration-plan --repo <repo> [--base <sha>]` 按 merge 拓扑独立给出 review、verify、fact 动作。
显式 base 优先；当前 merge/pr 已记录基线时使用该基线。无新增影响的检查可按 plan 跳过。

- 上游提交、本分支修复、冲突解决和 module 交互面共同确定检查范围。
- 原 CR、verify、FA 基线报告继续保留，追加本轮证据，验证使用独立报告。
- 禁止退勾已通过的基线步骤，禁止全量重跑 verify branch、全分支 CR 或全量 FA。

## 刷新验证证据

catch-up 和增量集成仍按 plan 运行 smart。若合入改变当前交付 suite 的命令、coverage 阈值或启用范围，
旧证据不再匹配时，在本轮完成或 `consolidate --incremental` 前刷新对应项。adhoc smart 不适用。

1. 保留原 branch 报告及独立 smart 报告。按当前配置核对 smoke 或 release 的 id、命令与 targets。
2. 仅补验失效项，按 [增量复测](verify-incremental.md) 保留 JUnit、coverage 及实跑来源。
   顶层 override 用整仓单命令。无法单独执行时运行 `verify smoke --force` 或 `verify release --force`，完成适用的 playbook。
3. 在 `verification-report.json` 中更新受影响项，按当前计划核对成员、顺序与综合结果，保留 branch、scope 和原始证据。
   提交更新后继续本轮，不退勾基线，不用 named 或 smart 报告覆盖 branch 报告。已发布的 tag 保持不变。

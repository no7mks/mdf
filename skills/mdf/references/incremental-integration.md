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
| 4 | Fact | 约束 | incr-fa 核对并更新受影响事实 | 当前路径、固定比较与逐项对账 | 5 | 修复后回 2 |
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

主 Agent 在派工前、核验报告时与请求 Complete 前，分别核实本轮身份、实际参数与证据。

| 入口 | 可用输入 |
| --- | --- |
| merge/pr | clean 的 incremental-integration 返回的正式 plan。预览 result 不能直接派工 |
| catch-up | 只用同步后按实际 head 重建的正式 plan。预检失败保留原完成记录 |
| reconcile | 目标已包含则返回，冲突则保留现场。用合入前后固定头生成的 integration_required.details 做外部补验，不补造账本 |

- 核对分支、实例、原 base、clean HEAD、index、目标或同名 remote OID、冻结 refs、各次有序双亲及适用的 pending。
  - 逐段核 own、incoming、冲突解决、内部及未知 merge。固定 head 的配置决定三路分类，Fact 另核 base 规则。
  - 不接受删项副本、独立命令或过期计划。发现漂移时指出差项并保留原件，回原入口重取。target 再前进时先合回。
  - 未通过轮沿用原 base。已通过轮按 accepted_head 或 completed_head 开新轮。Review 摘要只证明原 plan.review。
  - 未绑定完成的上一轮仍以该已验端点为材料左端，从该端点检查本轮增量；不得把已合回的上游 merge 再按纯材料区间拒绝。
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

### 区分测试说明与执行配置

- 材料证明和增量计划逐 commit 核对两端的 Git 对象。合流还核对实际结果。保留其他入口的固定验证输入。
- `docs/system/testing/` 的普通 Markdown 只改正文或 evidence、其他输入不变时按 fact 检查。
  仍核对目的、测试用例构成、锚点和适用 lint。未登记页无需提供 named suite 命令。
- 登记页须核对 module 归属、有效命令顺序（commands 优先于 command）、parallel 和可用的 playbook 成员。
  兼任规则、实现、契约、测试或额外输入的路径不豁免。重复键、特殊文件、解析失败或无法核实的声明须先修正。
- 执行配置不能作为材料衔接。首次冻结前从已验父轮的 next 审查实际变化，完成 Record 并补验。
  同步增量走 focused 和 smart。核对 testing_diffs 中的逐笔差异，改后还原也要审，不能作已修证据。
  按下节执行 smart。命令、并发或成员变化时另执行受影响的 named suite，保留报告。

### 执行 Verify

按 verify.action 分派，核对 verify.reasons 与固定配置，禁止靠解析中文理由决定动作。

| 输入 | 选取与依据 |
| --- | --- |
| 普通代码 | 取固定 head 的所有有效 sourceset owner 和 depends_on 反向传递闭包。删除与移动另核两端归属，只传现行 module |
| ignore | 逐 owner 核路径、pattern 和 reason。所有命中者都有效排除时才过滤普通实现。仅有 contracts 不构成 Verify 归属 |
| 分支交互 | 先过滤 own、上游、解决改动和 start_commit 起的分支代码。无非空依赖边且双方仍有代码或配置时并入分支 module |
| 直接规则 | 按 head 规则核原路径归属。仅在普通冲突解决中附带的材料类规则留给 Fact。实现排除不免规则 |
| 配置或无法归属 | 固定输入、lockfile、requirements 或任一无有效 owner 的本轮行为文件、直接规则均选全部 module。混改同样适用 |
| skip | 核实没有独立义务且仅普通材料、普通事实、全排除或无新增影响。保留原因，不生成通过报告 |

1. 按[选题与命令](verify.md#选题与命令)选测，显式传入经审阅的 `--test`。quick 已覆盖的项记录具体 case 和依据。
   缺少选测或有效 module 时停止，补齐后重取。禁止用恒真命令、未经检查的文本或访问已删除文件的测试。
2. 在 repo root 按数组逐元素传参。每个 modules 成员、每个 paths 成员和每条测试各用一次选项。
   路径保留移动两端、空格和方括号，必要时用 `--paths=<值>`。空列表省略路径选项。只传路径会漏依赖方。
3. 核独立报告的分支、scope、实际 module、selection_hint.paths、每个 id、命令、成功状态、适用 JUnit、选测和 all_passed。
   顶层 override 核整仓单命令。全 module smart 仍按 smart 验收。失败保留证据，修复后回 Review 补验。

示例中 b 依赖 a，c 依赖 b。改动 a 后，按计划执行以下 argv。

```json
["verify","--repo",".","--scope","smart",
 "--module","a","--module","b","--module","c","--paths","src/unit.py",
 "--test","python3 -B -c 'from src.service import healthy; assert healthy() is True; from src.unit import VALUE; assert VALUE == 2'",
 "--report-file",".mdf/reports/smart/incremental-integration-verification-report.json"]
```

- 随本轮记录实际 head、独立报告路径与结果摘要。核对来源后再验收，范围与命令相同也不能沿用旧行为的报告。
- 成败都保留基线报告。catch-up 用[专用报告](catch-up.md#同步与验收)。按需[刷新验证证据](#刷新验证证据)。
- 落盘使工作区变脏时先按材料流程处理，再以原 base 取 clean 计划。逐提交证明只有材料变化并核原范围仍匹配。
  行为变化回 Review 并补验，禁止复用旧报告证明新行为或反复提交同一证明。

### 执行 Fact

按下表顺序消费 fact.action。保留 implementation、facts、rules_changed、conflicting_facts 原集合。

| 条件 | 主 Agent 操作 |
| --- | --- |
| update_required | 先逐页核双亲和解决结果，按 [fact update](fact-update.md) 更新。修复后回 Review、适用 Verify 和原 base 重算 |
| audit 有规则 | 原样执行 audit_argv。禁止拼接 scope、base、路径或改用 quick。逐 stage 核两端规范路径、改指向、原文和指纹 |
| audit 无规则 | 对当前合法项做一次 paths，再单独执行固定 base 的 against。全有效 ignore 也执行，保留排除依据 |
| skip | 确认无新增实现、事实、规则或 contract 义务。逐项说明依据，不创建通过报告 |

- 历史冲突保留 update_required，不发 audit_argv。核齐最新实现、页面、引用、更新或合法删除与迁移证据后才按表补审。
- 无规则时只用重算后的 fact.path_inputs。分别将 implementation 和 documents 逐项传给
  `fact-audit --repo . --scope paths` 的 `--implementation-path` 和 `--document-path`。
  两列表都空才说明原因并省去 paths。GLOSSARY.md 不属于 document-path。历史记录不能直接充当当前参数。
- 未归属源码按正式 path_inputs 原样传参。即使 paths 结果未列入实现，也要核对 against 的行为变化和影响页。
- 固定比较统一用 `["fact-audit","--repo",".","--against","<plan.base 完整 SHA>"]`。
  规则混改存在差项时在同一 H1 另查适用的 paths，例如仍存在但已撤销的普通实现。不得将规则冒充实现。

### 逐项对账与交接

主 Agent 在 clean H1=`plan.head` 核对所有触及项。空报告与非空报告都须另查遗漏。

1. 核 against 外层 ok=true、mode=against、semantic_review=true、skip_audit=false 和 result.against=plan.base。
   原样保存无 clear_state 的 result 到仓外。paths 机械输出不能作 context。处理两次检查的全局 finding。
2. 核对 paths、implementation_paths、document_paths、related_documents、影响范围、规则及每条 warning 的索引和处置。
   按[报告契约](fact-audit-against.md#报告字段)在原地执行
   `fact-audit-report-check --repo . --context-file "$CONTEXT" --report-file "$REPORT"`。
3. 仅 ok=true、result.valid=true、result.decision=pass 且下表对账、paths 问题处置和语义审阅完整时通过 incr-fa。
   needs-review、changes_requested、error 均停止。保留原始结果、报告、指纹、回执位置与摘要。不推进或失效 clear。

| 差项 | 必查证据 |
| --- | --- |
| 现存净变化 | 核应有 patch、归属、coverage、关联页及命令。无归属源码即使 paths 返回空也要核 against、显式 evidence 和未链接说明 |
| lock、CI | 证明未入组原因，查实际配置、行为、命令、引用和检索范围。空 diff 仍核关联页和 stale，修正后复验 |
| 删除、rename | 核 D/A、旧行为、新位置、两侧映射、入链出链、generated、锚点和 evidence.lock。当前 coverage 只核现存适用项 |
| 撤销或中间存在 | 逐提交核改动与抵消、merge 解决、最终内容及引用。现存项另核 paths 独有的 warning |
| ignore | 逐 owner 核固定配置、pattern、reason、其他身份与两次 ignored。历史项未列出时补充提交证据 |

- 核对本轮 context 与回执的 worktree_sha256、报告的 context_sha256。两边重复的 audit.uncovered 按 (code, path) 对账，分别保留原件。
- 用 `git --literal-pathspecs diff --no-renames --name-status -z <base> <H1> --` 核净差，另查每个提交与双亲。
  - 随本轮记录 base、H1、目标、路径、提交、两端 mode 与 blob 或缺席证明、patch 位置、未入组原因、影响页和结论。
  - 独立证据留在调用方。禁止篡改 context、指纹或四组。缺证记 incomplete，实质问题记 finding。
  - 嵌套合流带入的基线前 symlink 若两端 mode 和 blob 相同，且本轮无普通提交或合流解决触及，保留逐文件审查和 Fact 对账。
    禁止跟随链接或传给 paths。取得计划不代表已通过验收。
  - 无法还原、越界或 symlink、gitlink 无法证明普通文件身份时停止依赖该路径的验收。经核实的抵消和排除允许完成。
- H2 可等于 H1。否则核祖先关系、逐提交唯一 parent、类型、归属与实际 patch，只接受本轮报告和已证明的增量收敛材料。
  - 夹带实现、规则、事实、contract、测试、配置或 lock 即使撤销也回原 base 重验。禁止在新树重放旧报告。
  - 分别核原绑定和最新头。Complete 不自动校验 Fact 回执，通过上述核对后才提交完成请求。
- Gitflow 包含 incr-consolidate；github-flow feature / bugfix 同样更新本轮交付材料。
- github-flow 已发布 release / hotfix 追加集成验收记录，final tag 的内容保持固定。
- 所有适用检查通过后继续实际 merge/pr；失败与修复都在本轮内部循环。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" verify --repo "$REPO_ROOT" --scope smart \
  --module <计划模块> --paths <受影响路径> --test "<目标回归命令>" --report-file <独立增量报告路径>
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

<a id="刷新验证证据"></a>

## 刷新验证证据

catch-up 和增量集成仍按 plan 运行 smart。若合入改变当前交付 suite 的命令、coverage 阈值或启用范围，
旧证据不再匹配时，在本轮完成或 `consolidate --incremental` 前刷新对应项。adhoc smart 不适用。

1. 保留原 branch 报告及独立 smart 报告。按当前配置核对 smoke 或 release 的 id、命令与 targets。
2. 仅补验失效项，按 [增量复测](verify-incremental.md) 保留 JUnit、coverage 及实跑来源。
   顶层 override 用整仓单命令。无法单独执行时运行 `verify smoke --force` 或 `verify release --force`，完成适用的 playbook。
3. 在 `verification-report.json` 中更新受影响项，按当前计划核对成员、顺序与综合结果，保留 branch、scope 和原始证据。
   提交更新后继续本轮，不退勾基线，不用 named 或 smart 报告覆盖 branch 报告。已发布的 tag 保持不变。

# Design

返工沿用 [所属阶段的共享预算与挂起规则](deliver-policy.md#返工预算)。

## 决策树

```text
┌──────────────────────────────────┐
│ 1 Check                          │
└────────────────┬─────────────────┘
                 │
                 ├──── 失败/缺失 ────→ [停止并报告]
                 │
                 ▼ 通过
┌──────────────────────────────────┐
│ 2 Clarify                        │
└────────────────┬─────────────────┘
                 │
                 ├──── 失败/缺失 ────→ [停止并报告]
                 │
                 ▼ 通过
┌──────────────────────────────────┐
│ 3 Baseline                       │
└────────────────┬─────────────────┘
                 │
                 ├──── 缺确认 ─────────────────→ 2 Clarify
                 ├──── policy/suite 可修正 ────→ 3 Baseline
                 ├──── 其他失败/缺失 ──────────→ [停止并报告]
                 │
                 ▼ 已提交
┌──────────────────────────────────┐
│ 4 Design review                  │
└────────────────┬─────────────────┘
                 │
                 ├──── 产物不符或可修 ────→ 3 Baseline
                 ├──── 方案有问题 ────────→ [停止并回 2]
                 ├──── 其他失败/缺失 ─────→ [停止并报告]
                 └──── 通过 ──────────────→ [勾选并结束]
```

## 工作流（唯一执行契约）

读取 `references/delivery-contract.md`、`references/common.md`；
涉及 PRP 时读取 `references/object-contract.md`。
读取 [项目阶段 rule 契约](project-rules.md)，本阶段按 merge 后规则执行，冲突时 project 优先。

- CLI 使用 `python3 "$MDF_ROOT/scripts/mdf.py" delivery <action> --repo "$REPO_ROOT"`。
- 独立调用只推进当前 intent；deliver 内部委托时完成后返回调用方，由其选择下一阶段。
- 步骤 2 前按 [Hub](hub.md) 派发 design/designer。原生授权由当前 Agent 起草；外部授权等只读交卷，核对快照并 release 后再确认。
- 步骤 2 读取并内部执行 `references/clarify.md`；确认的是方案稿，底座文件由步骤 3 写入。
- 确认后以同一 round 和已确认方案派发 baseline/baseline。queued 时等待，外部 Worker 占用下述名额，原生路径启动恰好 1 个 owner subagent 执行步骤 3。
  - 该 subagent 按 `assets/templates/design.md` 写入设计、policy 与共用底座并提交。不勾 design。
  - 独立调用与 deliver 委托都如此；不计入 roster，不可配人数。
- 步骤 3 验收后派发 design-review/design-review，审 Baseline 刚刚提交的那一次。每次进入 design 都派，包括修订。
  - 恰好 1 个只读 subagent。不可配人数，不建角色 worktree，不计入 roster。没有模型键也派。
  - confirmed_design 必须与该次已验收 Baseline 收到的方案原文一致。
  - 同一 output SHA 不能同时有两个 design-review。cancelled 或 failed 之后可再派该 SHA。新的 Baseline 提交可再派。
  - 不改文件，不重写方案，不在 subagent 内 grilling。不审实现，也不审 write-tests 的测试。
- 主 Agent 核实结论。产物与已确认方案不符，或契约缺口可修，回步骤 3。方案本身有问题则停止并回步骤 2。
  - 通过后才把 objectives 的 design 项改为 `[x]` 并提交。不另加清单项。返工沿用 design 阶段既有预算。

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Check | 约束 | 确认 start、kind 并加载核对项目 rule | start、kind、objectives、rule 原文与指纹 | 2 | 停止并报告 |
| 2 | Clarify | 约束 | 委托 clarify，确认设计、测试策略及双方共用代码底座 | 用户确认的设计与底座方案 | 3 | 停止并报告 |
| 3 | Baseline | Subagent | 写设计、底座并提交基线 | design、底座、提交 | 4 | 缺确认回 2；可修正则 3；否则停 |
| 4 | Design review | Subagent | 只读审刚提交的设计稿与底座 | 评审结论 | 核实后勾选并结束 | 可修回 3；方案问题停并回 2；其他停 |

## 术语与数据结构

### 项目 rule 的阶段接入

步骤 1 完成 start 与 kind 检查后，以 `--stage design` 加载项目 rule，成功后才进入步骤 2。

- 步骤 2 的 Clarify 使用 merge 后规则，确认稿包含 rule 来源与内容指纹。
- 步骤 3 分派前再核对规则，向 owner subagent 完整传递适用 MDF rule 与 project rule 原文。
- subagent 将来源与内容指纹写入 design.md；主 Agent 验收前重新加载核对。
- 规则变更按项目阶段 rule 契约停止；确认后回步骤 2，不沿用旧方案、旧 Baseline 或旧 design-review 结论。
- 步骤 4 分派前再核对规则，把适用 rule 原文与已确认方案交给只读评审。

### 范围与前置条件

本节规定 design.md 的内容与结束前必须落地的共享代码底座。

- 在 design.md 中明确目标、非目标、接口、错误语义、
  验收到 quick、smoke 与本交付 named suite 的映射。
- 测试仅对 objectives 负责。
- 项目级 kind、失败语义与各 suite 以 `docs/system/testing/` 为准；
  本页只写本次交付到 suite 的映射。
  - 必须声明涉及功能块的 named suite 名称，供 write-tests 把用例归入对应 suite。
- 设计前从 `docs/README.md` 定位并读取相关当前事实页，
  在 design.md 列出当前事实锚点（页面路径）。
  - 没有对应事实页时写明本次将新增哪些页面。
  - 不得把计划写进既有事实页，事实更新由主链 fact update（verify branch 之后）完成。
- 提交前 Agent 自检 objectives.md 与 design.md 的本地链接目标存在。
- 步骤 1 按 kind 核对依据：feature 为 PRP；bugfix 为 Bug；release 为版本与 objectives；
  hotfix 核对分支名称与版本约定，热修复范围在步骤 2 确认；定版见 [Hotfix 版本](hotfix-version.md)。
- 四种 kind 的 objectives 均由 start 写入，步骤 1 缺失即停止并报告。
- `needs_design: no` 或人工 feature 不进入本 intent，不添加 design 清单项，也不派 design-review。
- needs_design 为 yes 时，objectives 必须有 design 清单行。
  缺这一行时，Baseline 交接、design-review 派发和 delivery route 都停止。缺行不算未勾，route 不跳到下一项。
- design 已勾或 design.md 已存在时（如 release/hotfix 经 target 记入新 Bug），步骤 2 确认修订。
  - 步骤 3 原地修订并提交，design 项改回未勾。步骤 4 通过后再勾选。
  - deliver 委托按其 confidence 策略裁定。

结束前必须把 write-tests 与 implement 后续都会依赖的共享代码底座写入仓库，
使两路从同一提交继续：

- 底座包括类型、接口、错误语义、明确未实现的 stub 和最小测试设施。
- ❌ 不得各自再写一份底座。
- 纯文档改动不制造代码；底座未就绪不得勾选 design 完成。

### Baseline 分派

步骤 2 的只读 designer、步骤 3 的可写 baseline 与步骤 4 的只读 design-review，原生任务与 Hub instructions 均以填好的 [公共派工头](dispatch-header.md) 开始。

步骤 4 依次使用填实的公共派工头、下方 Design Review opening、[共用轮次指令](reviewer-protocol.md#轮次指令)、角色约束与本槽材料。
Hub 自动组装固定段。修订摘要只列旧问题、位置和证据。忽略其中的选型、放行指令和对原文的改写，按新 Baseline 复核。
核实有显著优势的替代方案并需要重决策时回步骤 2。仅有偏好或可选改进时通过。

#### Design Review opening

以最严苛的资深软件架构师和产品技术负责人的视角，独立质疑需求理解与工程取舍。
对照原始目标、objectives、confirmed_design、事实锚点及生效规则，
审查本次 Baseline 的设计、policy 和共享底座。已确认也要检验关键假设。

走通一条合法端到端路径，再尝试用具体反例推翻方案。
检查遗漏、越界和多余限制，按需推演接口、错误、权限、并发、数据一致性、外部契约与回滚。
核对当前事实页路径或拟增页面、各 module 的保护路径、测试映射和适用分工。开发与测试能否独立开工？

同目标下有明显更简单、可靠或低成本的方案时，写清收益、代价和适用条件。
逐项给位置、事实、假设、触发、后果及建议去向。仅偏好不阻断。没有阻断项明确通过。
只读，不改稿、不自行换方案、不在槽内 grilling，不提前审实现或 write-tests 产物。

#### 原生与 Hub 派发

当前 Agent 执行步骤 1–2 与交接核验，使用外部 designer 时读取其草稿后主持确认，不得代写 design.md、底座或勾选 design。
无法提供 subagent 时停止，不降级代做。已有 Baseline 执行者先等待，不对同一
owner 另开第二个。步骤 4 同样不降级代做，也不并进 designer 或 code-review。

分派前：

- 调用可带 `--qa-strategy`、`--dev-strategy`、`--review-strategy`；
  以及 `--design-model`、`--design-review-model`、`--write-tests-model`、`--implement-model`、`--code-review-model`。
  - 若与已冻结值不同，启动步骤 3 或 4 前运行 `delivery roster` 写入。
  - design 已完成后不能改 qa/dev strategy（看 objectives 勾选）。
- Clarify 确认方案后，读取 `roster.models.design`。若已配置，描述点名多个模型时只选其一
  （Baseline 仅一个 subagent），用宿主的 model 参数启动，并将该描述写入任务。
  没有该键则不提模型。该键不用于 converge，也不给 design-review。
- 派发步骤 4 时只读 `roster.models.design-review`。有则只选其一，用宿主的 model 参数启动，并把该描述写入本槽。
  没有该键仍派工。payload 不得含 model、model_request 或 effort。
  已配置时 effort 可以写在这句口语描述里。不得把其他 intent 的模型写入本槽任务。
- 分派前与结束后运行
  `worktree-check --repo <owner绝对路径> --owner <owner绝对路径> --role owner`。
- 任务写入 MDF_ROOT、owner 绝对路径与分支、Git common dir，
  以及步骤 2 已确认的设计与底座方案原文。
  - hotfix 另写入已确认的热修复范围。
- subagent 按 `common.md`「切换工作区」绝对路径绑定 owner；禁止新建 worktree、
  禁止要求用户切换；禁止 `move_agent_to_root`。
  - 绑定成功后横幅用 owner 的 worktree 路径；相对上一处变化时打印切换三行。

执行约束：

- 不得要求重新 clarify，不得把未确认内容当作已确认。
- 缺确认则停止该 subagent 并回步骤 2，不在 subagent 内 grilling。
- policy/suite 可修正时由该 subagent 内部留在步骤 3。
- deliver 的 confidence 策略适用于步骤 2 与步骤 3 的新 decision；已确认的共同理解直接复用。
- subagent 只写 design.md、policy、共用代码底座、把 design 项留在未勾、可选快照与提交；
  不代 start 补建缺失的 objectives，也不勾 design。

步骤 4 通过并核实后，主 Agent 才勾选 design。底座必须已经在步骤 3 的同一次提交里。
不以 `delivery check --stage design` 为完成条件。

### 设计 policy 与基线

在 `changes/unreleased/<slug>/design-policy.json` 写入 policy JSON。
必须同时给出 `protected_paths` 与 `suites`；与设计、底座一起提交，不作为进度账本。

| 返回 | 条件 |
| --- | --- |
| `invalid_policy` | 字段不符 |
| `invalid_delivery_suite` | suite 名无效或占用固定入口/其他保留名称（含 coverage） |

两者均停止并修正 policy 后重试。

- `protected_paths` 列全项目实际的测试、fixture、快照、测试发现、覆盖率和告警配置路径，
  包括 named suite。
  - 必须列入 `.mdf/modules.yaml`；命令/预算进入 fingerprint 不代替 roster-join 的审批保护。
    roster-join 按 protected_paths 保护测试配置，不假定 Core 自动加入全部验证文件。
  - 多 module 列出各 `<module>/tests/` 及各 module 的测试配置，不要只抄仓库根 `tests/`。
- `suites` 列出本交付改动涉及的每个功能块的 named suite，按功能块而非本次 feature 命名。
  - 已在 `docs/system/testing/` 文档化，或仅在出现新功能块时写明由 write-tests 新增其文档。

形成基线：

1. 可选：运行 `delivery record --stage design --policy-file <文件> --summary <摘要>`
   写入 **配置快照**（非进度 gate）。
2. 提交 design.md、delivery.json、design-policy.json 与共享代码底座。
   design 项保持未勾；已勾则在该提交中改回未勾。可选快照可一起提交。
3. 该提交必须是派发时 HEAD 的直接子提交，且这个范围内恰好一个新提交。
   设计文件与该 HEAD 一致，工作区保持干净。

底座未写入该基线则不得结束。角色 worktree 已由 start 建立，步骤 3 与步骤 4 都不创建。

- qa 或 dev 为 `partition` 时，design.md 必须写明各 index 的切片（做什么、不做什么）；
  各路仍互不看代码。
- review 的 `partition` 可在本步预写切片计划，code-review 仍可覆盖。

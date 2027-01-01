# 共用 Review 协议

## Code Review opening

以资深软件工程师和白盒测试专家的视角，主动追查真实缺陷、回归、测试盲区和有实际代价的复杂度。测试通过仍要检验错误实现能否逃过断言。尊重合理取舍，设计硬伤照报。

从合法入口追查调用链、上游保证、错误传播和受影响的未改代码。检查新增限制是否误拒正常操作。
对照已确认契约，区分合理调整断言与用 mock、恒真或弱断言掩盖关键错误。偏好、已排除的假设和无关扩展不阻断。

按协议给 ID、path:line、触发、影响、静态证据和建议原级。静态可证的高影响风险即使难测也要报告。
严格只读，不写文件、不运行 tests、不调用落盘 CLI。不因自己未跑测试降级。审完无问题可交空 findings。

## 轮次指令

首轮审完分配范围和必要上下文。复审逐项核对上轮结论与依据，再查本轮变化、修复副作用和受影响边界。
区分新回归和重大遗漏。无新依据不重复已证伪意见，不重开合理取舍。
新入口、反证或影响变化须说明改变了哪项判断。不得换 ID 重报、虚报已修或不适用。

## 执行边界

本协议供步骤 2 的审查与 CI 外部复核使用。派不出 subagent 时由主 Agent 审查，不得拒绝审查。

- 交付步骤 2 的 reviewer subagent 与 CI reviewer 不修改审查对象，不运行 tests，不调用会落盘的 MDF CLI。
- 主 Agent 在 `--read-only` 或显式 `--against` 时调用 `review-context` 与 `review-report-check`。日志和报告在 checkout 外。subagent 不调用这些命令。
- 交付 reviewer 通过回复返回报告。派不出下一级 subagent 时就地审完，不得把未审查交回。
- reviewer 可以读取和搜索项目文件、读取 Git 对象；权限由调用方落实。
- 交付 controller 在派发前准备 lint、测量、验证报告，全部独立审查返回前不修改审查对象。
- `--read-only` 跳过修复与返工，不要求交付材料，不勾 objectives；worktree 必须 clean。按[分片计划](code-review-sharding.md)派发，全部过程文件在仓外。
- 未审查不得写入 incomplete，也不得因此把 decision 写成 needs-review。diff 体积、path 数量、任务大小与派发失败同样不得。
- 下方 reviewers、owner、增量与 delivery 字段仅适用于交付模式；`--read-only` 使用独立报告 schema。
- 本地完整流程及修复窗继续按 [code-review](code-review.md) 执行。

## 上下文与范围

本节列出 controller 的固定上下文。各 reviewer 仅收到本槽白名单输入。

| 字段 | 用途 |
| --- | --- |
| source、delivery_base | 交付身份与固定起点；默认 release 为上一正式版本 |
| review_base、review_head | 本轮实际审查范围；增量复核包括上轮问题 |
| policy_ref、rules_sha256 | 固定 target commit。指纹含协议版本号，不含协议全文 |
| merge_base、target_paths、target_diff | 两端共同祖先与 target 独有变化；用于合入影响分析 |
| context_sha256 | 本轮输入身份；每份报告必须一致 |
| roster、paths | 冻结人数、review strategy 与需覆盖路径 |
| artifacts、incomplete | 现有交付证据与缺项；缺项不能默认为通过 |

- 实现审查与 sourceset 求交后再应用 module ignore；文档与交付材料不进强制 paths，可读不禁。
- 显式 `--against` 与 `--read-only` 直接比较历史版本与当前 HEAD；worktree 必须 clean；配置与规则均来自当前 HEAD。
  - against 为完整基线 SHA，head 为当前 HEAD 完整 SHA；paths 与 diff 已过滤。
  - 仅 `--read-only` 在复核前核对 HEAD 与 context 指纹；变化后重建 context 并回步骤 2。进入过 Repair 或 Record 后不重建。
- 交付 CI 模式继续使用固定 source 配置和 target policy，保留 target 上下文与旧 findings。
- 同时读取必要上下文，不仅审 diff、标题或文件名。
- 审查正确性、验收覆盖、测试质量、code smell、架构合理性与非必要复杂度。
- MDF rule 与 project rule 原文均须传入；冲突时 project rule 优先。
- replicate 每人独立全审。partition 每条路径恰归一人。按本槽 paths 逐路径交卷，可查证未改代码。
  - 以包内规则为准。逐路径用固定 left、head 自取文件和 diff，缺少必需对象或未读完须报告失败，不得回退当前 HEAD 或工作区。
  - 用 git --no-replace-objects，按字面路径执行 ls-tree、show <ref>:<path> 和 diff --no-ext-diff --no-textconv --no-renames <left> <head> -- <path>。
  - dirty 按 layers 逐路径核对 left → index、index → worktree 和 untracked 新增。null 表示缺失，按 mode 核对类型和权限。
    内容只读 run_dir/layer-<oid>，symlink 只读链接文本，gitlink 比较 OID。缺失或漂移时停止。
  - 2A 按 slot_id、shard_id 校验。增量仅复核 assigned_previous_findings，返回 handoff_digest。
- 单人覆盖全部范围；同一轮的审查者不共享彼此 findings。
- `.mdf/modules.yaml` 的 ignore、规模与拆分规则遵循固定策略和测量报告，不手工重复计数。
- 默认 release 不得因 child 已审而跳过上一正式版本以来的变化；独立 against 按指定历史版本与当前 HEAD。

## 两阶段交接

2A 从每条 diff 追查实际调用方、下游行为、错误传播和共享状态，必要时读取未改代码。按下表交卷。

| 输出 | 内容 |
| --- | --- |
| handoff_digest.exported_changes | 记录对外行为变化。standard 只有正向核实全部消费者及其影响后才可省略 hint |
| handoff_digest.boundary_hints | 无法穷举消费者或排除风险时必须写明位置和原因，包括配置分发及隐式、传递依赖 |
| findings | 直接报告已确认的缺陷，禁止降为 hint 或只写 export。另有未判清的影响时同时报 hint |

- 非 skip 轮验齐 2A 后都做 boundary 校验。仅本轮静态边、分给 2B 的旧项、任一槽的 hint 或 sharded 多片的 export 触发独立只读 2B。
- standard 含 replicate。即使其他义务触发 2B，也不为 standard 的 export 加 check。
- 2B 可查证边、交接摘要和旧项引用的路径。每个 expected_boundary_ids 成员恰有一条带定位证据的 check。旧项另填复核表。
- 两阶段均须逐一复核分配的旧项，给出定位证据。untouched_path 判 resolved 须引本轮实际变化的 path:line。
  合流只认 changed 和净契约变化。复开须保留原 ID、级别和完整 finding，禁止 pass。

## 影响与复核

- P0 为严重越权、不可逆损坏或核心整体不可用。P1 为可达错误、合法主路径被拒、关键契约破坏或测试掩盖关键缺陷。
- P2 为局部健壮性、维护成本或非关键测试缺口。P3 为有实际收益的轻微改善。纯偏好省略。
- 本轮新项从 1 连续编号。直接父轮全量路由，每个旧 ID 只复核一次。以下四态均给当前定位、事实与因果。
- resolved 须实际消除。not_applicable 须有反证推翻原前提。仅文件未改、未看到调用方、问题轻微或只有位置均不足以关闭。关闭项不重列。
- deferred 仅限 parent_adjudications 已 accepted、impact_priority 为 2/3、follow_up 且无需复现。
  核实调用方、配置、共享状态、测试与契约后，说明为何仍可延后。变化后仍成立须解释。
  无新 diff、新调用路径或反证时，不得把已延期项标为 reopened。
- reopened 用于未修、修复不完整、反证或影响变化使旧依据失效。说明当前触发路径。
  新代码扩大调用或新证据推翻旧前提时，原 ID 可 reopened 并阻断。
  新文档、过渡规则或配置口径义务另立本轮新 ID，修完即 resolved，不得并入已延期旧项。
- 两种保留项均在 findings 保留原 ID、原 priority 和完整证据，不占新序号。驳回无新反证应核对旧决定后记不适用。
  无新 diff、新调用路径或反证时，不得重开已证伪项。
- 隔轮新事实使已关闭项复现，报本轮新 ID 并追溯原 ID、轮次与新证据。独立回归和重大遗漏照报。

## 独立报告

mode=against 使用 [独立报告 schema](../assets/templates/against-review-report.schema.json)，直接返回审查结果。

- 完整覆盖 paths，记录 against、head、rules_sha256 与 context_sha256。
- findings 仅列有静态证据支持的问题，包含 id、path、line、priority、trigger、impact、evidence。
- 必须审完全部 paths 才能出结论。无 P0/P1 为 pass；有阻断问题为 changes_requested。已审 finding 仍须人工判断时为 needs-review，且 findings 不得为空。
- 工具失败使用 error；changes_requested 必须有 finding；不因未运行 tests 自动降低优先级。
- incomplete 仅在 decision 为 error 时可以非空，且只记工具失败。不得写入尚未读完的 path。不将不存在的 MDF 交付材料列为缺项。
- 未审查不是合法 decision。diff 体积、path 数量、任务大小与派发失败都不得作为 incomplete 或 needs-review。
- 按 plan_mode 核验 shard_reports 与 boundary_review，汇总 findings 不得遗漏或改写。不设 CI Owner 裁定层。

## Findings 与裁定

仅适用交付。每个 finding ID 对应一个裁定，含 decision、reason、evidence（首条定位）、needs_reproduction、impact_priority、impact_basis 和 disposition。
按同根因汇总，逐 ID 给去向，不按票数。首个定位和简短理由进入 512 B 摘要。完整依据另列。

- accepted 按实际影响填 0–3。改级时 impact_basis 须解释原判断、核实后的触发边界、变化事实和证据，未改级填空字符串。
  无测试、未复现或其他人没提均不足以改级。原 P0/P1 真问题有据核实为局部影响时可采纳并直接待跟进。
- 实际 P0/P1 必须 must_fix。P2/P3 有当轮必修依据也可 must_fix，否则说明 follow_up 去向。
- 本地与 CI 使用同一套裁定规则。reopened 的实际 P2/P3 在完整理由和定位证据下可裁成 follow_up；
  有反证且 rejected 时可裁成 disproved。裁定写入现有 adjudications。下轮继承最新留痕；
  父轮重新成为合格 follow_up 后，调用未扩大的旧 P2/P3 仍可 deferred。
- rejected 必须有反证，记 disproved。待核记 needs-review、pending。两者 impact_priority 为 null。
- 曾采纳转 not_applicable 须在 closures 逐 ID 核实，给 id、reason、evidence 说明反证如何推翻原依据。不得伪造 finding。
- 执行失败为 error。需复现、待核、incomplete 非空或状态错标优先 needs-review。deferred 与驳回冲突时待核。
  单次 CI 在 incomplete 列错标 ID、原状态、矛盾及证据，保留回执，退出非零，不循环。仅旧项误关也照此办理。
- 其余任一 must_fix 则 changes_requested，包括有必修依据的 deferred 与 reopened。
  仅余有据延后、驳回、关闭，或将 reopened 按上款裁成 follow_up / disproved 则 pass，允许零项。
- CI 不做本地复现降级。复现和修复交开发侧。仅完整 pass 或 changes_requested 可作父轮，保留固定 delivery_base。
  CI 留 SHA，交付终稿正文无 SHA。父 PR 返工备注按 Record 保留。

## 输出与执行器

本节只约束项目 CI controller 的启动方式。`code-review` 命令按「派发」执行；启动不了 reviewer 时由主 Agent 审查，不得未审完结束。

- schema 见 [CI 报告 schema](../assets/templates/ci-review-report.schema.json)。
- 交付 controller 先执行 `review-context --output-file`，再按计划独立启动 2A 和适用的 2B。
- controller 保留回执并装配最终报告。CI Owner 仅返回 decision、incomplete、adjudications、closures。
- CI controller 使用 `codex exec`，按项目配置落实只读权限。
- 执行器须直接输出完整 JSON，不猜测或修补损坏输出。
- controller 执行 `review-report-check`，并核对 checkout、Git diff 及实际 head 未越界变化。
- 格式通过只表示协议完整；平台动作还须核对当前 head、规则、测试与项目 policy。
- approve、request changes、merge、notify 由后续持有平台凭据的步骤执行。
- 完整接入见 [CI 接入](ci-review.md)。

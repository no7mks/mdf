# 共用 Review 协议

## 执行边界

步骤 2 和 CI 共用。派不出 subagent 时由主 Agent 审查，不得拒绝审查。

- 以最严苛的白盒测试专家视角审查实现代码和测试用例，主动挑战实现逻辑与测试的充分性。
- 以证据核实逻辑正确性与测试有效性，不因测试通过就认定实现正确。
- 交付步骤 2 的 reviewer subagent 与 CI reviewer 不修改审查对象，不运行 tests，不调用会落盘的 MDF CLI。
- 主 Agent 仅在 `--read-only` 时调用 `review-context` 与 `review-report-check`。日志和报告在 checkout 外。subagent 不调用这些命令。
- 交付 reviewer 通过回复返回报告。派不出下一级 subagent 时就地审完，不得把未审查交回。
- reviewer 可以读取和搜索项目文件、读取 Git 对象；权限由调用方落实。
- 交付 controller 在派发前准备 lint、测量、验证报告，全部独立审查返回前不修改审查对象。
- `--read-only` 跳过修复与返工，不要求交付材料，不勾 objectives；worktree 必须 clean。按[分片计划](code-review-sharding.md)派发，全部过程文件在仓外。
- 不得因工作量、派发失败或尚未审完填 incomplete 或 needs-review。
- 下方 reviewers、owner、增量与 delivery 字段仅适用于交付模式；`--read-only` 使用独立报告 schema。
- 本地完整流程及修复窗继续按 [code-review](code-review.md) 执行。

## 上下文与范围

仅派本槽获准的冻结材料。

| 字段 | 用途 |
| --- | --- |
| source、delivery_base | 交付身份与固定起点；默认 release 为上一正式版本 |
| review_base、review_head | 本轮实际审查范围；增量复核包括上轮问题 |
| policy_ref、rules_sha256 | 固定 target commit。指纹含协议版本号，不含协议全文 |
| merge_base、target_paths | 两端共同祖先与 target 独有变化；用于合入影响分析 |
| context_sha256 | 本轮输入身份；每份报告必须一致 |
| roster、paths | 冻结人数、review strategy 与需覆盖路径 |
| artifacts、incomplete | 现有交付证据与缺项；缺项不能默认为通过 |

- 实现审查与 sourceset 求交后再应用 module ignore；文档与交付材料不进强制 paths，可读不禁。
- 显式 `--against` 与 `--read-only` 直接比较历史版本与当前 HEAD；worktree 必须 clean；配置与规则均来自当前 HEAD。
  - against 为完整基线 SHA，head 为当前 HEAD 完整 SHA；清单已按范围过滤。
  - 仅 `--read-only` 在复核前核对 HEAD 与 context 指纹；变化后重建 context 并回步骤 2。进入过 Repair 或 Record 后不重建。
- 交付 CI 模式继续使用固定 source 配置和 target policy，保留 target 上下文与旧 findings。
- 读取必要上下文。
- 审查正确性、验收覆盖、测试质量、code smell、架构合理性与非必要复杂度。
- 各槽各页均传入完整 rules，冲突时 project rule 优先。
- replicate 各自全审。partition 只发本片版本清单，逐片签收，互斥并集须完整。
  - 2A 按 slot_id、shard_id 校验。增量仅复核 assigned_previous_findings，返回 handoff_digest。
- 单人全审，同轮互盲。
- `.mdf/modules.yaml` 的 ignore、规模与拆分规则遵循固定策略和测量报告，不手工重复计数。
- 默认 release 不得因 child 已审而跳过上一正式版本以来的变化；独立 against 按指定历史版本与当前 HEAD。

## 每槽回执

自主选择获准的只读工具与顺序，不要求工具日志。工具调用前中后不发进度，最后只交一个合法 JSON object。

- priority 按项目规则和可证后果判断。P0 为越权访问、隔离失效、数据丢失或损坏等高危影响。
  P1 为可复现的功能错误、崩溃或契约破坏等其他阻断项。不得仅凭可能性定级。
  增量审查中，本轮引入、加剧或应修未修的缺陷照常定级。其余既有行为单列，不作本轮阻断。
- boundary_hints 只交可从冻结材料核实的跨片线索，确定缺陷直接报告。2B 逐 ID 核查 handoff。
  - 缺测试、未运行测试、可选文档缺失或仓外未知只说明证据边界。有缺陷照报，不适用须说明理由。
  - 必查对象无法读取、工具拒绝或截断且无法补证时填 incomplete，路径未审另填 unreviewed。不得标 ok 或借不适用放行。
- 2A 回显 slot_id、shard_id、rules_sha256、packet_sha256、list_sha256。每项按从 1 开始的全局 item 编号。
  - reviewed 中的 layer_checks 逐比较填写 comparison、review_mode、location 和非空 evidence。说明实际观察、变化或零值义务的依据。
  - 未完成路径整体放入 unreviewed，附未核比较号 comparisons 和 reason。两组互斥且并集为本槽全部条目。任一未审均不能通过。
- 2A 的 boundary_checks 与独立 2B 的 checks 分开签收。按分配的 boundary_id 返回 result、evidence、locations 和 finding_ids。
  finding 引用本份至少一项相关发现，locations 须包含每个所引路径。ok 和 not_applicable 不引 ID，均须举证。
  - 失败涉及移动或依赖的另一端时，将两端实际定位写入同一检查的 locations。片内准确命中已核验端点无需重复填写边锚点。
  - 模块名、配置占位和未定位的查证入口均不授予修复权限。片外发现仍须提供本槽因果锚点。
- finding 记录真实位置、触发、影响与证据。精确定位填写 path、comparison、layer、side、object_id、location_kind、line、attributes。
  - 文本用 text、真实正行号和空 attributes。metadata 的 line=1 只作占位，attributes 按「旧 mode OID size -> 新 mode OID size」填写，缺失侧写 absent。
  - anchors 每项二选一。2A 本槽 path 加正比较号，boundary_id 留空。边锚点填 boundary_id、path=""、comparison=0。
  - 2B 无责任路径，anchors 只用本页边或分配的旧项 ID。旧项与边界同用 locations。复开须按原 ID 和级别重交完整 finding。

## 独立报告

mode=against 使用 [独立报告 schema](../assets/templates/against-review-report.schema.json)，直接返回审查结果。

- 完整覆盖 paths，记录 max_shards、against、head、rules_sha256 与 context_sha256。
- findings 仅列有静态证据支持的问题，包含 id、path、line、priority、trigger、impact、evidence。
- 必须审完全部 paths 才能出结论。无 P0/P1 为 pass；有阻断问题为 changes_requested。已审 finding 仍须人工判断时为 needs-review，且 findings 不得为空。
- 工具失败使用 error；changes_requested 必须有 finding；不因未运行 tests 自动降低优先级。
- 独立报告顶层 incomplete 仅在 decision 为 error 时可以非空，且只记工具失败。不得写入尚未读完的 path。不将不存在的 MDF 交付材料列为缺项。
- 未审查不是合法 decision。diff 体积、path 数量、任务大小与派发失败都不得作为 incomplete 或 needs-review。
- 按 plan_mode 核验 shard_reports 与 boundary_review，汇总 findings 不得遗漏或改写。不设 CI Owner 裁定层。

离线 review-report-check 接收纯报告或外部 envelope，不调用 reviewer，也不授予执行权限。
type 必须是 result，subtype 必须是 success，is_error 仅可省略或为布尔 false。

- result 必须是字符串，解析为单一完整 JSON object，内外均拒绝重复键。解包后按对应 schema 和冻结 context 验收，不修补。
- 原生子回执只交无外壳对象。2A 保留 packet_sha256，2B 禁带 packet_sha256 和 page_index。
  主会话按[分片协议](code-review-sharding.md)验真并另存本地绑定。禁止前后缀、进度文字与代码围栏。

## Findings 与裁定

本节只约束步骤 3 与 CI owner 的裁定。`--read-only` 不进入本节。未审查不得写成 needs-review。

1. reviewer 返回 id、path、line、priority、trigger、impact、evidence。
2. CI owner 汇总去重，逐项说明 accepted、rejected 或 needs-review 的证据和理由。
3. 需要新增复现 test、修改实现或无法核实的项交回开发侧 code-review intent。
4. 交回开发侧时沿用原优先级；复现、降级与最终修复按原 intent，不伪造运行结果。

| decision | 含义 |
| --- | --- |
| pass | 全部审查完整，已完成裁定，无采纳的 P0/P1 阻断项 |
| changes_requested | 存在已核实采纳的问题，等待开发侧处理 |
| needs-review | 已审项缺证据或需要人工决定。覆盖未完不是此结论 |
| error | reviewer、工具或报告处理失败 |

- CI owner 不按票数裁定；未完成裁定或等待复现不得 approve/merge。
- priority 为 0–3。P0/P1 阻断自动批准，其他采纳项可作建议。
- 增量报告逐项复核旧 finding：resolved、reopened 或 not_applicable，并给证据。
  untouched_path 为真时，关闭问题须定位本轮实际修复。文本证据指向同一变化路径，已有因果锚点时须匹配对应路径或边。
- reopened 旧项由路由槽在 findings 保留原 ID、完整证据与原级别，禁止 pass。
- findings 可交回开发侧；范围、规则与份数符合原 intent 才可复用独立报告。
- CI 报告保存 SHA；交付终稿正文继续无 SHA，不互相覆盖。父 PR 返工备注按 code-review 的 Record 条款保留。
- 每轮报告保留固定 delivery_base；增量仅推进 review_base/head，首次 release 的后续轮也不能改变交付基线。

## 输出与执行器

本节只约束项目 CI controller 的启动方式。`code-review` 命令按「派发」执行；启动不了 reviewer 时由主 Agent 审查，不得未审完结束。

- schema 见 [CI 报告 schema](../assets/templates/ci-review-report.schema.json)。
- 交付 controller 先执行 `review-context --output-file`，再按计划独立启动 2A 和适用的 2B。
- controller 保留回执并装配最终报告。CI Owner 仅返回 decision、incomplete、adjudications。
- 直接执行仅支持 Codex CLI 的只读 `codex exec`。主会话的原生 subagent 不限制厂商或模型。
- controller 执行 `review-report-check`，并核对 checkout、Git diff 及实际 head 未越界变化。
- 格式通过只表示协议完整；平台动作还须核对当前 head、规则、测试与项目 policy。
- approve、request changes、merge、notify 由后续持有平台凭据的步骤执行。
- 完整接入见 [CI 接入](ci-review.md)。

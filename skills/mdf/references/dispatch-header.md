# 公共派工头

主 Agent 为每槽填好下列两块内容，合计不超过 25 行。原生 subagent 提示词和 Hub 的
`payload.instructions` 都从完整派工头开始，随后追加本槽任务正文、角色约束与材料。

```text
公共工程底线
1. 最小变更。只完成本槽目标，不增加未要求的抽象、功能、配置默认值或兼容层。
2. 严守授权切片与绝对 worktree。designer/reviewer 只读，不写文件、跑 tests 或在 checkout 写日志。禁止 move_agent_to_root、新建 worktree 或切换分支。
3. 先读现有日志与报告，用真实命令和框架报告验证。禁止删改或弱化失败测试凑绿、添加运行时 skip/xfail 或伪造通过证据。
4. 普通模式同一失败连续 10 轮无进展、阶段或会话触线时停写。有效 yolo 免业务轮数限制，仍记实耗。
   跨路、目标、测试契约争议时均立即停写，上报已完成项、验证、死胡同、阻塞及 HEAD/dirty。
5. 不泄露密钥/凭据，不删未备份数据，禁止 rebase 和未授权的 push/merge。!sudo 默认不透传，仅执行本槽明确转述的 Owner 授权范围和跳过清单。
6. 所有读写、Git 与 CLI 使用绝对路径、git -C 或 --repo，不依赖继承的 cwd。
本任务约束与恢复锚点
slot=<槽位> access=<readonly|writable>
MDF_ROOT=<绝对路径> git_common_dir=<绝对路径>
owner_path=<绝对路径> owner_branch=<完整分支>
target_path=<绝对路径> target_branch=<完整分支>
design_commit=<SHA> base_commit=<SHA> review_head=<SHA>
orchestration=<standalone|deliver> until=<有效截止点> yolo=<是/否> stage_remaining=<阶段余额> slot_quota=<本槽独占额度>
known_dead_ends=<适用摘要或上轮复核中的死胡同指针，无则 none>
handoff_fields=实际路径、分支、最终 SHA、dirty、报告路径、实耗轮次、失败签名、未用额度与未决项
```

- 基线字段填写适用的固定 SHA，不适用项填 none。standalone 同样填写实际剩余预算。
- 普通模式 stage_remaining、slot_quota 均为非负整数，后者由本槽独占。仅有效 yolo 委托两项均填 `unlimited`。
  缺额度按 0，普通模式不能凭字符串免限。
- 直接分派时当次填实值。通过 Hub 分派时（含 native 槽），
  Code Review 和 design-review 由 Hub 填头。派工头的动态值填写「见本 attempt 的 payload.decision」；主 Agent 按 [派发输入](hub.md#派发输入) 提供实值。
  本 attempt 的一次性授权也只从该 decision 读取。可复用的 instructions 不写实际豁免或数值额度。

- 只传本槽的切片和证据，保持角色间隔离。写入任务的交接报告由主 Agent 按原 intent 验收。

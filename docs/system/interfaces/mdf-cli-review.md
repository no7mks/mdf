# MDF CLI：PR mode 与 CI reviewer

本页记录确定性 CLI 的输入与副作用；语义规则见 Skill 的 PR、合并后续办和 CI 接入。

## 配置与 close-out

本节说明可选模式与 close-out 返回状态。

- manifest.closeout.mode 为 local/pr，省略为 local；pr 需 provider: github/gitlab。
- init 保留已有 closeout，check entry 报 manifest.closeout finding；schema_version 仍为 3。
- `pr --repo <repo> [--source <source>] [--pull <id>]` 创建/更新 PR，返回 waiting_for_merge 或 closed_without_merge。
- `pr-watch --repo <repo> [--source <source>] [--pull <id>] [--head <sha>]` 查询平台 PR/MR、review 与关联 CI，合并核验时 fetch 目标远端 ref。
  - 返回 `merged`、`closed_without_merge`、`changes_requested`、`ci_failed`、`merge_conflict` 或 `comments_updated`，附平台快照。
  - `--head` 固定已确认的完整源 SHA。省略时沿用同一等待中已核实的显式 H，或重核本地来源。
    仅有平台 head 时可以监控，不能据此确认合入。轮询期间 head 变化返回 `pull_state_changed`。
  - H 未达且 open 时，comments 返回未处理的评论版本、作者和链接。
    Agent 判断后逐项传 `--handled-comment <version>` 续办；同一评论编辑后再次返回。
  - head 变化立即停止，不混用评论快照。
  - 每次轮询快照写入该次 CLI 日志目录的 `polls.jsonl`。
  - `--timeout` 指定总秒数（默认 3600）。中断续接保留原截止时间，到期返回 `wait_timeout`，用户授权后用 `--renew` 续等。
  - `comments_updated` 暂停等待计时；评论处理后保留关联 CI 证据，继续使用剩余预算。
  - 连续三次查询失败返回 query_failed。恢复记录位于 Git common dir 的 mdf/pr-watch/。
  - `--origin-run <id>` 补充已确认的发起 PR/MR 或执行 merge 的 run/pipeline ID，可重复传入。允许 skipped 或 neutral 时使用 `--allow-skipped`。
  - `--handled-review <id>` 可重复传入已完成返工的 `change_requests` ID。平台 review 状态仍保留在快照。
  - merged 表示已核实的 H 从新鲜远端 target 可达，可交接 publish 或 close-out。
  核验实际 merged 后返回 completed=true、status=merged；Gitflow 发布交付的 next_intent 为 publish，其余为 close-out。
- `finish-gitflow --repo <repo> [--source <source>] [--pull <id>]` 在 pr 模式支持所有交付 kind 的恢复。
- [PR 的合并核验](../../../skills/mdf/references/pr.md#并行-pr-的合并核验)保留平台态，无法证明真实 M 时 merge_commit 为 null。
  - 缺少独立来源报 missing_source_anchor。平台声称合并但确认 H 未达时报 head_not_in_target。
  - 后续失败 details 保留合入结果、blocked_stage、completed_actions 与剩余操作。
- 返回 mode、completed、status、pull_request、merge_commit、backmerge、tag、deleted、remote_deleted 与工作区路径。
- finish-gitflow 仅续办 merged 后的操作；未 merged 返回 pr_not_merged，不创建/更新 PR。
- waiting_for_merge、closed_without_merge、published_pending_backmerge 都是各自 operation 的 completed=false。
- gitflow 发布后以固定 merge commit no-ff 回合并直接 push develop；不创建回合 PR/MR。
- github-flow release 的 tag 由前置 publish 创建并推送，指向固定 `release_head`；close-out 核验 tag 与主线合入结果。
  冲突或 push 未完成时保留 backmerge worktree；push 失败详情见 backmerge.push_error。
- finish-gitflow 的 completed=true 后才能报告交付完成；正常等待退出 0，不重复创建远端对象。
- source 清理再次检查 worktree 占用，并以已确认 head 原子删除 ref；并发前进时拒绝删除，保留分支配置。
- PR mode 先以显式 expected SHA lease 删除 origin 的原 source，确认缺失后才清理本地 source；remote_deleted 为独立 bool。
  远端失败时保留本地 branch/worktree；不删除 trunk 或 tag。
- 清理重试直接查询远端 ref。已缺失即继续；已变更的 SHA 保留现场。
- 发布重试核对实际 tag 及 develop 的回合拓扑。
- 多个同源 PR/MR 需要显式传 `--pull <id>`。平台的 source、target 和 head 必须与操作相符。
- 涉及共享工作区或 ref 的写入持有 Git common dir 的 OS lock。并发返回 `finish_busy`，进程退出自动释放。
- PR mode 的 release/hotfix 候选材料已进入版本目录时，delivery 与 verify branch 在该目录读写，不复制回 unreleased。
- PR mode 可能提交候选 PRP 状态、push 源分支、创建 PR/MR、tag 与回合 develop。
- local 模式的原本地收口和发版语义保留。

## 检查命令

本节列出只读业务检查；CLI 的运行日志仍按统一约定落盘。

| 命令 | 参数 | 输出与失败语义 |
| --- | --- | --- |
| audit-push | --repo --branch --before --after；可选 --evidence-file 或 --collect-evidence | result.verdict 为 pass/violation/needs-review，退出 0 不代表合规 |
| review-context | --repo --source --head --policy-ref；可选 --review-base --previous-report --output-file | 指定文件时落盘完整上下文，仅输出摘要 |
| review-report-check | --context-file --report-file | 通过返回 result.valid 和规范化 report；坏格式或不完整契约非零 |
| review-prepare | --repo；可选 --against --initial-base --force --single-incremental --no-capacity-guard --paths-file | 固定范围与计划 |
| review-recovery | --repo，可选 --event-file | 查询现场或登记必带布尔值 `yolo` 的[恢复事件](../../../skills/mdf/references/code-review-repair.md#恢复与独立补审) |
| review-packet | --repo --output-dir；可选 --stage shards、boundary、adjudicate、verify、recheck-next 或 recheck；可选 --verify-recheck | 真实派发落盘，验父后 skip 直接返回依据 |
| review-record | --repo --against --head；记录须 --run-dir，可选 --initial-base。失效用 --failed | 完整审查后记录 clean HEAD。--failed 使同内容旧记录失效 |

- audit-push 从 `before` 读取 workflow。gitflow 接受 trunk 与 develop；github-flow 接受 trunk 与 `support/*`。
  - `support/*` 合入 trunk 为 `support_merge_forbidden`。默认离线，显式 collect-evidence 才访问平台。
  - 切换 PR/MR 的审计见 [Workflow 切换](../../../skills/mdf/references/workflow/switch.md#首次-push-审计)。
- github-flow support 的本地 merge 由版本材料、交付身份、双亲和最终 tree 验证。
  首次 push 的 `before` 为全零时，从已验证的 `delivery.start_commit` 起审计。
- evidence 文件由可信 CI controller 提供，sources 需能验证为 origin 历史，PR 证明匹配实际双亲。
- review-context 的 --against <commit> 选择独立只读模式，不接受 source/head/policy-ref。
  - mode=against，要求 worktree clean；直接比较指定历史版本与当前 HEAD，不计算 merge-base。
  - 不接受 review-base/previous-report；不生成 target_diff/target_paths。
  - 强制 paths 仅含 sourceset ∩ ¬module-ignore 的实现变更；文档与交付材料不进覆盖清单。
  - 使用 against-review-report.schema.json，绑定 against、head、规则与 context 指纹。
- 以下 delivery、回合与 release 规则仅用于未传 against 的交付模式。
- review-context 支持 detached checkout，从已提交 delivery.json 冻结 roster 与基线。
- 回合 source 从发布 tag 和 no-ff 双亲恢复上下文，kind 为 backmerge；publication 包含固定发布提交与原 source。
- release 首轮使用 policy_ref 的上一正式发布 tag，首次无版本需显式 --review-base。
- report-check 直接校验完整报告 JSON；不会修补不符合 schema 的模型文本。
- report-check 不是语义裁定，也不是交付 gate；不写 objectives 或 code-review.md。
- review-prepare 有 clear commit 时比较两端，无需 ancestor。正常左端点为交付 start_commit；
  release 用上一正式发布；非交付分支传 `--against`，首次 release 可传 `--initial-base`。
- `net_increment` 是实际审查范围；`--force` 使用正常左端点。dirty 仍读取 clear commit，
  输出暂存、未暂存和未跟踪改动的审查范围，此时 `skip_review` 为 false。
- `size.reviewers` 取 plan.slots 长度。载荷、只读目录与收口覆盖门见[审查分片](../../../skills/mdf/references/code-review-sharding.md)。
- 本实例有适用父轮时 review-prepare 只供预览。普通增量优先以本实例已验端点为准。按[分片规则](../../../skills/mdf/references/code-review-sharding.md)验父后再判 skip。
- 完整交付非 skip 首轮和增量都需要 --run-dir。缺 run、父链断开或缺必需回执均拒录。局部轮、skip 和 dirty 起审不记录。
- adjudicate 用 --adjudications-file 接收仓外裁定，追加到本层 adjudications.json。
  原请求重传只读返回。详见[本层裁定](../../../skills/mdf/references/code-review-repair.md#本层裁定)。
- review-packet 的 shards 接受 --context-file 或 prepare 参数。boundary 从同一目录重算。合流 --paths-file 只传原样 plan.review。
  - detached HEAD 可用 --against 独立打包。Hub 派发仍要求实际工作分支。
  - `--verify-recheck` 只用于本地 shards，且须同时 `--single-incremental --against`。从末次已验目录的空 next 派发 Verify Recheck。
  - 分段派发返回 `result.recheck`。主 Agent 用 `--stage recheck-next --repo <repo> --output-dir <层目录>` 逐段推进。
    返回 root、layer、left、head、total、index、run_dir、action。完成推进仍须单独验收。见[逐段复审](../../../skills/mdf/references/code-review.md#逐段复审)。
  - `--stage recheck` 只接受 --repo 与这次 Recheck 根 --output-dir，成功追加验收链接，不更新完整指针或 clear。
  - verify 只接受 --repo 和合流根 --output-dir，写 verification.json。返回 valid、base、review_head、checked_head、
    plan_sha256、history_verified 和 receipts_sha256。不更新 clear。
  - 已绑定的 catch-up 与 incremental-integration 在 --complete 时复验全链。详见[合流验收](../../../skills/mdf/references/code-review-sharding.md#合流派发与验收)。
- 仅本地有账本且未传 context 的 next、repair 和正式冻结合流按[派发响应](../../../skills/mdf/references/code-review-sharding.md#派发响应)分流。
  包括误用 next 的显式 against 和人工合流基线的新目录。其他请求不要求 `skip_review`。
  - 核对 ok、operation 与 stage 后先读严格布尔 `result.skip_review`。缺失、错型或矛盾时停止。
  - false 时仅返回 stage、output_dir、skip_review、files、plan_sha256、snapshot_digest。此时才读取 plan.json 和验收。
  - true 时 files 为空，output_dir 只回显绝对位置。直接读 result 同级展开的完整 record，不派工或验收。
    包括 plan、left、head、rules_sha256、dirty、delivery、parent、request、prior_clear、review_snapshot、context_file 和 context_sha256。
    完整请求另含 target_ref_oids 和 complete_history。轮号与历史只描述这次输入。
  - parent 取完整指针、含 link 的 Recheck 父、已验合流父或人工基线的 null。
    分别核对父回执、合流末层计划和冻结前缀摘要。Recheck 端点读 link.checked_head，合流端点读 verification.checked_head。
- 长期回看请保存 stdout。standalone 日志写入 MDF_LOG_DIR 或默认 ~/.mdf/logs/，保留 7 天。成功响应不附日志路径。
  现场变化后重跑无法证明原结论。skip 不另存预览，仍保留正常日志和锁。
- review-record 接受合法交付基线的完整审查或规则未变时的完整 clear 增量；不合法 `--against`、
  规则变更后的旧 clear、dirty、HEAD 不一致或并发 clear 更新均返回 `recorded: false` 及 `reason`。
  - --failed 分别核对共享 clear 和本实例指针。审查范围内的代码和规则均未变化时，即使只追加过材料，也撤销对应记录。
  - 其他 worktree 推进 clear 不影响已固定端点的合流和修复轮续办。

## 接入与运行证据

本节路由到安装后的接入入口。

- [PR](../../../skills/mdf/references/pr.md)：提交、等待与修复。
- [合并后续办](../../../skills/mdf/references/pr-close-out.md)：发布、恢复与白名单。
- [共用 Review 协议](../../../skills/mdf/references/reviewer-protocol.md)：只读 reviewers 和 owner 裁定。
- [CI 接入](../../../skills/mdf/references/ci-review.md)：Codex CLI、workflow、报告和平台发布示例。

## Develop 与 Trunk 接管

`mdf.py trunk-pr --repo <root> [--slug <slug>]` 仅用于 github-flow + PR mode，接管后将本地 trunk 对齐 `origin/<trunk>`。
返回 `kind`、`source` 与 `worktree`。对齐后重试返回 `no_pending_commits`。见 [trunk-pr 契约](../../../skills/mdf/references/trunk-pr.md)。


`mdf.py dev-pr --repo <root> [--slug <slug>]` 仅准备本地现场：fetch、保全 develop HEAD
到 adhoc worktree、reset develop 到固定 origin/develop。返回 source、worktree 与 next_intent。
sync 的 `dev_pr_required` 委托同一 intent。续办使用返回的 `source` 与实际平台状态。
项目 trivial 路径覆盖见 [dev-pr 契约](../../../skills/mdf/references/dev-pr.md)。

## 审查范围

code-review against 要求 clean；fact audit against / `--scope branch` 比较基线与当前工作区（可 dirty），
`--quick` 只跳过 LLM。强制覆盖实现变更（sourceset ∩ ¬ignore）。

- code-review：实现变更与 sourceset 求交后再排除 module ignore；未归属实现不进入 paths、diff 或覆盖检查。
- 重叠归属须所有 owner 均忽略才排除；删除和 rename 的新旧路径分别判定。
- code-review 不把项目文档和交付材料列入强制 paths；reviewer 可读但不纳入覆盖校验。
- against code-review：worktree 必须 clean；规则、AGENTS、manifest、modules 从当前 HEAD 读取；context 绑定 against 与 head SHA。
- fact audit against / branch：比较 against → 当前工作区；`worktree_sha256` 为工作区树指纹；仓外 snapshot 不改原仓库。

### Release 集成审查

- github-flow 发布后，review-context 继续使用原 release 分支与其材料。
- delivery_base 为已发布 final tag 的 commit，审查覆盖发布后在原分支完成的 target 集成增量。
- incremental-integration、smart verify 和增量报告均在原工作分支执行与提交。

## 本地交付材料

- 正式 branch Fact 的两条命令共用 `--delivery-materials`。校验可重复传 `--material-basis`，见[交付取证](../../../skills/mdf/references/fact-audit-delivery.md#交付材料取证)。
- Git common dir 下 `mdf/review-materials/<实例摘要>` 保存 originals、records、pending 和 index.json。
  独立 against 与 quick 不发布证明。原件或索引缺失先恢复对应记录。
- 合流首次冻结保存 material_refs、material_refs_sha256 和 material_proofs。重验从原件复核，不在合回后补写。

---
category: Fixed
---

- `rfc`（`inspect`、`--record-review`、`--publish-round`）统一由 `EvaluateRFCProgress` 在 `data.progress` 返回缺失名单、`next_step` 与不带授权的 `followup_args`/`followup_command`（`dispatch_hint` 仅在 `inspect` 缺票与 `--publish-round` 升版后返回），不再平行返回两套结构；`--finalize` 共用同版全票且已完成本轮回填的判定并保留独立授权门禁。
- 显式 `--reviewers` 贯通 `inspect`、`--record-review`、`--publish-round`、`--finalize` 与全部分支的 `followup_args`，同版名单实质变化先令旧回填失效并按新名单过滤旧票后再判缺票/回填/授权（`inspect` 保持只读）。
- 沿用既有 `RFCStaging.PublishedRound` 字段（不新增 `PublishedDigest` 或状态文件）：实质改票、意见变更或预期名单变化立即使旧回填失效，同内容重交不重复计数且不重复发布，升版与正文实质修改清票重审；针对既有快照可见的同版正文实质漂移（与 `--revise-body` 共用 `strings.TrimSpace` 比较口径，首尾空白不误阻断，内部空白与实改仍阻断），`inspect`/`--record-review`/`--publish-round`/`--finalize` 统一阻断并提示先核实升为 `[RFC v<N+1>]` 或还原正文，杜绝同版重录静默吞掉差异。
- 公开写入路径（`rfc --publish-round` 评论与改稿正文、远端 `jot` 与 `jot promote` 标题/正文及 `--dry-run` 预览；不动私有 `jot --local`）统一复用 `SanitizePublicText`：补齐 GitLab token、`PRIVATE-TOKEN`/`JOB-TOKEN`、`Authorization` 与独立 `Bearer`/`Basic` 凭据（含引号/反引号及 JSON 键值对）及 URL 内嵌凭据脱敏，修复路径正则吞闭合反引号与误伤 URL/API 中间段（如 `https://example.test/home/guide`、`GET /api/v1/home/feed`）以及认证值吞掉中文意见的问题，并说明公开前仍须人工复核；缺少平台上下文的 6 处工作项入口统一提示 GitHub/GitLab/飞书与真实本地替代；精简 `skills/mdf/SKILL.md` 的 RFC 重复计票说明。（#179）

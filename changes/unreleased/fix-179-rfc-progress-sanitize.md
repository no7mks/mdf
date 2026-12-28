---
category: Fixed
---

- `rfc`（`inspect`、`--record-review`、`--publish-round`）统一由 `EvaluateRFCProgress` 在 `data.progress` 返回缺失名单、`next_step` 与不带授权的 `followup_args`/`followup_command`（仅缺票时附只读 `dispatch_hint`），不再平行返回两套结构；`--finalize` 共用同版全票且已完成本轮回填的判定并保留独立授权门禁。
- 沿用既有 `RFCStaging.PublishedRound` 字段（不新增 `PublishedDigest` 或状态文件）：实质改票、意见变更或预期名单变化立即使旧回填失效，同内容重交不重复计数且不重复发布，升版与正文实质修改清票重审。
- 公开写入路径（`rfc --publish-round` 评论与改稿正文、远端 `jot` 与 `jot promote` 标题/正文及 `--dry-run` 预览；不动私有 `jot --local`）统一复用 `SanitizePublicText`：补齐 GitLab token、`PRIVATE-TOKEN`/`JOB-TOKEN`、`Authorization` 与独立 `Bearer`/`Basic` 凭据及 URL 内嵌凭据脱敏，修复行内代码反引号被吞问题并保留正常 Markdown、API 路径与普通英文词，并说明公开前仍须人工复核；缺少平台上下文的 6 处工作项入口统一提示 GitHub/GitLab/飞书与真实本地替代；精简 `skills/mdf/SKILL.md` 的 RFC 重复计票说明。（#179）

---
category: Fixed
---

- 部分交付（`--partial` 与 `binding.Partial`）按实际 Git 平台（含未绑单、跨单引用及飞书工作项配 GitHub/GitLab Forge）在 `git push`/平台写入前拦截最终 PR 标题/正文、合并消息及已有打开 PR 生效文案中的同仓自动关单指令（含 GitLab 默认关单动词全形态、`issue(s)`、连续多引用与 `/-/work_items/` URL）；`pr`/`merge`/`deliver` 在发现已有匹配 open PR 时于 `git fetch` 前拦截（`deliver` 在 tracking ref 落后时亦延后 tip-advance fetch 至校验通过）；单次 `pr --partial` 贯穿内嵌/后续 `pr watch` 与待确认 `merge`/`close-out`；已合入 PR 保留短路放行。
- `pr watch` 输出活跃 `CHANGES_REQUESTED` 的 `active_review_ids` 并新增 `--handled-review <id>` 与 `--partial`：已处理 ID 仅抑制重复交接、仍保持等待复审（绝不提前报 `checks_passed`）；提前返回（`head_changed`、stale attempt 超时、合入/关闭）未交接评论时不推进已读游标；续办 `pr watch` 锁定当前观测 `--head`。
- 复用 `dist.FormatFollowupCommand` 拆分输出：`followup_args`/`followup_command` 仅放可安全重放的只读/续办命令，`confirmation_args`/`confirmation_command` 单列需用户确认的写动作（`pr`/`merge`/`publish`/`close-out`/`consolidate`，`merge` 保留 `--into <base>`，均绝不自动带入 `--yolo`/`--sudo`/`--owner-confirmed`）；`local` 仓或仓外运行 `pr watch` 时省略不可合法执行的远端写命令并改返 `target_note`，终态可为空。同步更新 `skills/mdf/SKILL.md` 与 `docs/system/overview.md`。（#182）

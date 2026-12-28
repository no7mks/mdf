---
category: Fixed
---

- 部分交付（`--partial`）在 `git fetch`/`git push`/平台写入前，按实际 Git 平台（含未绑单、跨单引用及飞书工作项配 GitHub/GitLab Forge）检测最终 PR 标题/正文、合并消息及已有打开 PR 生效文案中的同仓自动关单指令（含 `#N`、`slug#N`、`implements` 与同仓完整 Issue URL）；旧 PR 仍含关单指令时即使拟写文案已改为 `Ref` 也先阻断并提示单独修正后再原位续办，已合入 PR 仍保留短路放行。
- `pr watch` 输出活跃 `CHANGES_REQUESTED` 的 `active_review_ids` 并新增可重复 `--handled-review <id>` 参数：已处理 ID 仅抑制重复交接、仍保持等待复审（绝不提前报 `checks_passed`），新评论、新 `CHANGES_REQUESTED`、CI 失败、冲突、合入、关闭与最终 `APPROVED` 照常响应；无新增持久化账本。
- `next`、`deliver`、`pr watch`（含 `pr` 内嵌盯盘）停靠时复用 `dist.FormatFollowupCommand` 输出转义完备的 `followup_args`/`followup_command`（保留 `repo`/`PR`/`head` 及游标，绝不自动带入 `--yolo`/`--sudo`/`--owner-confirmed`，`local` 仓不生成 `--pr`/`--repo`），同步更新 `skills/mdf/SKILL.md` 与 `docs/system/overview.md`。（#182）

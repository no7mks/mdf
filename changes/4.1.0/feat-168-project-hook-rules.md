---
category: Added
issues:
  - "#168"
summary: 支持项目级 `hooks.post_start` 与 `hooks.pre_finish` 被动规则提示、v3 `manifest.hooks` 迁移与无状态 `--pre-finish-handled` 收尾续办
---

- Repo-Scope `.mdf/config.yaml` 新增可选 `hooks.post_start` 与 `hooks.pre_finish`（仓内常规规则文件路径），`internal/check` 校验缺失/删除与非常规文件。
- `internal/importv3` 仅迁移有效 `type: rule` 的 `post-start`/`post-gitflow-start` 与 `pre-finish`/`pre-gitflow-finish`，冲突别名、缺失/目录路径、`type: command`、标量值、未知键与 `rule` 混带 `command` 均明确披露在 `unmapped_items` 而不写入配置。
- `start`（含带单号与 `--support`）、`start release` 与实际建树的 `fix` 在新建成功后通过 `dispatch_hint` 返回 `post_start` 规则路径与源/目标 worktree 绝对路径（`fix` 在委派 `deliver` 前交接并保树；`to` 与原位恢复不触发）。
- `internal/route` 新增 `StagePreFinish`（位于 `code-review` 后、`fact` 前）；有业务改动且未合入时，即使 `fact` 为空或 `--yolo`，`next`/`deliver` 与直调 `pr`/`merge`/`publish` 也在写前停靠 `awaiting_agent` 并输出携带 `--pre-finish-handled` 的 `followup_args`/`followup_command`（无状态，不写回执、不跳检查/授权、不跨交付继承；`status` 只读不消耗）。

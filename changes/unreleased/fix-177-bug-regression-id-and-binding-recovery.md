---
category: Fixed
issues:
  - "#177"
---

- 统一 Bug 必测项可逆编解码（简单 ID 沿用裸格式，含空白/逗号/分号/引号/反斜杠使用双引号转义）：`importv3` 导入 `active`/`restored` 必测时保留 `file::test_id` 文件/包身份并无损写出（`removed` 仅留恢复提示），正文解析跳过 fenced code block、保留合法旧列表并对截断或歧义历史行返回 `ERR_WORKITEM_BLOCKED` 且原样指出冲突行；`verify` 补齐 `.go` 文件→包目录映射、非 Go `file`（含 `<testsuite file>` 继承）与 pytest 点分 `classname` 匹配，缺元信息裸名标为 `unconfirmed` 拒绝放行，错误与恢复提示直接输出完整可执行的 `mdf verify --no-cache --require-test ...` 参数。
- 修复本地交付绑定（`<slug>.json`）缺失时写前 Forge 回读失败或 `SyncState != synced` 被静默跳过的问题：仅在已识别唯一关联且需要 Forge 回读时 fail-closed 返回 `ERR_WORKITEM_BLOCKED` 并给出原位重试与 `mdf fix` 恢复命令，不影响已确认无必测、未关联普通交付、纯离线与远端已合入零重跑终局。
- 支持自定义交付分支按当前非 unborn `HEAD` 提交唯一引用原位恢复 `mdf fix` 绑定（含裸 `mdf fix` 缺失绑定时），多候选拒绝猜测且保持零副作用，并将 `ValidateStartReadiness` 校验移至 `ParseBugRegressionSpecs` 之前以确保受阻/非 Bug 错误码准确。

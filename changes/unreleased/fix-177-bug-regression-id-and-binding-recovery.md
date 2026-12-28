---
category: Fixed
issues:
  - "#177"
---

- 统一 Bug 必测项可逆编解码（简单 ID 沿用裸格式，含空白/逗号/分号/引号/反斜杠或括号失衡如 `test_ip[[]` 使用双引号转义）：`importv3` 从真实 Git 提交与工作树一并加载根 `go.mod`，导入 `active`/`restored` 必测时保留 `file::test_id` 身份（仅消去确定相同的 `.go` 文件或 `go.mod` 同包全限定/点号重复前缀；对已确认同目录的相对 `<dir>::` 前缀替换为规范文件限定并保留后续字面 `::`，不做目录后缀猜测，保留冲突与字面 `::`；`removed` 仅留恢复提示），正文解析跳过 fenced code block、保留合法旧列表并对历史未转义截断或歧义行返回 `ERR_WORKITEM_BLOCKED` 原样列出冲突行；错误摘要仅列缺口，而 CLI 输出的 `mdf verify --no-cache --require-test ...` 恢复命令携带完整必测集合避免交替缺项。
- `verify` 补齐文件限定匹配（含 `/` 且扩展名非纯数字/版本后缀的路径，以及仓内存在或 runner 给出精确 `file` 证据的根文件均按文件处理；点分 `classname` 保持精确匹配不被截短；优先原样 `name` + 精确 `file`/点分 `classname`，仅在 `[` 之前的 `::` 且带明确匹配 `classname` 时允许 `class::method` 组合，缺类证据或短 `classname` 标 `unconfirmed`）：带目录的 `testsuite.file` 不再被裸 `testcase.file` 遮蔽，强包路径（全限定/带目录相对路径/带目录文件）在模块级校验与整仓归属（`junitCaseOwnerModule`）中均优先于短 `package`/短 `classname`；已确认的 Go 全限定与点号包目标同样复用强包身份判定，不再从无文件的歧义短 `classname` 推导完整 import path（保留 `#170` 显式相对 `package` 合法恢复），并复用 `longestModuleMatch` 在所有匹配分支（含完整 node ID 提前命中前）拒绝把已明确归属其他模块的文件计入当前模块（未知归属不额外设卡）。
- 修复本地交付绑定（`<slug>.json`）缺失时写前 Forge 回读失败或 `SyncState != synced` 被静默跳过的问题：仅在已识别唯一关联且需要 Forge 回读时 fail-closed 返回 `ERR_WORKITEM_BLOCKED`（读错/未同步附 `mdf fix` 恢复命令，正文损坏直接返回指向原行的错误），不影响已确认无必测、未关联普通交付、纯离线与远端已合入零重跑终局；裸 `mdf fix` 复用交付流的已合入短路（无 client 或唯一引用照常完成远端 Git/PR 确认，仅在多候选拒绝恢复前延后无关 `git fetch`），再在未合入分支按唯一引用原位恢复，多候选拒绝猜测且零副作用，`ValidateStartReadiness` 校验前移至 `ParseBugRegressionSpecs` 之前。

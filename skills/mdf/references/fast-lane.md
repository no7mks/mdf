# Fast lane

树形：not-tree。每个子命令从当前 Git 对象核对适用条件。

## 工作流（唯一执行契约）

| # | 步骤 | 类型 | 做什么 | 证据 | 通过 → | 失败/缺失 → |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 选择操作 | 约束 | 确认目标、source 及子命令 | 分支、已确认工作内容 | 2 | 明确缺项 |
| 2 | 运行 CLI | 脚本 | 执行对应的 fast-lane 子命令 | 固定提交、裁定和报告 | 按返回状态续办 | 按原因修复或升舱 |

使用 `python3 -B "$MDF_ROOT/scripts/mdf.py" fast-lane <操作> --repo "$REPO_ROOT"`。

| 操作 | 调用参数 | 结果 |
| --- | --- | --- |
| `classify` | `--policy-ref <目标提交> --head <候选> [--source <分支>]` | 返回 `maint`、`code` 或 `standard` 及原因。分级只读 Git 对象和目标策略。 |
| `start` | `--slug <slug>` | 从集成目标建立 `fast/<slug>` 与独立 worktree。 |
| `check` | 在已提交的源 worktree 运行 | 对归属 module 及其下游执行 lint、build、quick，并运行 closeout branch check。 |
| `finish` | `[--message <Conventional Commit>] [--backend codex]` | 核验历史、整理未共享段、验证和轻审后，local 用 no-ff 合入，PR mode 创建或更新原 PR。 |
| `promote` | `--work <工作描述>` | 在原 fast 分支建立标准 adhoc 账本；沿用已有工作和 PR，继续 adhoc 各项检查。 |

finish 只接受一次 --backend codex，省略时也使用 codex。其他值在取锁、续办和复用前报 unsupported_reviewer_backend。
有效 pass 仍可复用。需要调用时只在 policy_ref 临时 worktree 轻审完整 diff 一次，不可用时停止。

- Cursor-only 项目需要 Tier 1 轻审时，先配置 Codex，再执行 `/mdf fast-lane finish --backend codex`。
- 符合条件的 clean fast/<slug> 可主动执行 `/mdf fast-lane promote --work <工作描述>`。保留已有 PR，走标准 adhoc 检查。
  其他分支使用既有标准入口。升舱仍须审查，项目 CI 的 [runner 依赖](ci-review.md#切换-runner) 不变。

### 分级与边界

- Tier 0 适用于 github-flow PR mode 的薄入口升级和根 `.gitignore` 托管段。由 [trunk-pr](trunk-pr.md) 接管。
  入口与托管行可分笔提交。每笔 ignore 改动按对应入口修订核验，最终候选须包含完整托管段。
- Tier 1 接受单模块内部改动，须逐笔核对全部 source commits。每条源码路径有唯一且相同的 module，允许伴随更新证据锁。
  - policy_ref 的 contracts 命中历史路径时返回 `fast_lane_contract_touched`。逐笔历史或净 diff 改变、破坏精细锚点时返回 `fast_lane_anchor_changed`。
  - 私有改动保留契约与锚点指纹时无需盖章。仍有 content 文件或祖先目录引用时，closeout 要求复核锁或升舱。
- Tier 2 采用标准交付。feature、bugfix、release、hotfix、角色分支与已有交付材料优先按原契约续办。
- 轻审核对可观察行为、公共接口、权限与计费、数据与迁移、跨 module 契约。发现变化时执行 `promote`。
- 依赖清单、验证配置、指令文件、事实页、模板和高敏路径进入标准流程。路径集与行数护栏从目标提交的 `fast_lane` 读取。
  可用 `enabled: false` 禁用，或用 `deny_paths` 追加禁区。默认护栏为 5 个文件、150 行。
- 已存在 PR 时先核实 H 从新鲜远端 target 可达。已达即停止续推，不重跑轻审或将合入当作目标侧审计通过。
- `finish` 保留已共享提交及双亲 merge。验证保存在 `.mdf/reports/fast-lane/`。轻审收据存放于 Git common dir 的 `mdf/fast-lane/`。
- 合回 target 产生冲突时，解决并提交后重跑 `finish`。它以实际合回的 target 为基线核算净改动，并对解决后的 head 验证和轻审。
- 测试输入与审查规则分别计算指纹。目标只有无关文档变化时可复用证据，测试、fixture 或生效规则变化时重做对应检查。
- 轻审没有[标准分片保护](code-review-sharding.md)。放宽 max_files 或 max_lines，或宽行 diff 超出单人容量时，改走标准交付。
- PR mode 按 [CI 复核](ci-review.md) 在独立目标 checkout 重新审查。合并后执行 `$mdf close-out`。

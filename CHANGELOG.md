# 变更记录

## Unreleased

- #50 按冻结文件清单分派 2A，逐层验收。独立请求默认单槽，--max-shards 限制互斥片数。全量副本分别自检新契约与共享路径。
- **破坏性变更**。直接 reviewer 仅支持 Codex CLI。升级 MDF_REVISION 或薄入口 pin 前，先检查 workflow、变量、wrapper 和 runner。
  - 配好 Codex CLI、模型、只读权限与凭据，设置 MDF_BACKEND=codex，验证模板渲染与审查结果，再升级 pin。
    旧 workflow 不会自动改变，传 cursor 的 entry-upgrade 等维护 PR 也会失败。详见[切换顺序](skills/mdf/references/ci-review.md#切换-runner)。
  - Cursor 仍可用 /mdf code-review。Tier 1 需要轻审时配置 Codex 或按[快车道](skills/mdf/references/fast-lane.md)主动升舱。
    Cursor 仅离线入口契约回归，未实测 IDE 触发或原生 subagent。

- `code-review` 新增按模块与目录内聚的大体积增量分片审查及独立只读跨模块边界汇总（Step 2B），对齐本地、Hub、CI 与定向增量重审契约（#41）。
- 修复 Fact 指纹缓存跨提交污染、CI 分片裁剪后的报告防篡改校验及测试目录漂移问题（#40）。
- 升级离线版本说明页模板为暖纸杂志编辑风，支持深浅色切换、侧边目录与交互式验收导出。
  `release-notes.json` 的 `checklist` 升级为结构化用例，新增 `prerequisites` 与 `excluded` 区块（#39）。
- 拆分逼近行数上限的核心文档与 Hub E2E 测试，使手写文件均控制在 70% 拆分水位内（#38）。
- 治理 `smoke` 测试耗时热点（缓存 `workflow_policy`、无状态解析 Git 目录、批读对象与复用洁净仓模板），并将 `github_flow` 3 项重型矩阵归入 `release_only`（#37）。
- 明确 `deliver --yolo` 下 `verify` 失败须先核验原验收目标并穷尽保契约路径，规范委托改测裁定与 Goal 续办阻塞门槛（#36）。
- 事实页证据契约支持按公开契约面与架构拓扑校验指纹，区分模块契约面与私有实现的语义复核。
- 新增 `fast-lane` 分级免账本交付与 `reconcile` 发布对账，统一轻审合入核验、分步升级与冲突续办。
- 统一返工熔断阈值、subagent 派工约束与 `$mdf !sudo` 单次授权机制，并在帮助目录正文补充对应说明。
- 新增跨 Harness 本地 Hub 任务派发与交接（`$mdf worker`），支持启动交付时指定外部设计者、跨会话恢复与外派等待边界。
- 事实审阅引入受管复核记录（`.mdf/evidence.lock`），优化全量与双基线审计。
- 在 `github-flow` 的 PR 模式下将 `$mdf fix` 路由到 `deliver`，限制维护线 Bug 写入并补齐修复证据复验流程。
- `$mdf start` 在执行 `post-start` hook 前自动为新 worktree 补装 Core，拒绝越界薄入口并在补装失败时回滚新建维护分支。
- **破坏性变更**：将 `coverage` 并入 `smoke` 和 `release` 分级验证，并作为交付主链的可选门禁。
- `consolidate` 在锁定轮基于固定模板生成离线 HTML 版本说明页，文件名包含版本号并默认覆盖 hotfix。
- CI 模板改为从候选提交的薄入口单源读取 MDF Core 修订，并清理历史规划目录。
- 支持无 Bug ID 移植已有修复（pick），并按需在主线补建 Bug 记录。
- 交付总结改为 Markdown 格式并移除 HTML 生成逻辑。
- feature、bugfix、release、hotfix 在 consolidate 后执行全库 strict 校验，local 和 PR 交付前核对候选 HEAD。
- 新增 `check` 四档静态检查。入口仅核对控制面。历史对象及 evidence 问题由写后与收口检查报告。
- 将常用静态检查迁至 `check`。IG 保留 `validate --level strict` 与 `fact audit --against <sha> --quick`。
- 事实审阅在本轮范围内复用收口静态规则。参考型主题叶可声明 `doc_style: reference`。

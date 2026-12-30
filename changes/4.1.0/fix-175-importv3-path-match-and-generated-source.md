---
category: Fixed
issues:
  - "#175"
summary: "迁移时按 v3 字段语义分别报告路径匹配变化，复用候选索引披露不可达 generated.source，补报 logo 与 closeout.trivial_paths 并精简 SKILL.md"
---

- `mdf init --from-v3` 按真实 v3 字段语义分别对照 `contracts`（含元字符时不因同名文件短路 `literal`，复用 `factindex.MatchSegmentGlob` 转换确定的 `[!...]` 否定类；对无法由 Go 分段 glob 等价接受的模式如字面 `^`/前导 `]`/未闭合 `[`/字符组末尾 `-` 保留路径安全校验并降级为 `needs_adaptation`（`not expanded`）提示显式列举而不中断其余预览或扩大 `contracts`；字面目录不自动展开为递归前缀且不截断 glob 为父目录）、`sourceset` 与 `extra_inputs`（共用单遍解析支持 basename 匹配、仅无元字符字面目录 `/*` 复用前缀并对 `extra_inputs` 显式保留被 `scope.ExtraInputMatches` 排除的硬隔离文件如 `ops/AGENTS.md`），保留 P5 `<mid-glob>/**` 与 `#171` `docs/**/*.txt` 兼容展开并对照严格 v3 集合如实披露扩大/遗漏差异。
- 自动通配/basename 展开排除迁移自产 `.mdf/config.yaml`、受管薄入口、受管 CI 及现有配置未引用且内容等于纯模板的 `.gitignore`，保证 `extra_inputs: ["*.yaml"]` 与 `[".git*"]`（含无、空与部分模板 `.gitignore`）无手改二次重跑严格 `noop`，同时保留用户原有 `.gitignore`、显式字面量与手改保护。
- 复用预检阶段唯一候选 `factindex` 与 FA 四级有序归属（`fact.ContractModules` 与按需 `fact.BuildReachability`）核验 `contracts` 原声明模块归属（仅 Tier 4 对精确引用模块按传递依赖裁剪，区分独立非模块事实页引用与真无引用 `UNMAPPED_CONTRACT`）与 `generated.source` 可达性（按原因给出单一方向操作，目标页未引用时一并提示补齐 `tracks:`/链接并区分迁移前后顺序，不自动扩大 `contracts`）。
- 复用 `check_findings`、`warnings`（`[blocking]`/`[preexisting]`）、`unmapped_items`、`adaptation_diffs` 与 `followup_args`/`followup_command` 区分新增阻断、存量问题与未等价配置，给出源路径修正提示和可重试命令；补报旧 `manifest.logo` 与 `manifest.closeout.trivial_paths`。
- 删除 `skills/mdf/SKILL.md` SLOT 3.3 中重复的内部索引算法说明，收紧总纲迁移排障指引至 CLI 确定性输出，净减少文档字节数。

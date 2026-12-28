---
category: Fixed
issues:
  - "#175"
summary: "迁移时按 v3 字段语义分别报告路径匹配变化，复用候选索引披露不可达 generated.source，补报 logo 与 closeout.trivial_paths 并精简 SKILL.md"
---

- `mdf init --from-v3` 按真实 v3 字段语义分别对照 `contracts`（`globutil.py` 分段 `fnmatchcase`，正确处理 `[!...]` 否定类与 `[^...]` 字面 `^`，字面目录不自动展开为递归前缀且不截断 glob 为父目录）、`sourceset` 与 `extra_inputs`（`modules.py` basename 匹配、`dir/*` 等价复用目录前缀及 `*` 跨目录匹配），保留 P5 `<mid-glob>/**` 与 `#171` `docs/**/*.txt` 兼容展开并对照严格 v3 集合如实披露扩大/遗漏与未来匹配差异。
- 自动通配/basename 展开排除迁移自产 `.mdf/config.yaml`、受管薄入口与受管 CI，保证 `extra_inputs: ["*.yaml"]` 等无手改二次重跑严格 `noop`，同时保留显式字面量与手改保护。
- 复用预检阶段唯一候选 `factindex` 核验 `contracts` 原声明模块归属（含外部契约 `DocModules`/`SourceExactDocs` 防静默落给下游或 `UNMAPPED_CONTRACT`）与 `generated.source` 可达性（按缺文件、缺 `fact_roots`、已纳管缺 `tracks:`、默认排除与未纳管给出单一方向操作与迁移前后顺序，不自动扩大 `contracts`）。
- 复用 `check_findings`、`warnings`（`[blocking]`/`[preexisting]`）、`unmapped_items`、`adaptation_diffs` 与 `followup_args`/`followup_command` 区分新增阻断、存量问题与未等价配置，给出源路径修正提示和可重试命令；补报旧 `manifest.logo` 与 `manifest.closeout.trivial_paths`。
- 删除 `skills/mdf/SKILL.md` SLOT 3.3 中重复的内部索引算法说明，收紧总纲迁移排障指引至 CLI 确定性输出，净减少文档字节数。

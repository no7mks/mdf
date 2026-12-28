---
category: Fixed
---

- GitLab MR 盯盘合并可归属的 `head_pipeline`（缺失、不可归属、为 `parent_pipeline` 或存在其他 `pipeline_id` 状态时回退查 MR pipelines）与 commit statuses，避免 `head_pipeline` 或 merged-results pipeline 失败被空或源 HEAD status 掩盖；commit statuses 按 `(name, pipeline_id)` 保留独立来源并排除明确异 MR 的 `ref` 状态，仅在同 `(project, sha, source, ref)` 出现更高 ID 重试时替代旧 pipeline 及其残留状态。对直取与列表中的异 SHA 合成提交统一按有界 `parent_ids` 核对新旧归属，无法确认时显式报错（不做历史全扫）。
- 按平台识别发布工作流（GitLab 识别根 blob `.gitlab-ci.yml`，读取错误显式阻断而非当作无工作流；GitHub 行为不变），`publish` 与 `deliver --yolo` 统一透传 repo 与 provider。已解析的 GitLab 候选即使无根 `.gitlab-ci.yml` 仍查询实际检查（无根文件且确空时首轮通过；存在根文件或显式 `--require-checks` 且首查为空时继续按既有策略等待与超时，成功前零 tag 写入）。
- 注：GitLab 默认 `pipelines?sha=` 列表不含未在响应中出现的 child pipeline，本单不做额外 child 全扫。

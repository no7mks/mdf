---
category: Fixed
---

- GitLab MR 盯盘合并 `head_pipeline`（必要时回退 MR pipelines）与 commit statuses，避免 `head_pipeline` 或 merged-results pipeline 失败被空或源 HEAD status 掩盖；按 `(project, sha, source, ref)` 区分同源重试与独立来源（含 child pipeline），防止旧 HEAD、child 或无关结果覆盖当前失败。
- 按平台识别发布工作流（GitLab 识别根 `.gitlab-ci.yml`，GitHub 行为不变），`publish` 与 `deliver --yolo` 统一透传 repo 与 provider；已识别工作流的发布候选首查为空时继续按既有策略等待与超时，成功前零 tag 写入。

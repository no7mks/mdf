---
category: Fixed
---

- GitLab MR 盯盘合并可归属的 pipeline 与 commit statuses，不再让 `head_pipeline` 或 merged-results pipeline 失败被空或源 HEAD status 掩盖；独立来源的同名状态不会被相互覆盖，明确异 MR 的状态会被排除，同一普通 pipeline 的重试会替换旧残留状态。对于同一源 HEAD 的多代 merged-results/train pipeline，按 `parent_ids` 核对当前归属且仅保留最新一代，避免旧代失败否决当前成功或旧绿掩盖当前失败；无法确认归属时显式报错（不做历史全扫）。
- 按平台识别发布工作流（GitLab 识别根 blob `.gitlab-ci.yml`，GitHub 仍忽略单独存在的 `.gitlab-ci.yml`；两平台工作流读取失败均显式阻断，不再当作无工作流），`publish` 与 `deliver --yolo` 统一透传 repo 与 provider。已解析的 GitLab 候选即使无根 `.gitlab-ci.yml` 仍查询实际检查（无根文件且确空时首轮通过；存在根文件或显式 `--require-checks` 且首查为空时继续按既有策略等待与超时，成功前零 tag 写入）。
- 注：GitLab 默认 `pipelines?sha=` 列表不含未在响应中出现的 child pipeline，本单不做额外 child 全扫。

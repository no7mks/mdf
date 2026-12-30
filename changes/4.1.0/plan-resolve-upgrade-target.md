---
category: Changed
issue: "#174"
---

- `mdf init --plan`、`mdf upgrade --plan` 与显式目标的 `mdf init --from-v3` 预览集中解析唯一目标版本、轨道、候选摘要与后续执行参数（`followup_args`/`followup_command`）：发布轨未指定版本时仅读取官方 `releases/latest` 稳定版契约，自定义源缺少稳定版元数据时提示显式指定 `--version`；源码轨通过隔离裸仓只读解析 ref/`HEAD` 为唯一 40 位 commit SHA 并核验 `go.mod` module、`cmd/mdf/` 与 v4 Skill 入口（零检出、零脚本执行）。重初始化（`init --plan [--force]`）复用既有源码 pin 轨道，迁移预览按已解析目标计算 `check_full_ready` 且支持显式自定义 `--release-base-url` 同路预览，无关的 `MDF_RELEASE_BASE_URL` 环境变量不阻断推导出的源码轨预览；执行态始终使用已确认的固定目标，不重猜 `latest` 或分支 ref。同步精简 `skills/mdf/SKILL.md` 与 `README.md`，明确新版原样消费 `followup_args`（同一已核验 binary 或 `boot.sh`，不假设全局 `mdf`）、旧版显式固定版本或完整 SHA 升级，以及已有非 v3 仓接入步骤。

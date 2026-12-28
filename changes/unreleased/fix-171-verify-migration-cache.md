---
category: Fixed
---

- 拆离 `lint_cmd` 与 `build_cmd` 独立执行与判错，避免 `lint` 退出 `0` 时跳过失败构建；新增 Repo-Scope 顶层 `verification` 覆写与 `VerifyCache.Repo`，使整仓步骤仅执行一次、保留未覆写模块步骤、跨模块源码与 `extra_inputs` 变化可失效且窄诊断（`--module`）不冒充整仓通过；支持 `external_state: true` 新验证不复用旧绿灯且同一次 `deliver` 内复用刚实跑成功的本候选结果（避免循环补测），并在 `implement` 返回实跑命令与整仓覆写。
- 迁移器（`init --from-v3`）支持 `verification.smoke` 字符串与 mapping（不复制到各模块、不误读被覆写模块的 `smoke.coverage`）、保留活跃 suite `tests`/`extra_inputs`/`external_state`（隔离纯 `release.*`）、将非等价 glob 按现树展开并在 `adaptation_diffs` 披露待适配差异、确定性映射单 XML `$MDF_REPORT_DIR/*.xml` 至 `$MDF_JUNIT_XML`（包装命令不改写脚本并明示适配目标），且运行期子进程显式清除继承的 `MDF_REPORT_DIR`。（#171）

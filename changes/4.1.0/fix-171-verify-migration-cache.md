---
category: Fixed
---

- 拆离 `lint_cmd` 与 `build_cmd` 独立执行与判错，避免 `lint` 退出 `0` 时跳过失败构建；新增 Repo-Scope 顶层 `verification` 覆写与 `VerifyCache.Repo`，使整仓步骤仅执行一次、按有效步骤与阈值计算摘要、跨模块源码/覆写增删与 `extra_inputs` 变化均可失效、临时目录失败零派发且不读写仓根旧报告、窄诊断（`--module`）不授整仓绿灯、整仓失败复跑合并单次执行并覆写 `cache.Repo`（复跑通过不升绿）；必测按模块与包身份归属（不被他包同名测试冒充、派生覆盖项不遮蔽 `required_tests_unmet`）；支持 `external_state: true` 在整仓关联时于新交付（含 `next`/`deliver --once`）不复用旧绿灯且同次交付内复用刚实跑成功的本候选结果（只读 `status` 零派发）；`implement` 返回实跑命令（含 `build_cmd`/`coverage_cmd` 与整仓覆写）。
- 迁移器（`init --from-v3`）解析顶层 `verification.{lint,build}`（仅标量）与 `verification.smoke`（支持字符串与 mapping，不复制到各模块、不误读被覆写模块的 `smoke.coverage`）、保留活跃 suite `tests`/`extra_inputs`/`external_state`（隔离纯 `release.*`）、复用 `factindex.MatchSegmentGlob` 按现树展开非等价 glob（含递归 `**/*.ext`）并在 `adaptation_diffs` 披露待适配差异、确定性映射单 XML `$MDF_REPORT_DIR/*.xml` 至 `$MDF_JUNIT_XML`（包装命令不改写脚本并明示适配目标），且运行期子进程显式清除继承的 `MDF_REPORT_DIR`。（#171）

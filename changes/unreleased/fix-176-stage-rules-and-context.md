---
category: Changed
---

- 新增 Repo-Scope 可选 `design_rules`（与 `review_rules` 阶段分离，禁用 User-Scope、沿用路径防逃逸与 `check` 存在性校验）；`init --from-v3` 将 `manifest.rules.design` 与 `manifest.rules.code-review` 分别写入 `design_rules` 与 `review_rules`，不猜测或改写已迁移仓；`design_rules` 仅纳管 `ManagedPrefixes` 与 `check`，不进入 CR 规则摘要、事实审阅或默认 `verify`（显式声明为其他输入或位于业务路径仍按原作用域触发）。
- `dispatch_hint` 新增可选 `rules` 与 `trust_boundaries`：`design` / `design --review`（含 `--final`）下发按范围筛选的 `design_rules` 路径与 `trust_boundaries`（根目录 `.` 复用双向 `PathMatchesPrefix` 覆盖全部模块规则，缺文件通过 `warnings` 提示）；`cr` 首轮、增量及 R2 漂移回包从已入摘要的适用规则集合按当前增量范围裁剪，并复用同一次 `cat-file --batch` / `loadSide` 从与 `code_digest` 一致的候选视图（`H` 或 `W`）下发可读取的非二进制、未超 `2 MiB` 且与候选 OID 一致的正文（脏规则字节与 OID 失配时仅留元数据并告警；`--check` 与 R1/R3/R4 阻断仅下发元数据与路径，零额外 I/O）。
- `implement` 在 `impacted_modules` 保留单路径 `path` 并新增完整折叠排序路径列表 `paths`；`clarify` 在确认非 Git 目录且未传 `--against` 时返回 `standalone: true` 只读提示（显式传 `--against`、不存在目录或损坏 `.git` 仍报 `ERR_NOT_GIT_REPO`）。
- 精简 `skills/mdf/SKILL.md` SLOT 2 与 SLOT 3.2 重复参数/披露文案，改为引导宿主按 CLI 下发规则与范围执行语义判断。（#176）

# GLOSSARY.md

本表定义 MDF v4（Go Core）核心领域术语。

| 术语 | 定义 |
| --- | --- |
| **Trunk** | 仓库配置的主交付目标分支（如演进期的 `v4` 或正式切流后的 `master`），采用单一 GitHub Flow。 |
| **Permanent Branch** | 长期保留分支（如 `trunk`、`support/<major.minor>`），不作为临时交付分支清理。 |
| **Deploy Worktree** | 常驻于独立路径的 detached HEAD 部署工作区，重入不漂移当前部署提交与本机私有配置。 |
| **TreeView** | 由两波 `O(1)` 只读 Git 探针构造的统一内存树视图，用于表示基线 `B`、提交树 `H` 与工作树 `W`。 |
| **code_digest** | 基于业务代码与受控配置输入计算的确定性摘要，排除普通文档与薄入口维护文件。 |
| **verify_cache** | 记录各模块最近一次验证输入摘要与结果的本机缓存；缺失或失效时直接回退重算，不阻塞续办。 |
| **fact_digest** | 面向代码与事实文档双向索引范围计算的摘要，用于增量判断 `fact-audit` / `fact-update` 缺口。 |
| **Dispatch Hint** | MDF CLI 在被动输出中附带的调度提示，告知宿主 Agent 建议的角色与范围，CLI 自身永不拉起外部 Agent 进程。 |
| **Symmetric Pin** | 目标仓薄入口脚本（`boot.sh` 与 `boot.ps1` 顶部唯一锚点）与 `.mdf/config.yaml` 中 `mdf_version` / `mdf_checksums_sha256` 的对称双端校验约定：双无静默通过，有其一则双侧必须齐全、非 symlink 且逐字节匹配。 |
| **Thin Entry** | 目标业务仓 `.agents/skills/mdf/` 下受管 4 文件集合（`SKILL.md`、`agents/openai.yaml`、`boot.sh`、`boot.ps1`），冷启动先验二级 SHA-256 后激活无锁缓存槽位，不回退任意 `PATH` 版本。 |
| **ErrCode** | `internal/errcode` 定义的稳定机器错误码（如 `ERR_UNKNOWN_COMMAND`、`ERR_INVALID_USAGE`、`ERR_INTERNAL`），用于精确契约断言，拒绝弱文本匹配。 |
| **Hard Domain Isolation** | 文档与代码硬隔离原则：叙述性文档、变更记录、通用 `AGENTS.md` 与薄入口维护文件默认不触发应用测试与业务代码重审。 |
| **Empty Scope = No-op Pass** | 空集即绿灯原则：当某检查阶段算出的待检业务义务为空时，`0ms` 静默通过而不抛参错阻断。 |
| **Paired Negative Test** | `#103` 成对负例测试：同一场景内验证精确机器错误码、全目录（含 `.git/**`）零副作用快照，以及紧随其后的合法调用可正常恢复。 |

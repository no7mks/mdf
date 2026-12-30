---
category: Fixed
issues:
  - "#189"
  - "#195"
summary: "迁移 preflight 重试命令保留原始 --repo host，复用 init 续办参数主体，并复用 FA 四层契约归属判定"
---

- `mdf init --from-v3 --apply` 在 preflight 阻断返回重试命令时，保留 CLI 原始 `--repo` 参数（如 GitLab origin 下显式 `--repo github.com/o/r`）供重试照抄，未显式传入 `--repo` 时省略该参数，同时保持已解析 `RepoSlug` 用于 `RepoID` 与幂等收敛语义不变。
- `internal/importv3` 复用 `dist.BuildInitFollowupArgs` 生成续办/重试参数主体，消除重复拼接逻辑并保留固定版本、校验摘要与安全引用。
- `internal/importv3/path_match.go` 删除本地 `buildModuleReachability` 与重复的契约归属逻辑，直接复用 `fact.ContractModules` 四层归属与按需构建的 `fact.BuildReachability`，修复 `app` 依赖 `core`、`core.md` 引用 `app.md`（literal contract）时 `app` 声明误报裁剪与 `core` 声明漏报归属不一致的问题，并同步在 `.mdf/config.yaml` 声明 `importv3` 对 `fact` 的依赖。

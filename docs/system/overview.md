# MDF v4 系统架构总览

本页为维护者提供 MDF v4（Go Core）的 5 层严格无环包架构（DAG）路由与当前已落位模块索引。

## 5 层严格无环 Go 包 DAG

依存方向严格自上而下（高层仅可依赖低层，禁止逆向与循环依赖）：

```text
Layer 0（零内部依赖：错误码、嵌入资源、基础配置与调度模型）
  ├── internal/errcode          [已落位 · Step 0] 稳定机器错误码与结构化 *Error
  ├── skills/mdf (skillassets)  [已落位 · Step 0] 同目录 //go:embed SKILL.md 与 agents/openai.yaml
  ├── internal/config           [后续 Step 1]
  └── internal/dispatch         [后续 Step 1]

Layer 1（共享只读探针、域投影、分段存储与平台接口）
  ├── internal/gitprobe         [后续 Step 1]
  ├── internal/scope            [后续 Step 1]
  ├── internal/store            [后续 Step 1]
  ├── internal/factindex        [后续 Step 2A]
  ├── internal/changelog        [后续 Step 2A]
  └── internal/forge            [后续 Step 2D / 5A / 6A]

Layer 2（正交垂直领域包 — 彼此零互相 import）
  └── check / worktree / verify / review / fact / pr / workitem / release / dist [后续 Wave 1–4]

Layer 3（单一权威路由与一次性迁移器）
  └── internal/route / internal/importv3 [后续 Wave 3 / 5]

Layer 4（薄 CLI 接线与测试专用底座）
  ├── cmd/mdf                   [已落位 · Step 0] main.go + Registry + 分文件自注册 cmd_help.go
  └── internal/testutil         [已落位 · Step 0] 仅限 _test.go：精确错误码断言、全目录/.git 快照与临时 Git 仓
```

## 当前 Step 0 已落位模块索引

| 模块路径 | 层级 | 职责边界 |
| --- | --- | --- |
| [`internal/errcode`](../../internal/errcode/errcode.go) | Layer 0 | 定义 `Code`、`*Error`、`New`、`Wrap`、`CodeOf`，为 `#103` 精确错误码断言提供零依赖底座。 |
| [`skills/mdf`](../../skills/mdf/embed_core.go) | Layer 0 | 编译期同目录嵌入 `SKILL.md`（预设 5 章节槽位，硬限 `< 30 KB`）与 `agents/openai.yaml`。 |
| [`cmd/mdf`](../../cmd/mdf/main.go) | Layer 4 | 极薄 `main()`、确定性 `O(1)` 命令表 `Registry` 与分文件 `init()` 自注册的 `help` 命令。 |
| [`internal/testutil`](../../internal/testutil/testutil.go) | Layer 4 | 测试专用：`AssertErrCode`、`AssertExitErrCode`、`SnapshotDir`、`AssertRepoUnchanged`、`InitTempGitRepo`、`RequireReleaseTier`；生产代码严禁引用。 |
| [`.github/workflows/ci.yml`](../../.github/workflows/ci.yml) | CI | `test`（构建/`vet`/基础套件/`race`）与 `auto-merge`（`needs: [test]`、仅 `base == v4`、精确 SHA、`workflow` 变更安全让路）。 |

# Changelog

## Unreleased

- 完成 MDF v4 Wave 0 基础引擎与只读状态探针（`#115` Step 1）：
  - 扩充 `internal/errcode` 错误码（`ERR_CONFIG_INVALID`、`ERR_PIN_MISMATCH`、`ERR_NOT_GIT_REPO`、`ERR_SHALLOW_HISTORY`、`ERR_MERGE_CONFLICT`），并新增零内部依赖 `internal/dispatch` 被动 JSON 信封输出。
  - 实现 `internal/config`（零第三方依赖受限 YAML 解析、Repo/User 分键隔离、路径规范化、`depends_on` 无环校验、对称双端 pin 校验）及本仓 `.mdf/config.yaml`（`trunk: v4`，无薄入口、无 pin）。
  - 实现 `internal/gitprobe`（纯 Go 仓库与相对 `commondir` 发现、默认 `PATH` `git` 两波 `O(1)` `--no-optional-locks` 批量只读探针与共享底座 delta overlay `B/H/W` `TreeView`）。
  - 实现 `internal/scope`（`permanent`/`deploy`/`delivery` 分支分类、文档与下游薄入口 `.agents/skills/mdf/**` 硬隔离、历史损坏配置保守回退与四域投影）及 `internal/store`（单进程 `sync.Mutex` + 原子 `os.Rename` 分段存储）。
  - 新增 `mdf status [--against <ref>]` 只读命令、`internal/testutil/synth.go` 合成仓与隔离 `PATH` 计数工具及静态 5 层 DAG 依赖门禁测试。
- 自 `aeb0758b` 启动 MDF v4（Go Core）独立演进分支清零重写（`#115` Step 0）：
  - 移除旧版 Python 实现、旧测试、旧文档与旧部署脚本。
  - 建立 `go.mod`、`skills/mdf` 编译期资源内嵌（`< 30 KB` 硬约束）、`internal/errcode`、`internal/testutil` 与 `cmd/mdf` 分文件自注册骨架及 `help` 命令。
  - 建立 `.github/workflows/ci.yml`（构建/静态检查/基础套件/竞态检查 + 演进期仅面向 `v4` 的四层防护 `auto-merge`）。

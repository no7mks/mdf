# 审查分片测试

本 suite 覆盖 `reviewing` 的容量、Git 路径隔离、分配和边界路由。

- `tests/unit/reviewing/` 核对容量边界、dirty 分层、binary、精确移动、快照测量和大路径集。
- `tests/e2e/reviewing/` 通过 CLI 进程核对自动切分和本地豁免。
- 跨流程用例归入 delivery 的本地回执与 Hub、gitflow 的 CI 发布与独立旁路、github_flow 的合流与同步。

运行及报告复用遵循[测试约定](conventions.md)。

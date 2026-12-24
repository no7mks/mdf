# Changelog

## Unreleased

- 自 `aeb0758b` 启动 MDF v4（Go Core）独立演进分支清零重写（`#115` Step 0）：
  - 移除旧版 Python 实现、旧测试、旧文档与旧部署脚本。
  - 建立 `go.mod`、`skills/mdf` 编译期资源内嵌（`< 30 KB` 硬约束）、`internal/errcode`、`internal/testutil` 与 `cmd/mdf` 分文件自注册骨架及 `help` 命令。
  - 建立 `.github/workflows/ci.yml`（构建/静态检查/基础套件/竞态检查 + 演进期仅面向 `v4` 的四层防护 `auto-merge`）。

# Mars Development Flow（MDF v4 · Go Core）

MDF v4 是面向 Git 仓库的高性能被动辅助型开发与文档交付内核（Go `CGO_ENABLED=0` 单静态二进制）。它以确定性探针计算真实业务缺口，把意图理解、编码与对抗审查交还给宿主 Agent 与人类 Owner。

## 核心架构特征

- **单静态二进制**：纯 Go 标准库实现，`CGO_ENABLED=0` 零外部依赖、零动态库开销。
- **被动探针原则**：CLI 永不启动外部 Agent 进程，也不托管模型 API 凭据。
- **编译期资源内嵌**：宿主技能契约 `skills/mdf/SKILL.md` 与 `skills/mdf/agents/openai.yaml` 通过同目录 `//go:embed` 编译内嵌，并硬约束 `len(SkillMD) < 30 KB`。
- **严格 5 层无环包架构**：`Layer 0 → Layer 4` 单向依赖，分文件命令自注册支撑并行演进。
- **精确契约与零副作用**：所有拒绝路径返回稳定机器错误码 `errcode.Code` 且不写入任何仓库文件或 `.git/**` 状态。

## 当前可用命令（Step 0 骨架）

从源码静态构建至仓外临时目录并查看帮助：

```bash
OUT="$(mktemp -d)"
CGO_ENABLED=0 go build -o "$OUT/mdf" ./cmd/mdf
"$OUT/mdf" help
"$OUT/mdf" help help
```

| 命令 | 说明 |
| --- | --- |
| `mdf` / `mdf help` / `mdf -h` / `mdf --help` | 输出分组命令目录与基本用法 |
| `mdf help <command>` | 输出指定已注册命令的详细用法 |

> 其余交付、探测、审查与发布子命令将按 `#115` 路线图在后续 Step 逐步落地，不在当前阶段预埋空壳命令。

## 文档导航

- [AGENTS.md](AGENTS.md)：本仓 Agent 工作守则、Git/PR 红线与 `#103` 测试契约。
- [PROJECT.md](PROJECT.md)：构建命令、基础套件预算、`smoke` / `release` 两档实测与覆盖率规程。
- [GLOSSARY.md](GLOSSARY.md)：MDF v4 领域术语表。
- [docs/system/overview.md](docs/system/overview.md)：5 层无环 Go 包架构与已落位模块索引。
- [CHANGELOG.md](CHANGELOG.md)：版本变更记录。

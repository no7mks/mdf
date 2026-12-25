# Mars Development Flow（MDF v4 · Go Core）

MDF v4 是面向 Git 仓库的高性能被动辅助型开发与文档交付内核（Go `CGO_ENABLED=0` 单静态二进制）。它以确定性探针计算真实业务缺口，把意图理解、编码与对抗审查交还给宿主 Agent 与人类 Owner。

## 核心架构特征

- **单静态二进制**：纯 Go 标准库实现，`CGO_ENABLED=0` 零外部依赖、零动态库开销。
- **被动探针原则**：CLI 永不启动外部 Agent 进程，也不托管模型 API 凭据；仅在输出中附带只读 `dispatch_hint`。
- **两波 `O(1)` 只读 Git 探针**：全程 `--no-optional-locks` 零 `.git` 写入，常规路径 `<= 5` 次、全组合极值 `<= 8` 次，`1→1,000` 受管文件调用数恒定。
- **编译期资源内嵌**：宿主技能契约 `skills/mdf/SKILL.md` 与 `skills/mdf/agents/openai.yaml` 通过同目录 `//go:embed` 编译内嵌，并硬约束 `len(SkillMD) < 30 KB`。
- **严格 5 层无环包架构**：`Layer 0 → Layer 4` 单向依赖，分文件命令自注册支撑并行演进。
- **精确契约与零副作用**：所有拒绝路径返回稳定机器错误码 `errcode.Code` 且不写入任何仓库文件或 `.git/**` 状态。

## 当前可用命令（Wave 0 · Step 0–1）

从源码静态构建至仓外临时目录并检视当前仓库状态：

```bash
OUT="$(mktemp -d)"
CGO_ENABLED=0 go build -o "$OUT/mdf" ./cmd/mdf
"$OUT/mdf" help
"$OUT/mdf" status
"$OUT/mdf" status --against v4
```

| 命令 | 说明 |
| --- | --- |
| `mdf` / `mdf help` / `mdf -h` / `mdf --help` | 输出分组命令目录与基本用法 |
| `mdf help <command>` | 输出指定已注册命令的详细用法 |
| `mdf status [--against <ref>]` | 以只读探针输出当前仓库分支分类、基线拓扑与工作树/提交树各域待检范围（JSON） |
| `mdf check [--full\|--strict] [--against <ref>]` | 执行纯 Go 确定性静态检查（默认分支增量范围，空集 `0ms` 直通；`--full`/`--strict` 校验全仓 7 类不变式） |
| `mdf validate [--against <ref>]` | `mdf check --full` 的顶层别名，执行全仓确定性静态检查 |
| `mdf fa` / `mdf fact-audit` | 执行双视图增量事实审阅（`--against <ref>` 只读旁路、`--quick` 确定性快检、`--record-clean` 闭合落账、`--candidate <worktree\|head>`） |
| `mdf fu` / `mdf fact-update` | 准备事实文档更新计划、修订后局部复核（`--verify`）或仅闭合受影响 `check + fa`（`--close`，零触发无关 `verify`/`cr`） |
| `mdf consolidate` | 在交付分支幂等生成或校验日常变更片段 `changes/unreleased/<slug>.md`（`--summary`/`--category`/`--issue`/`--breaking`/`--dry-run`/`--check`） |
| `mdf next` / `mdf deliver` | 按唯一只读 `route.Evaluate()` 单步或循环推进交付流（支持 `--once`/`--until`/`--yolo`/`--sudo`/`--hypothesis` 及三轮无进展止损） |
| `mdf pr` / `mdf pr watch` | 在 `H` 门禁与末次 `check` 通过后非强制推支并创建/更新 PR（支持 `--dry-run`/`--draft`/`--wait-merge`），或零 Token 盯盘 CI/评论 |
| `mdf merge` | 在 `H` 门禁通过后执行本地 `--no-ff` 合入（`merge_mode: local`）或经 6 项身份与 `!Draft` 校验的远端 PR 合并（`merge_mode: pr`） |
| `mdf close-out` | 确证远端或本地已合入后零业务重跑安全清理交付 worktree、本地/远端分支与本地缓存（支持树内保留状态与外部 `--branch` 续办） |
| `mdf init [--plan] [--unpinned \| --version <ver> [--checksums-sha256 <sum>]] [--with-ci]` | 在目标仓初始化无 pin 配置或对称锁定的薄入口（`boot.{sh,ps1}`、`SKILL.md`、`openai.yaml` 及可选 `mdf-ci.yml`） |
| `mdf upgrade [--plan] --version <ver> [--checksums-sha256 <sum>] [--with-ci]` | 经 `--plan` 摘要确认与新版自检后原子升级目标仓锁定版本与薄入口（默认保留 `mdf-ci.yml` 保 `< 20ms` `check`，异常回滚保旧） |

> 其余交付、验证、审查与发布子命令将按 `#115` 路线图在后续 Wave 逐步落地，不在当前阶段预埋空壳命令。

## 文档导航

- [AGENTS.md](AGENTS.md)：本仓 Agent 工作守则、Git/PR 红线与 `#103` 测试契约。
- [PROJECT.md](PROJECT.md)：构建命令、基础检查、`smoke` / `release` 两档实测与覆盖率规程。
- [GLOSSARY.md](GLOSSARY.md)：MDF v4 领域术语表。
- [docs/system/overview.md](docs/system/overview.md)：5 层无环 Go 包架构与已落位模块索引。
- [CHANGELOG.md](CHANGELOG.md)：版本变更记录。

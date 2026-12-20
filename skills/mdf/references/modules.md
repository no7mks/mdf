# Module 配置

仓库布局与 manifest 见 [仓库契约](repository-contract.md)。

## Modules

`.mdf/modules.yaml` 声明每个 module 的 sourceset、ignore 与分套件入口：

```yaml
# verification:          # 可选；覆写的入口不再按 module 展开
#   lint: "make -j1 lint"
modules:
  default:
    sourceset: ["src/**"]
    ignore: []
    lint: "true"
    build: "true"
    quick:
      command: "python3 -m pytest -m quick"
      tests: ["tests/unit/**"]
    smoke:
      command: "python3 -m pytest -m smoke"
      tests: ["tests/unit/**", "tests/smoke/**"]
    release:
      command: "python3 -m pytest -m release"
      tests: ["tests/**"]
    named: []
budgets:
  quick: 45
```

- 每个 module 必须声明 `sourceset`、`lint`、`build`、以及
  `quick`/`smoke`/`release`（含 `command` 与非空 `tests` glob）。
  - 可选 `ignore`、`named`、`size_limits`、`depends_on`、`build_artifacts`、`extra_inputs` 与 `external_state`。
  - module 级 `extra_inputs` 将匹配的 tracked 路径纳入 smoke、release 的变化检查。
  - module 级 `external_state: true` 时 smoke、release 始终执行。
- **ignore**：`pattern` + `reason`，路径与 pattern 均相对 repo 根；可排除源代码、测试源代码与文档。
  - `modules.<name>.ignore` 仅在自身 `sourceset` 内生效，不能排除其他 module 或未归属文件。
  - 重叠 `sourceset` 中仍有 module 未忽略该文件时，保留该 module 的验证与检查。
  - verify、lint、check 与审阅共用 module ignore 的归属判断。
  - code-review 按 sourceset 判定归属。fact audit 还纳入 contracts，再应用 module ignore。
  - 未归属实现不进入审阅；事实页、文档入口及交付材料仍按各自契约检查。
    against 仍把符合 paths 实现入口的无归属变更源码纳入 `paths` 与 diff，不虚构 uncovered。
  - 命中路径不触发 verify，也不产生 uncovered / `agents.project_content` 类提示。
  - lint 跳过命中文件的代码规模检查，package 计数排除命中文件；fact audit 与 check 跳过其文档规模与结构检查。
  - 命中文件不受长度与 70% 拆分要求约束；审阅不得再按这些规则要求拆分，报告匹配路径与理由。
  - `fact-audit` 的 `ignored` 保留命中路径、pattern 与 reason；未匹配的已跟踪文件仍正常检查。
  - fact audit 的实现与事实页范围排除有效 ignore 命中路径；项目事实页独立判定。
    against 的规则路径即使被 ignore 仍进入 `paths` 与 diff。
  - ignore 对根 `AGENTS.md` 只免 `agents.project_content`，不免规则变更影响与反向引用核对。
    有净差异的规则路径仍进入 against 的 `paths` 与 diff，并保留 ignored 理由。
  - against 审阅与普通 audit 使用当前工作区的 ignore 与 sourceset；交付 CI context 使用固定 source 配置。
    具体范围与报告约束见 [独立事实审阅](fact-audit-against.md)。
- **quick ⊆ smoke ⊆ release**：以 `tests` glob 匹配到的已跟踪文件集校验。
- repo 级同名入口默认按 module 名排序**串行展开**执行（plan id 为
  `<entry>:<module>`）；可选顶层 `verification` 覆写子集为单命令（id 为
  `<entry>`）。`budgets` 仍为顶层可选。
- `named` 中每个名字必须有独立文档 `docs/system/testing/<name>.md`：
  - frontmatter 必填 `commands`（非空字符串列表）或简写 `command`；
    可选 `parallel: true`（并行时命令数须 ≤5，否则 Core 报错）。
  - 正文写明目的与 testcase 构成；testcase 本身靠代码 frontmatter/stringdoc。
- `quick`/`smoke`/`release` mapping 可选 `parallel: true`（按 module 展开的多命令）。
- **depends_on**：module 名列表，表示本 module 依赖这些 module；名称必须存在且不得成环。
  - `incremental-integration-plan` 据此把受影响 module 沿依赖反向扩展并判定审查交互；未声明时 verify 并入本分支触及的 module。
- **verify clear commit** 适用于 smoke、release 两个 suite。tracked 输入变化或
  `external_state: true` 时执行 suite；`verify --force` 强制执行。Git 之外的环境变更由调用方用 `--force` 重跑。
- lint、build、quick 和项目自定义 suite 每次执行，交付材料与 suite 有关时应纳入显式输入。
- 初始化仍可通过 CLI 传入 `--lint` 等，写入默认 module。
- 占位命令必然失败：不得用恒成功的空命令冒充真实 lint/build/suite。

例外写在 module `ignore`。

- 可选 `contracts` 列出 module 的公开契约，可位于 sourceset 外。`*` 匹配单段，`**` 匹配零或多段。
  - 例如 `*.proto` 仅匹配仓库根，`api/**/*.proto` 匹配 api 下任意深度。sourceset 与 ignore 沿用原匹配规则。
  - 每个 pattern 必须命中已跟踪且未忽略的常规文件。禁止引用事实页、记录文件、根文档及非行为配置。
- 全仓有效 content、region 或 keys 锚点可覆盖契约。仅当所有归属 module 的全部契约文件均有覆盖时，私有文件免报 uncovered。
  - 缺省或空 contracts 继续按 sourceset 逐文件检查。topology 与损坏的锚点不能提供行为覆盖。
  - 健康 module 的纯私有改动可通过 quick。完整审阅仍检查实现 diff 与关联契约页。
  - 锁文件、`.gitignore` 与版本钉等不承载行为的文件不产生该 warning。

### Module 规模 override

每个 module 可选 `size_limits`，仅覆盖源代码和 package；匹配范围由该 module 的 `sourceset` 决定。

```yaml
size_limits:
  max_file_lines: 1200
  max_package_files: 60
  split_percent: 70
```

| 字段 | 默认值 | 要求 |
| --- | --- | --- |
| `max_file_lines` | 1000 | 正整数，源代码及测试源代码的单文件行数硬上限 |
| `max_package_files` | 50 | 正整数，package 直属实现/测试文件数分别使用的硬上限 |
| `split_percent` | 70 | 整数 1–100，两个拆分目标向下取整后均须至少为 1 |

- 缺省或空 mapping 按字段继承默认值；null、未知键、布尔值、字符串、浮点数与非法数值均拒绝。
- 拆分目标为 `floor(对应硬上限 × split_percent / 100)`；上例为 840 行、42 文件。
- 同一文件命中多个 module 时，各配置分别检查；不按配置顺序覆盖，不把不同 module 的值拼成一套策略。
  - 只有某配置超限才产生该配置的 finding，报告标明 module、硬上限及其拆分目标。
  - 超限拆分须满足所有触发配置的目标；迁移后的文件和 package 还须满足新位置的适用硬限制。
- package 仍按完整目录的同类成员总数检查，使用这些成员命中的全部 module 配置。
  - 未归属任何 module 的文件使用默认策略；package 有未归属成员时默认策略也参与该组检查。
  - 已匹配 module 未写某字段时仍使用其默认值；实现与测试各自确定适用配置，不相加。
  - 测试目录需要 override 时也须纳入 `sourceset`，不从 suite 的 `tests` glob 推断归属。
- module `ignore` 优先；文档上限、文档拆分比例与 `prose.*` 不受 `size_limits` 影响。

## Smoke 与 release 的 coverage

两个 suite 可分别省略或设置 `coverage.targets`，阈值之间没有大小约束。quick 不接受 coverage。
以下片段展示 app 的两个 suite。

```yaml
modules:
  app:
    smoke:
      command: scripts/smoke.sh
      tests: ["tests/unit/**", "tests/smoke/**"]
      coverage:
        targets:
          lines: 80
    release:
      command: scripts/release.sh
      tests: ["tests/**"]
      coverage:
        targets:
          lines: 90
          branches: 80
```

- `coverage` 仅含非空 `targets`。每个 metric 名非空，阈值是 0–100 的有限数，拒绝布尔值。
- 顶层 `verification.smoke` 或 `verification.release` 整项替换该 suite 的全部 module 命令和阈值。
  - 例如 `verification.smoke: scripts/smoke-all.sh` 会关闭上例 app 的 80% 要求。仅含 `command` 的 mapping 效果相同。
  - 如需校验整仓聚合结果，在顶层该 suite 的 `command` 旁显式声明 `coverage.targets`，只运行一次。
- 启用时 `MDF_COVERAGE=1`，项目命令同时在本次 `$MDF_REPORT_DIR` 写 JUnit XML 与下面格式的 `coverage.json`。
  未配置或独立调试跳过时 `MDF_COVERAGE=0`，Core 忽略 coverage 文件。

```json
{"metrics":{"lines":{"covered":92,"total":100},"branches":{"covered":4,"total":5}}}
```

- 每个配置的 metric 都须提供整数 covered/total，满足 0 <= covered <= total 且 total > 0。
- Core 按原始比例精确比较。命令失败、超时、JUnit 失败、报告缺失或无效、任一 metric 缺失或未达标均失败。
- `summary.json` 保存 JUnit 汇总，`coverage-summary.json` 保存阈值、命中数、比例与判定或错误。coverage 为保留名称。

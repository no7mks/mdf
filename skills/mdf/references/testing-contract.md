# 测试与验证契约

本页定义交付与验证共用的测试分类、失败语义、报告、验证 suite 与 Playbook 契约，供[交付契约](delivery-contract.md)及各验证与测试 intent 引用。

`$mdf integrate` 只读[补覆盖与 quick 复现](#补覆盖与-quick-复现)。

## 测试层级与分类

按层级组织 suite 成员，再按测试对象与外部依赖对用例分类。

- 层级：test 是含若干断言的最小测试项，通常为函数；test case 是服务于同一目标的
  一组 test，通常为类或文件；suite 是 test case 的集合。suite 成员粒度是
  test case，归属写在代码里（marker、目录等），文档只写选择规则，不逐条列举。
- suite 成员有两种来源，可只用一种或两者都用：
  - command：运行器收集的 test case。
  - playbook：Agent 执行的测试手册，一个文件是一个 test case，见下文「Playbook」。
- kind 按测试对象划分：UT 测内部单元；IT 测产品真实开放的接口（lib 的函数、
  服务的 API 等），一般不用 mock；E2E 走用户最终入口（浏览器、模拟器、命令行
  调用、使用 lib 的 demo-app）。PT 是生成输入并断言不变式的手法，可用于任一层级。
- 依赖按是否 hermetic 划分：测试进程能自行拉起全部依赖、不需要预先存在的环境、
  凭据或网络即为 hermetic；依赖第三方资源或真实兄弟产品（如联调对端）即为
  external。第三方资源不含待测产品与兄弟产品；mock 掉兄弟产品后才算 hermetic。

## 失败语义

五个入口出现以下任一情况都是失败：

- 非零退出。
- warning、notice、deprecated。
- skip。
- xfail 或 xpass，以及 suite 未选中任何 test。

运行时约束：

- test case 是否属于本次 target 由 suite 的成员选择规则在收集阶段决定。
  - ❌ 不得在运行时按环境变量、配置或资源是否可用去 skip 或提前返回。
- external 资源未就绪即失败。
- 已知缺陷登记为 Bug 并把对应 test 移出 suite，不用 xfail 保留。

test case 内有 test 依赖当前 suite 不具备的条件时，按依赖
拆成多个 test case 分别归入合适的 suite；不得整体移出，也不得保留 skip。

Core 判定退出码与测试报告（见[测试报告](#测试报告)）。

- 报告无法体现的 warning、notice、deprecated，项目须让入口命令或测试运行器非零退出，
  并把配置写进 `docs/system/testing/`；code-review 核对该配置。
- 第三方依赖产生、本项目无法修复的 warning 或 deprecated 只可精确豁免。
  - 写明类别、来源模块与理由，记在 `docs/system/testing/`，新增或放宽须用户确认。

## 测试失败工作流

所有 verify variation 与内部调用**共用**；执行与汇总见 [增量验证契约](verify-incremental.md)。

1. 测试运行必须有框架自带报告文件（JUnit 等），禁止靠 tee/tail 冒充报告。
2. verify 的 quick、smoke 失败先按 [已知 Bug test 契约](known-bug-tests.md) 分诊；其他失败先复测**单用例**。
3. 修一个用例 → 复测该单用例。
4. 有 side effect 的 flaky 例外（须记录依据）。
5. 相关单用例都绿后，补测受修复影响的 case，复用其他已通过且未受影响的结果，再汇总该轮 verify。

## 测试报告

每次运行 suite（含 named suite）都必须产出 JUnit XML 报告。

- Core 为每次运行新建 `.mdf/reports/<时间戳>-<suite>/`，以环境变量 `MDF_REPORT_DIR` 传给入口命令，
  命令把 XML 写进该目录；lint 与 build 也各有运行目录。
- 每个运行目录都保存该命令完整的 `stdout.log` 与 `stderr.log`。
- `.mdf/reports/` 由仓库根 `.gitignore` 忽略，7 天前的条目自动清理，见 `common.md`「日志与报告」。
- test case 取 `<testcase>` 的 `classname`，缺失时取所在 `<testsuite>` 的 `name`；
  项目须配置运行器使其对应 test case。
- Core 解析后在同目录写 `summary.json`：test case 级的结果与用时，及其下 test 级的
  结果与用时。report 与 code-review 记录报告路径与 test case 级汇总。
- 缺报告、报告无法解析、普通空报告，或含 failure、error、skipped（含 xfail）时，
  该 suite 失败，即使命令退出码为 0。
- quick/smoke 的全豁免空报告仅按 [Bug test 契约](known-bug-tests.md) 校验通过；不适用于普通空报告。
- 点名执行 test 可用于定位；选定 test case 的增量复测也可作为验收证据，须覆盖所需范围并落盘框架报告。
  有运行器报告则读报告；否则用 `mdf.py run` 落盘。

## 验证 suite

交付阶段决定必跑的验证入口、suite 成员与预算。

| suite | 成员 | 预算 | 何时必跑 |
| --- | --- | --- | --- |
| quick | 只含 hermetic 的 UT 与 PT | 30s | 任何改动 / smart |
| smoke | 任意种类，包含 quick 的全部成员 | 500s | feature/bugfix/hotfix 的 verify branch |
| release | 发版所需的 test case，包含 smoke 的全部成员 | 无 | 仅 release 的 verify branch |
| 项目自定义 suite | 某一功能块的 test case；一 suite 一文档 | 无 | smart 选题，不默认整 suite |

- 验证入口为 lint/build/quick/smoke/release，smoke 与 release 分别校验可选 coverage；保留名称不得用作 named suite。
- named suite 是自定义 suite 的统称；报告使用实际名称，不把它作为包含全部自定义 suite 的聚合入口。
  - 各 suite 可重叠；自定义 suite 也可含 smoke 之外的成员，完整覆盖后才可复用同一报告。
- lint 与 build 同 quick 一样必跑：smart 只跑涉及 module；branch 跑全部 module。
- 每个 **named** suite 在 `docs/system/testing/<name>.md` **独占一页**。

| 交付阶段 | Core 必须通过 | Agent 另须通过 |
| --- | --- | --- |
| 开发中 / converge smart | 涉及 module 的 lint、build、quick | 本分支新增/改动测试；可选 named 选题 |
| verify branch（feature/bugfix/hotfix） | lint、build、quick、smoke | bugfix 另有 `suites.json` 选题记录 |
| verify branch（release） | lint、build、quick、release | — |
| 主链收口前 | verify branch 绿 + fact audit 通过 | 必要时 fact update |
| 只改事实 / ignore | 不机械重跑业务验证 | — |

named suite：命令在 `docs/system/testing/<name>.md` frontmatter；用 `verify --scope named --suites <名>` 执行。
`needs_design: yes` 时 design 列出涉及的 named suite。
bugfix 的 `suites.json` 在 verify branch 前关联已文档化 named suite（≥1）。

### 补覆盖与 quick 复现

缺覆盖则先补 reproduce；优先放入 quick，其次 smoke。
verify branch 中非 quick 失败时尝试补 quick 复现；结论写入
`changes/unreleased/<slug>/verification-report.md`。code-review 本轮触及的非 quick 失败另在
`code-review.md` 记「quick 复现」字段（各记各的，不互替）。

## Playbook

playbook 是 `tests/playbooks/**/*.md` 下 Git 已跟踪的测试手册，由 Agent 执行。

- 一个文件是一个 test case；每个 `## S<两位数> <标题>` 步骤是一个 test，步骤 id 在文件内唯一。
- 每步写目的、操作（可含命令）与判定标准；文件开头写前置环境、凭据与数据。
- 归属写在 frontmatter 的 `suites`：非空、不重复。
  - 只接受 `release` 与已声明的 named suite；quick、smoke 只含 command。
  - release 仍须有 command，以包含 smoke 的全部成员。
  - named suite 有归属的 playbook 时，其文档可省略 `command` / `commands`。

```markdown
---
suites: [release, billing]
---

# 发布后真实环境冒烟

前置：……

## S01 启动服务

- 操作：……
- 判定：……
```

执行时由 verify 在 `verify-pending` 条件下读取 [Playbook 执行](verify-playbooks.md)。

- Core 先跑 command；全部通过后生成 pending，`all_passed` 为 false。
- Agent 记录实际观察，由 `scripts/playbook_junit.py` 生成 JUnit，再由 `verify --record` 收录。
- JUnit 的 classname 为完整 playbook 路径，name 为步骤 id；每个步骤恰有一个 testcase。
- 环境未就绪或无法判定也记 failure，不写 skipped；命令日志使用 `mdf.py run` 的产物。
- 子命令自带的 JUnit 留在其 run 日志目录，不复制进 pending 报告目录。
- 步骤标题只认 fenced code block（反引号或波浪号）之外的行；手册内的示例写进 code block。

# 项目阶段 rule 契约

本页定义 design 与 code-review 的项目 rule 配置、merge 和证据；不提供独立用户 intent。

## 配置与加载接口

manifest 可选 `rules`，每个阶段只接受一个文件路径，不接受 command 或 type mapping。

```yaml
rules:
  design: .mdf/rules/design.md
  code-review: .mdf/rules/code-review.md
```

- 路径相对于当前 owner worktree 的 repo root，不限定目录或文件扩展名。
- 文件必须 Git tracked、UTF-8、非空且为普通文件；路径禁止绝对路径、`..` 与 symlink。
- 缺省或 `rules: {}` 表示仅用 MDF rule；已配置阶段不得用 null、空字符串或空文件禁用。
- init 保留已有配置；不自动创建 rule 文件，不提供 CLI 临时覆盖。

调用方在本阶段 Check 内运行以下只读命令，完整读取 JSON；失败则停止并报告路径与原因。

```bash
python3 "$MDF_ROOT/scripts/mdf.py" project-rules --repo "$REPO_ROOT" --stage <design|code-review>
```

- 输出 `stage` 与 `project_rule`；未配置时后者为 null。
- 已配置时返回 `path`、`content` 完整原文与文件字节的 `sha256` 内容指纹。
- CLI 只读取文件，不执行文件，也不生成合并文件；规则语义由 Agent 判断。
- `check --profile entry` 与 IG strict 校验全部已配置 rule；运行本命令只加载所选阶段。

## Merge 与分派

本阶段适用规则为 MDF rule 与 project rule 的 merge，明确冲突时 project rule 优先。

- 无冲突要求共同生效，不删除 MDF rule、不以 project rule 替换整份 MDF 流程。
- 主 Agent 列明冲突及采用的 project 条款，继续按合并结果执行，无需为已规定的优先级另行询问。
- merge 只作用于对应阶段的 MDF 契约，不改变宿主权限或上级指令。
- rule 可引用必要验证命令，仍是指令文本，不作为 command hook 执行；不递归加载 include。
- 主 Agent 在讨论、裁定、修复和验收中应用同一份合并规则。
- 每份 subagent 任务携带适用的完整 MDF rule、project rule 的来源路径与完整原文。
  - 不得只传路径、摘要或依赖会话继承；未配置时明确 project rule 为无。
  - partition 也完整传递，由执行者结合切片判断适用项。
- code-review 保留固定 opening，之后附完整规则；冲突条款按 project 优先解释。
- 项目文本要求的独立审查由主 Agent 另行落实，不改变 Core 的 2B 触发条件。
- 独立调用与 deliver、close-out 等内部委托均由阶段入口加载，不在调用方另建分支。

## 同轮证据与续办

本节规定本轮原文的一致性，以及规则变更后结果的复用边界。

- 本轮第一次加载后保留完整原文，所有分派和主 Agent 使用同一份内容。
- design.md、code-review 草稿、各 reviewer 报告与终稿记录 project rule 的 path 和 sha256。
  - 未配置明确写无；sha256 标为 rule 内容指纹，不是 commit hash。
- 续办、分派前和阶段验收前重新加载，与本轮已存 path 和指纹比对；一致才可复用原文和结果。
- 新增、删除配置、换路径或内容变化均视为规则变更；缺证据且当前有配置也不能视为一致。
- 发现变更先停止并说明差异，等用户确认；已确认同一变更则不重复询问。
  - design 确认后返回 Clarify，按新规则重新确认方案并交给 Baseline。
  - code-review 确认后从固定交付基线到当前 review_head 开新一轮完整审查，带齐可恢复的旧项逐一复核。
- 未配置时以无项目 rule 核对，无需内容指纹；不要求为此补写已有报告。
- 其他无法恢复本轮原文或核对证据的情况停止报告，不推断一致，不记录通过。
- rule 在阶段完成后变化，原完成结果不证明符合新规则；再次进入本阶段先按上述规则处理。

## 已验代码之后的规则变化

先拒绝绝对路径、空路径和任一 `..` 分量，再消除 `./` 与重复斜杠。按两端 Git 路径识别各阶段。同一目标可有多个身份。
仅拼写等价时仍核对 manifest 的实际变化。规则不能作为普通材料，也不能夹入 Verify Recheck 或 repair。

### 仅 design 文本无影响

仅限指向未变、普通文本、mode 不变且专属 design 的路径。独立审阅者逐笔检查旧新条款、引用及已验代码，说明评审依据、契约和实现合规性为何不变。

- 实现、contract、测试、配置或工具输入不适用。实质变化或影响不明时按上节处理，再做完整审查。
- 同提交的 objectives 及其余文件仍逐笔验材料和 PRP 证明。改后撤销也核对每步原文、差异和抵消依据。
- 从完整根 HEAD 或末次已验 checked_head 起选连续、无合流、互不重叠的区间。用完整 SHA 标记 left 和 head。
- 在 clean head 运行 `fact-audit --repo . --against <left>`。保存外层结果和原样 result，核实净路径、patch、原文、指纹及 warning 处置。
  - 外层须为 ok、against、semantic_review 为 true、skip_audit 为 false。禁用 quick 或 clear_state。
  - 按 [Fact against](fact-audit-against.md) 在原地运行 fact-audit-report-check，保存报告与完整输出。要求 ok、valid 和 pass。
  - 前后核对分支、HEAD、clean、index 和输入身份。已有同范围同输入通过结果只补缺失的独立结论，可与 Fact 合办。保留全部 clear。
- 后来只追加材料时复用原件，单验尾段。尚未审阅时也可一次审到材料末端。不要用新 HEAD 重签。

交接 JSON 放在 Git common dir 的 `mdf/review-runs/<i>/design/<left>..<head>.json`。取完整根指针同名的实例摘要 i。

| 字段 | 值 |
| --- | --- |
| identity | 取 plan.json 的 delivery，含 branch、instance、start |
| left、head | 上述完整 SHA |
| decision、reviewer | `no_impact` 和独立审阅者身份 |
| evidence、rationale | 条款与代码定位、无影响理由，分别写非空文本 |
| audit、context | 原命令外层输出和 result 文件的仓外绝对路径 |
| report、receipt | 原报告和检查命令完整输出的仓外绝对路径 |

仅当本区间的 design 路径改后完全还原，交接 JSON 另列 `reverted_changes`。即使 Fact 的净 patch 为空也须核对原始差异。

- 独立审阅者按提交顺序逐笔给出 `path`、父提交 `left`、变更提交 `head`、`diff_sha256` 和 `evidence`。使用规范路径与完整 SHA。
- `evidence` 写明本笔原文定位和抵消依据。主 Agent 核实独立性、抵消原因及中间变化的影响。无法排除影响时走完整轮。
- Core 按固定 Git 端点与顺序核对每笔路径和摘要，并绑定非空依据。以下只读示例在仓库根计算每笔 patch 的 SHA-256。

```sh
PYTHONPATH="$MDF_ROOT/scripts" python3 -B - "$left" "$head" "$path" <<'PY'
import hashlib, sys
from pathlib import Path
from mdf_core.reviewing.scope import selected_diff
print(hashlib.sha256(selected_diff(Path.cwd(), sys.argv[1], sys.argv[2], [sys.argv[3]]).encode()).hexdigest())
PY
```

首次消费处以 `design_rule_reviews` 绑定区间、原件位置与摘要，按原 head 的 Git tree 核对工作区指纹。主 Agent 核实独立性和语义。

- 派发前空档绑定到普通或专用 plan。合流或 catch-up 首次消费时绑定到 review_snapshot。
- 起审后合格尾段只绑在 Recheck 链接或合流 verification.json。普通 Record 仍只接受原收口路径。
- 后继只回放原绑定，缺件恢复原件，禁止冻结后补签。保留原件至不再需要回放。

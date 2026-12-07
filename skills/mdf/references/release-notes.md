# 版本说明

release 的 consolidate 锁定轮把本版 CHANGELOG 做成一份可离线打开的 HTML。
hotfix 首次 consolidate 就生成页面，后续锁定轮按本版 CHANGELOG 更新。
没有 JSON 时，每条变更生成一张简洁卡片。有 JSON 时使用提交的业务说明。

## 材料

本节规定人写什么、脚本填什么。

- release 必填、hotfix 可选。在 `changes/<version>/release-notes.json` 写入业务说明，并先于锁定轮提交。
- 脚本只从本版 CHANGELOG 读取技术原文、分类、`[运维]` 与已核实的 PR/MR 链接。
- JSON 用 `Added#1` 这种「分类 + 序号」引用条目。每条原文恰好出现在一张卡片上。
- 不在 JSON 里写 HTML，也不要手改生成的 `release-notes-<version>.html`。

| 字段 | 必填 | 内容 |
| --- | --- | --- |
| project、audience、title、subtitle、summary | 是 | 页面抬头与一段摘要 |
| groups[].id | 是 | 小写短横线，用作 `data-category` |
| groups[].label | 是 | 分组标题 |
| groups[].cards[] | 是 | title、analogy、before、after、tip、hot、entries |
| checklist | 否 | 字符串列表；空则页面写「本版无」 |
| glossary | 否 | term 与 definition；空则页面写「本版无」 |

- `hot` 是布尔值。`data-infra` 由脚本判断：卡片引用的原文是否全部带 `[运维]`。
- `data-search` 由脚本拼接标题、类比、改前改后、提醒、原文和 PR/MR 编号。

## 页面

本节规定生成物的位置和不可变契约。

- 模板是 `assets/templates/release-notes.html`。脚本只替换 `{{MDF_*}}` 槽位。
- 产出是 `changes/<version>/release-notes-<version>.html`。页面不引用外链样式、字体或脚本。
- 每张卡片有 `data-category`、`data-hot`、`data-infra`、`data-search`。
- 每张卡片有一个 `details.tech-drawer`，里面是对应原文和 PR/MR 链接。
- 版本 tag `v<version>` 已存在时，consolidate 不再改写该页面。

## 失败

本节规定材料错误时的结果。

- JSON 缺失（仅 release）、条目漏引、重复引用或页面自检失败时，命令失败。
  错误码为 `release_notes_required`、`release_notes_invalid` 或 `release_notes_audit`。
- 失败时不写入 HTML，工作区保持进入本轮之前的干净状态。

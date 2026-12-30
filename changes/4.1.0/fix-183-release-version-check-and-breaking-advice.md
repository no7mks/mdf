---
category: Fixed
issues:
  - "#183"
---

- `ResolveLastTag` 在传入显式 `--from-commit` 时仍校验同线版本严格递增与切点防倒退（拒绝时指出冲突 tag 与可修正参数），保留无历史 tag 首次发版、维护线隔离（`support/<M.m>`）与正当多基线消歧；分叉下界保留全部 merge-base（含交叉合并），先限定极大 merge-base 组并按组独立计算可达 tag 优先级（防止旧祖先 tag 或单组旧可达 tag 遮蔽其他组的新版本）。
- `Reconcile` 复用已有 commit body 识别末尾标准 `BREAKING CHANGE:` / `BREAKING-CHANGE:` footer 与 `#N` 完整单号引用（跳过空引用，排除普通正文、小写、围栏代码块示例及归档后已完整撤销条目），并优先沿用 `FloorTag` 在净变更过滤后输出非阻断 `version_advice` 与 CLI `warnings`（稳定版提示 `major`，`0.x` 明示 `minor` 为项目建议、非 SemVer 强制）；`consolidate` 与 `deliver` 同步透传告警。
- 精简 `skills/mdf/SKILL.md` 第 5 节，移除 CLI 已校验的 `release-notes.json` 字段复述，保留用户态编辑、`[运维]` 前缀、已核实链接与维护线边界说明。

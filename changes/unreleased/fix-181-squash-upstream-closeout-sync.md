---
category: Fixed
---

- `mdf squash` 在计算保护地板前对明确同名上游执行单次有界、非交互、只读 `ls-remote` 核对，将本地可达的远端 tip 与分叉已知共同祖先纳入全父链已发布保护，避免 tracking ref 滞后或无 tracking `origin` 推送时误压共享提交；离线、超时、缺对象或无共同祖先分叉时如实告警且不自动 `fetch`/`rebase`/`force-push`（#181）。
- `mdf close-out`（PR 模式）复用既有 fresh fetch 结果，按落后/分叉/领先分别输出 `data.target_sync` 与同步提示（主干一致或无本地分支时无多余提示），零新增联网、不动主工作区（#181）。

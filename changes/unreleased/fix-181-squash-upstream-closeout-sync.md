---
category: Fixed
---

- `mdf squash` 在计算保护地板前按真实 push 优先级（`branch.<B>.pushRemote` → `remote.pushDefault` → `branch.<B>.remote` → `origin`）及所属工作区目录对明确同名上游执行单次有界、非交互（清 `GIT_ASKPASS`/`SSH_ASKPASS`/`core.askPass`）、禁 lazy fetch（`GIT_NO_LAZY_FETCH=1`）的只读核对（Unix 下超时回收进程组），将本地可达远端 tip 与分叉已知共同祖先纳入全父链保护，离线/超时/缺对象或无共同祖先分叉时如实告警且不自动 `fetch`/`rebase`/`force-push`（#181）。
- `mdf close-out`（PR 模式）复用既有 fresh fetch 结果，按落后/分叉/领先分别输出 `data.target_sync` 与同步提示（已检出同名分支快进提示带 `--no-overwrite-ignore` 保护 ignored 私有文件，一致或无本地分支时无多余提示），零新增联网、不动主工作区（#181）。

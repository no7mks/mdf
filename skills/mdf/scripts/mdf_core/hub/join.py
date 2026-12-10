"""converge 从 squash 前到最后一棵角色树清理完保持整组授权。"""
from contextlib import contextmanager, ExitStack
from pathlib import Path

from mdf_core.foundation.waiting import file_lock
from mdf_core.lifecycle.delivery_state import git
from mdf_core.lifecycle.roster import role_branches
from mdf_core.workspace.gitutil import worktree_map
from mdf_core.workspace.merge_policy import configured
from mdf_core.workspace.squash import analysis_receipt
from .envelope import binding, identity
from .store import canonical, compatible, current, digest, hub_root, require, task_dir, transaction


@contextmanager
def native_operation(root, repo, action, writes):
    """无上层授权的原生命令也须一次占全。进程中断后由同命令接续原集合。"""
    key = digest(f"{repo}/{action}".encode())
    with ExitStack() as session:
        with transaction(root) as state:
            lock = canonical(root / f"{key}.lock")
            session.enter_context(file_lock(lock, "原生命令正在执行", "hub_busy"))
            session.callback(lock.touch)
            old = state["native"].pop(key, None)
            if old:
                require(set(writes) <= set(old["write_set"]) and identity(repo) == old["identity"], "原生授权不匹配")
                writes = old["write_set"]
            compatible(state, [], writes)
            require(not any(p in writes or pin["owner"] in writes for p, pin in state["pins"].items()),
                    "交接后须先派发 converge")
            state["native"][key] = dict(action=action, identity=identity(repo), read_set=[], write_set=writes)
        try:
            yield
        finally:
            with transaction(root) as state:
                del state["native"][key]
                state["generation"] += 1


def verify_tip(repo, branch, expected):
    actual = git(repo, "rev-parse", "--verify", "refs/heads/" + branch).stdout.strip()
    require(actual == expected, f"角色 {branch} 交接后已变化", "stale_roster_join")


def revalidate(repo, task, joined):
    trees = worktree_map(repo)
    expected = task["expected"].copy()
    for branch, path in task["local"]["roles"].items():
        ref = git(repo, "rev-parse", "--verify", "refs/heads/" + branch, check=False)
        if joined and ref.returncode:
            continue
        require(not ref.returncode and (trees.get(branch) == Path(path) or (joined and branch not in trees)),
                "角色 worktree 已变化", "stale_roster_join")
        if branch in trees:
            require(identity(trees[branch]) == task["role_identities"][branch], "角色目录已替换")
        old, new = expected[branch], ref.stdout.strip()
        if old != new:
            analysis = analysis_receipt(repo, branch)
            require(not joined and configured(repo)["mode"] == "pr" and analysis.get("old_tip") == old
                    and analysis.get("head") == new and not git(repo, "diff", "--quiet", old, new, check=False).returncode,
                    f"{branch} 交接 SHA 漂移", "stale_roster_join")
            expected[branch] = new
    return expected


@contextmanager
def join_guard(repo, material, data, key, attempt, worker="native", winners=(None, None)):
    root = hub_root(repo)
    if not key:
        paths = worktree_map(repo)
        writes = [str(repo), *(str(paths[b]) for b in role_branches(data["branch"], data["roster"]) if b in paths)]
        with native_operation(root, repo, "roster-join", writes):
            yield {}, winners
        return
    require(attempt, "缺少 --hub-attempt")
    with file_lock(canonical(task_dir(root, key) / "join.lock"), "合流正在执行", "hub_busy"):
        with transaction(root) as state:
            task = current(state, key, attempt, worker)
            require(task["role"] == "converge" and task["status"] == "active"
                    and task["local"]["owner"] == str(repo)
                    and set(task["expected"]) == set(role_branches(data["branch"], data["roster"])), "converge 授权不符")
        binding(task)
        expected = revalidate(repo, task, (material / "gates/roster-join.json").exists())
        with transaction(root) as state:
            live = current(state, key, attempt)
            require(live == task, "合流授权已变化")
            from mdf_core.lifecycle.roster import merge_branches
            selected = {}
            effective = []
            for role, winner in zip(("qa", "dev"), winners):
                previous = live.get("selected", {}).get(role)
                if winner is None and previous and data["roster"][role + "_strategy"] == "best-of-n":
                    winner = previous[0]
                selected[role] = merge_branches(role, data["branch"], data["roster"], winner)
                effective.append(winner)
            require(selected == live.setdefault("selected", selected), "续办时 winner 已变化")
            live["expected"] = expected
        yield expected, effective
        with transaction(root) as state:
            current(state, key, attempt)["joined"] = True


@contextmanager
def squash_guard(repo, plan):
    """仅已授权的 converge 可改写交接过的角色，且与 join 互斥。"""
    root = hub_root(repo)
    if not root.exists() and git(root.parents[2], "check-ignore", "-q", ".mdf/tmp/hub/state.json", check=False).returncode:
        require("hub_task" not in plan, "缺少 Hub 授权")
        yield
        return
    path = str(repo)
    with transaction(root) as state:
        holders = [t for t in state["active"].values() if path in t["read_set"] + t["write_set"]]
        if holders:
            require(len(holders) == 1 and holders[0]["role"] == "converge", "worktree 已占用", "hub_busy")
    if not holders:
        require("hub_task" not in plan, "缺少 Hub 授权")
        with native_operation(root, repo, "squash", [path]):
            yield
        return
    task = holders[0]
    key = task["task_id"]
    require(plan.get("hub_task") == key and plan.get("hub_attempt") == task["attempt"], "squash 缺少本轮授权")
    with file_lock(canonical(task_dir(root, key) / "join.lock"), "合流正在执行", "hub_busy"):
        with transaction(root) as state:
            worker = plan.get("hub_worker_id", "native")
            require(isinstance(worker, str) and worker, "缺少 Worker 身份")
            live = current(state, key, task["attempt"], worker)
            require(live["status"] == "active" and not live.get("joined"), "合流已停止或完成")
        owner, _ = binding(live)
        branch = plan["branch"]
        if repo != owner:
            require(live["local"]["roles"].get(branch) == path and live["role_identities"][branch] == identity(repo)
                    and live["expected"][branch] == plan["old_tip"], "squash 角色交接已变化")
        require(configured(owner)["mode"] == "pr", "角色合流只在 PR mode 执行 squash")
        yield
        expected = revalidate(owner, live, False)
        with transaction(root) as state:
            current(state, key, task["attempt"])["expected"] = expected

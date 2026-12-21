"""Hub CLI。Worker 路径在参数解析前即绕过 RunLog。"""
import json
import re
from pathlib import Path

from mdf_core.foundation.errors import MDFError, emit
from .envelope import ROLES
from .maintenance import collect, recover_native, status
from .approval import resolve
from .operations import change_attempt, release, signal, submit, wait
from .routing import claim, dispatch, workers
from .store import canonical, hub_root, require, transaction


def register(subparsers):
    actions = subparsers.add_parser("hub").add_subparsers(dest="action", required=True)

    def command(name, *required):
        p = actions.add_parser(name, allow_abbrev=False)
        p.add_argument("--repo", required=True)
        for opt in required:
            p.add_argument("--" + opt, required=True, type=int if "attempt" in opt else str)
        p.set_defaults(func=run)
        return p

    command("status")
    command("gc")
    command("recover-native", "key").add_argument("--confirm-stopped", action="store_true", required=True)
    command("workers").add_argument("--delivery")
    p = command("dispatch", "slot", "payload-file")
    p.add_argument("--kind", choices=ROLES, required=True)
    route = p.add_mutually_exclusive_group()
    route.add_argument("--auto", action="store_true", help="本槽自动选人，覆盖 start 的路由")
    route.add_argument("--external")
    route.add_argument("--no-external", action="store_true")
    p.add_argument("--yolo", action="store_true")
    p = command("claim", "worker-id", "role")
    p.add_argument("--delivery")
    p.add_argument("--model")
    p.add_argument("--isolated", action="store_true")
    p.add_argument("--wait", action="store_true")
    p.add_argument("--timeout", type=float, default=3600)
    p = command("serve", "role")
    p.add_argument("--exec", dest="executor", required=True)
    p.add_argument("--worker-id")
    p.add_argument("--delivery")
    p.add_argument("--model")
    p.add_argument("--isolated", action="store_true")
    p.add_argument("--timeout", type=float, default=3600)
    p.add_argument("--once", action="store_true")
    p.set_defaults(wait=True)
    p = command("wait")
    p.add_argument("--timeout", type=float, default=3600)
    p.add_argument("--renew", action="store_true")
    p.add_argument("--task", action="append", required=True)
    for action in ("heartbeat", "submit", "prepare", "prepared"):
        p = command(action, "task", "attempt", "worker-id")
        if action == "submit":
            p.add_argument("--status", choices=("done", "blocked", "failed"), required=True)
            p.add_argument("--result-file", required=True)
            p.add_argument("--output-sha")
        if action == "heartbeat":
            p.add_argument("--paused", action="store_true")
            p.add_argument("--request-file")
            p.add_argument("--await-decision")
            p.add_argument("--timeout", type=float)
    p = command("pause", "task", "attempt")
    p.add_argument("--approval-file")
    p = command("resolve", "task", "attempt", "request-id", "outcome", "reason")
    p = command("release", "task", "attempt")
    p.add_argument("--discard", action="store_true")
    p.add_argument("--confirm-stopped", action="store_true")
    for action in ("resume", "takeover", "fallback"):
        p = command(action, "task", "expected-attempt")
        p.add_argument("--reason", required=action != "takeover", default="已确认旧执行者停写")
        p.add_argument("--confirm-stopped", action="store_true")
        mode = p.add_mutually_exclusive_group()
        mode.add_argument("--yolo", action="store_true", default=None)
        mode.add_argument("--no-yolo", dest="yolo", action="store_false")
        if action == "fallback":
            p.add_argument("--confirm", action="store_true")


def execute(args):
    repo = canonical(args.repo)
    root = hub_root(repo)
    if args.action == "workers":
        if not canonical(root / "workers").exists():
            return []
        with transaction(root):
            return workers(root, args.delivery)
    if args.action == "status":
        return status(root)
    if args.action == "recover-native":
        return recover_native(root, args.key)
    if args.action == "gc":
        return collect(root)
    if args.action == "dispatch":
        payload = json.loads(Path(args.payload_file).read_text())
        require(isinstance(payload, dict), "需要 JSON 对象")
        return dispatch(root, repo, args, payload)
    if args.action in ("claim", "serve"):
        require(re.fullmatch(
            r"(reviewer|qa|dev|designer|baseline|design-review|converge)(-[1-9][0-9]*)?", args.role,
        ), "非法角色")
        if args.action == "serve":
            from .serve import serve
            return serve(root, args)
        return claim(root, args)
    if args.action == "wait":
        return wait(root, args)
    if args.action == "release":
        return release(root, args)
    if args.action == "submit":
        return submit(root, args)
    if args.action in ("resume", "takeover", "fallback"):
        return change_attempt(root, args)
    if args.action == "resolve":
        return resolve(root, args)
    return signal(root, args)


def run(args):
    try:
        value = execute(args)
    except (ValueError, TypeError, KeyError) as exc:
        raise MDFError(f"Hub 输入或记录无效：{exc}", code="invalid_hub_data") from exc
    if value is not None:
        emit({"ok": True, "operation": "hub " + args.action, "result": value})

"""GitHub 通用状态与已验证 push 的标识。"""
from datetime import datetime
import re

from mdf_core.foundation.errors import MDFError


BOT = "integration-gate[bot]"
WORKFLOW = ".github/workflows/integration-gate-checks.yml"
CONTEXT = "integration-gate/verified-merge"


def bot(user):
    return bool(user and user.get("login") == BOT and user.get("type") == "Bot")


def positive(value):
    return type(value) is int and value > 0


def timestamp(value):
    if not isinstance(value, str) or not re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z", value):
        raise MDFError("GitHub 时间戳无效", code="forge_invalid_response")
    return datetime.fromisoformat(value)


def latest_statuses(rows):
    latest = {}
    for row in rows:
        if not positive(row["id"]) or not row["context"]:
            raise MDFError("commit status 身份无效", code="forge_invalid_response")
        # IG 大小写变体不得遮蔽最新记录。第三方 context 按原名独立核验。
        context = row["context"]
        key = CONTEXT if context.casefold() == CONTEXT else context
        order = timestamp(row["created_at"]), row["id"]
        if key not in latest or order > latest[key][0]:
            latest[key] = order, row
    return {key: row for key, (_, row) in latest.items()}

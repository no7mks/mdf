"""首次审查 done 交卷前核验授权输入与本槽回执。"""
import json
import stat
from pathlib import Path

from mdf_core.lifecycle.delivery_state import digest, git
from mdf_core.reviewing.packet_files import validate_pages_receipt
from mdf_core.reviewing.report import take_receipt, validate_boundary, validate_slot
from mdf_core.reviewing.schema import child, fail
from .operations import check_dirty_review
from .routing import envelope
from .store import canonical, require


def sealed(packet, message="审查授权输入损坏"):
    require(isinstance(packet, dict) and isinstance(packet.get("packet_sha256"), str), message, "hub_corrupt")
    body = {key: value for key, value in packet.items() if key != "packet_sha256"}
    require(digest(body) == packet["packet_sha256"], message, "hub_corrupt")
    return packet


def input_stamp(packet):
    # 逐页列表和同一列表的总摘要是同一授权。单页和 2A 直接绑定原包。
    sealed(packet)
    if 'pages' in packet:
        return digest(packet['pages'])
    return packet.get('pages_sha256', packet['packet_sha256'])


def verify_input(task, packet):
    require(input_stamp(packet) == task['review_input_sha256'], '审查包与派发授权不符', 'hub_corrupt')


def slot_context(packet):
    slot = packet["slot"]
    return dict(rules_sha256=packet["rules_sha256"], paths=list(packet.get("paths", slot["paths"])),
                review_plan=dict(round_number=packet["round_number"],
                                 parent_adjudications={slot["slot_id"]: packet["parent_adjudications"]},
                                 assigned_previous_findings={slot["slot_id"]: packet["assigned_previous_findings"]}))


def page_context(page):
    return dict(rules_sha256=page["rules_sha256"],
                review_plan=dict(round_number=page["round_number"], boundaries=page.get("boundaries", []),
                                 parent_adjudications={"boundary": page["parent_adjudications"]},
                                 assigned_previous_findings={"boundary": page["assigned_previous_findings"]}))


def allowed(repo, path):
    repo = Path(repo)
    if path.is_relative_to(repo):
        tmp = repo / ".mdf/tmp"
        require(tmp in path.parents, f"拒绝越界路径：{path}", "hub_path")
        require(git(repo, "check-ignore", "-q", "--", str(path), check=False).returncode == 0,
                f"拒绝未忽略路径：{path}", "hub_path")


def checked_dir(raw, repo):
    require(isinstance(raw, str) and raw.strip(), "多页边界缺少授权目录", "hub_corrupt")
    path = Path(raw)
    require(path.is_absolute(), f"拒绝相对路径：{raw}", "hub_path")
    path = canonical(path)
    allowed(repo, path)
    require(path.is_dir(), "边界目录不存在或非目录", "hub_corrupt")
    return path


def checked_file(directory, name, repo):
    path = canonical(directory / name)
    allowed(repo, path)
    require(path.parent == directory, f"拒绝路径别名或 symlink：{path}", "hub_path")
    if path.exists():
        require(stat.S_ISREG(path.lstat().st_mode), f"边界文件须为普通文件：{path}", "hub_path")
    else:
        require(False, f"缺少边界文件：{name}", "hub_corrupt")
    return path


def read_object(path):
    try:
        value = json.loads(path.read_bytes())
    except (OSError, ValueError):
        require(False, f"无法读取边界输入：{path.name}", "hub_corrupt")
    require(isinstance(value, dict), f"边界输入须为对象：{path.name}", "hub_corrupt")
    return value


def load_pages(task, payload, packet):
    require(type(packet.get("total_pages")) is int and packet["total_pages"] > 1, "多页索引页数无效", "hub_corrupt")
    modes = [key for key in ("pages", "pages_sha256") if key in packet]
    require(len(modes) == 1, "多页索引须恰有 pages 或 pages_sha256", "hub_corrupt")
    sealed(packet)
    require(isinstance(packet.get("rules_sha256"), str) and isinstance(packet.get("plan_sha256"), str),
            "多页索引缺少规则或计划指纹", "hub_corrupt")
    require(packet["rules_sha256"] == task.get("rules_fingerprint")
            and packet["plan_sha256"] == task.get("plan_sha256"),
            "多页索引与任务规则或计划指纹不符", "hub_corrupt")
    directory = checked_dir(payload.get("boundary_dir"), task["local"]["owner"])
    total = packet["total_pages"]
    names = ["boundary-packet.json", *[f"boundary-{i}.json" for i in range(1, total + 1)]]
    files = [checked_file(directory, name, task["local"]["owner"]) for name in names]
    require({path.name for path in directory.glob("boundary-*.json")} == set(names), "边界输入文件集合不符", "hub_corrupt")
    index = read_object(files[0])
    require(digest(index) == digest(packet), "磁盘索引与授权不符", "hub_corrupt")
    pages = []
    stamps = []
    for i, file in enumerate(files[1:], 1):
        page = sealed(read_object(file), "分页输入损坏")
        require(isinstance(page.get("expected_boundary_ids"), list)
                and isinstance(page.get("assigned_previous_findings"), list) and isinstance(page.get("parent_adjudications"), dict)
                and type(page.get("round_number")) is int, "分页输入损坏", "hub_corrupt")
        require(type(page.get("page_index")) is int and page["page_index"] == i
                and type(page.get("total_pages")) is int and page["total_pages"] == total
                and page.get("rules_sha256") == packet["rules_sha256"]
                and page.get("plan_sha256") == packet["plan_sha256"], "分页元数据与授权不符", "hub_corrupt")
        pages.append(page)
        stamps.append(page["packet_sha256"])
    if "pages" in packet:
        require(stamps == packet["pages"], "分页指纹与授权列表不符", "hub_corrupt")
    else:
        require(digest(stamps) == packet["pages_sha256"], "分页指纹与授权总摘要不符", "hub_corrupt")
    return pages


def check_slot(packet, row):
    sealed(packet)
    require(isinstance(packet.get("slot"), dict) and "assigned_previous_findings" in packet
            and isinstance(packet.get("parent_adjudications"), dict) and "round_number" in packet and "rules_sha256" in packet, "审查授权输入损坏", "hub_corrupt")
    body = take_receipt(row, packet)
    validate_slot(slot_context(packet), packet["slot"], body, packet_only=True)


def check_boundary(task, payload, packet, row):
    if "boundary_dir" in payload:
        require(not (type(packet.get("total_pages")) is int and packet.get("total_pages") == 1
                     and packet.get("page_index") == 1), "多页授权与单页 packet 矛盾", "hub_corrupt")
        pages = load_pages(task, payload, packet)
        validate_pages_receipt(page_context(pages[0]), pages, row, packet_only=True)
        return
    require(type(packet.get("page_index")) is int and packet["page_index"] == 1
            and type(packet.get("total_pages")) is int and packet["total_pages"] == 1,
            "单页边界授权形态无效", "hub_corrupt")
    sealed(packet)
    require("expected_boundary_ids" in packet and "assigned_previous_findings" in packet
            and isinstance(packet.get("parent_adjudications"), dict) and "round_number" in packet and "rules_sha256" in packet, "审查授权输入损坏", "hub_corrupt")
    if isinstance(row, dict):
        if "page_index" in row:
            fail(child("$", "page_index"), "为额外字段")
        if "pages" in row:
            fail(child("$", "pages"), "为额外字段")
    body = take_receipt(row, packet)
    validate_boundary(page_context(packet), body, packet["expected_boundary_ids"],
                      packet["assigned_previous_findings"], packet_only=True)


def check_submit_review(root, task, row):
    payload = envelope(root, task)["shared"]["payload"]
    packet = payload.get("packet")
    verify_input(task, packet)
    if task["kind"] == "code-review":
        require(isinstance(packet, dict), "审查授权输入损坏", "hub_corrupt")
        if "layers" in packet:
            check_dirty_review(root, task, row)
            return
        check_slot(packet, row)
        return
    require(task["kind"] == "code-review-boundary" and isinstance(packet, dict), "审查授权输入损坏", "hub_corrupt")
    check_boundary(task, payload, packet, row)

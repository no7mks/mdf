"""事实页复核记录。读检查绑定 HEAD，写操作绑定独立 index 中的待提交树。"""
from contextlib import contextmanager
import json
import os
import posixpath
import re
import shutil
import subprocess
from pathlib import Path
from tempfile import NamedTemporaryFile, TemporaryDirectory

from mdf_core.inspection.evidence_anchors import from_key, declarations
from mdf_core.inspection.evidence_snapshot import Snapshot, Fingerprints
from mdf_core.foundation.constants import FACT_ROOTS
from mdf_core.foundation.errors import MDFError, add_finding, emit
from mdf_core.foundation.paths import EVIDENCE_LOCK, is_evidence_lock
from mdf_core.workspace.gitutil import GitPathIndex, repo_path, require_git_root, run

HEADER = {"format": "evidence-lock", "schema_version": 3}
FIELDS = {"document", "document_oid", "evidence", "anchor", "fingerprint"}


def invalid(message):
    return MDFError(message, code="evidence_lock.invalid")


def normalized(raw):
    if not isinstance(raw, str) or not raw.strip() or "\0" in raw or raw.startswith("/"):
        raise invalid("需要仓库相对路径")
    try:
        raw.encode("utf-8")
    except UnicodeError as exc:
        raise invalid("路径必须是 UTF-8") from exc
    name = posixpath.normpath(raw)
    if name in {".", ".mdf", ".."} or name.startswith("../") or is_evidence_lock(name):
        raise invalid(f"禁止自引用或越界路径：{raw}")
    return name


def fact_name(name):
    return name.endswith(".md") and any(name.startswith(root + "/") for root in FACT_ROOTS)


def unique_fields(pairs):
    data = dict(pairs)
    if len(data) != len(pairs):
        raise invalid("JSON 字段重复")
    return data


def parse(data):
    try:
        lines = data.decode("utf-8").split("\n")
        if lines[-1] == "":
            lines.pop()
        if not lines:
            raise invalid("缺少 header")
        header = json.loads(lines[0], object_pairs_hook=unique_fields)
        if header != HEADER or type(header["schema_version"]) is not int:
            raise invalid("header 或 schema_version 无效")
        records = {}
        previous = None
        for line in lines[1:]:
            row = json.loads(line, object_pairs_hook=unique_fields)
            if not isinstance(row, dict) or row.keys() != FIELDS or not all(isinstance(x, str) for x in row.values()):
                raise invalid("需要 document/document_oid/evidence/anchor/fingerprint 五字段，请删除 .mdf/evidence.lock 并重新复核生成")
            doc, ref, name = key = row["document"], row["evidence"], row["anchor"]
            oids = doc_oid, fp = row["document_oid"], row["fingerprint"]
            try:
                from_key(ref, name)
            except MDFError as exc:
                raise invalid(str(exc)) from exc
            oid_re = "[0-9a-f]{40}|[0-9a-f]{64}"
            valid_fp = (re.fullmatch(oid_re, fp) and len(fp) == len(doc_oid) if name == "content"
                        else re.fullmatch("sha256:[0-9a-f]{64}", fp))
            if (not fact_name(doc) or any(normalized(p) != p for p in (doc, ref))
                    or previous is not None and previous >= key or not re.fullmatch(oid_re, doc_oid) or not valid_fp):
                raise invalid(f"路径、顺序或指纹无效：{key}")
            records[key] = oids
            previous = key
        return records
    except (ValueError, RecursionError) as exc:
        raise invalid(f"JSONL 无效：{exc}") from exc


def encode(records):
    lines = [json.dumps(HEADER)]
    for (doc, ref, anchor), (doc_oid, fp) in sorted(records.items()):
        lines.append(json.dumps(dict(document=doc, document_oid=doc_oid, evidence=ref, anchor=anchor, fingerprint=fp),
                                ensure_ascii=False, separators=(",", ":")))
    return ("\n".join(lines) + "\n").encode()


def read_lock(repo):
    path = repo / EVIDENCE_LOCK
    if path.parent.is_symlink() or path.is_symlink() or path.exists() and not path.is_file():
        raise invalid("evidence.lock 必须是仓库内的普通文件")
    return path.read_bytes() if path.exists() else None


def matches(key, pair, tree):
    doc, ref, name = key
    if tree.entries.get(doc, (None, None))[1] != pair[0]:
        return False
    try:
        return tree.fingerprint(from_key(ref, name)) == pair[1]
    except (MDFError, OSError):
        return False


def verified(repo, findings, index, tracked, check_staleness, staged):
    try:
        data = read_lock(repo)
        if data is None:
            if check_staleness and (EVIDENCE_LOCK in staged or tracked(repo / EVIDENCE_LOCK) and index.dirty(repo / EVIDENCE_LOCK)):
                raise invalid("evidence.lock 已删除但未提交")
            return set()
        records = parse(data)
        if not check_staleness:
            return set()
        if not tracked(repo / EVIDENCE_LOCK):
            raise invalid("evidence.lock 未被 Git 跟踪")
        if EVIDENCE_LOCK in staged or index.dirty(repo / EVIDENCE_LOCK):
            raise invalid("evidence.lock 有未提交改动")
        tree = Snapshot(repo, "HEAD")
        return {key for key, pair in records.items() if matches(key, pair, tree) and staged.isdisjoint(key[:2])}
    except (MDFError, OSError) as exc:
        add_finding(findings, "evidence_lock.invalid", str(exc), EVIDENCE_LOCK)
        return set()


def affected(repo, base):
    try:
        before = subprocess.run(["git", "--no-replace-objects", "show", f"{base}:{EVIDENCE_LOCK}"], cwd=repo, capture_output=True)
        old = {} if before.returncode else parse(before.stdout)
        current = read_lock(repo)
        new = {} if current is None else parse(current)
    except (MDFError, OSError, UnicodeError):
        return None  # 无法证明差异范围，复查全部事实页。
    return {key[0] for key in old.keys() | new.keys() if old.get(key) != new.get(key)}


@contextmanager
def target_tree(repo):
    source = run(["git", "rev-parse", "--git-path", "index"], cwd=repo).stdout.strip()
    with TemporaryDirectory(prefix="mdf-index-") as tmp:
        index = Path(tmp) / "index"
        shutil.copyfile(repo / source, index)
        objects = Path(tmp) / "objects"
        objects.mkdir()
        original = run(["git", "rev-parse", "--git-path", "objects"], cwd=repo).stdout.strip()
        alternates = [str((repo / original).resolve())]
        if os.environ.get("GIT_ALTERNATE_OBJECT_DIRECTORIES"):
            alternates.append(os.environ["GIT_ALTERNATE_OBJECT_DIRECTORIES"])
        env = {**os.environ, "GIT_INDEX_FILE": str(index), "GIT_OBJECT_DIRECTORY": str(objects),
               "GIT_ALTERNATE_OBJECT_DIRECTORIES": os.pathsep.join(alternates)}
        for args in (("update-index", "--force-remove", "--", EVIDENCE_LOCK), ("write-tree",)):
            result = subprocess.run(["git", *args], cwd=repo, env=env, capture_output=True, text=True)
            if result.returncode:
                raise invalid(result.stderr.strip())
        yield Snapshot(repo, result.stdout.strip(), env)


def record_pair(repo, args, tree):
    from mdf_core.inspection.validate_evidence import _is_record, fact_documents
    from mdf_core.foundation.yamlutil import read_frontmatter

    if run(["git", "rev-parse", "HEAD"], cwd=repo).stdout.strip() != args.head:
        raise invalid("--head 与当前 HEAD 不一致")
    doc, ref = normalized(args.document), normalized(args.evidence)
    facts = set(fact_documents(repo))
    if not fact_name(doc) or repo / doc not in facts or repo / ref in facts or _is_record(ref):
        raise invalid("必须指定事实页与非记录、非事实页的 evidence")
    index = GitPathIndex(repo)
    for name in (doc, ref):
        path = repo / name
        if name not in tree.entries or not path.exists() or path.resolve() != path or index.dirty(path):
            raise invalid(f"路径必须已跟踪、存在且 clean：{name}")
    metadata, _ = read_frontmatter(repo / doc)
    choices = {a.lock_key: a for a in declarations(metadata, doc) if a.path == ref}
    if args.anchor not in choices:
        raise invalid(f"事实页未声明此锚点，请显式指定 --anchor，可选 {sorted(choices)}")
    return (doc, ref, args.anchor), (tree.entries[doc][1], tree.fingerprint(choices[args.anchor]))


def redundant(repo, key, pair, history, fingerprints):
    doc, ref, name = key
    if name == "content":
        return False
    last = history.last_commit(repo / doc)
    if not last:
        return False
    try:
        return fingerprints.snapshot(last).fingerprint(from_key(ref, name)) == pair[1]
    except MDFError:
        return False


def declared_in_tree(key, tree):
    from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
    doc, ref, name = key
    try:
        text = tree.text(doc)
        start, end, _ = frontmatter_span(text)
        return any(a.path == ref and a.lock_key == name for a in declarations(parse_yaml(text[start:end]), doc))
    except MDFError:
        return False


def conflict_records(repo):
    entries = run(["git", "ls-files", "-u", "-z"], cwd=repo).stdout
    if not entries:
        return None
    if not any((repo / run(["git", "rev-parse", "--git-path", name], cwd=repo).stdout.strip()).is_file()
               for name in ("MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD")):
        raise invalid("当前不在 merge、cherry-pick 或 revert 中")
    records = []
    for entry in filter(None, entries.split("\0")):
        header, name = entry.split("\t", 1)
        mode, oid, stage = header.split()
        if not is_evidence_lock(name):
            raise invalid(f"请先解决其他冲突：{name}")
        if stage in {"2", "3"}:
            if mode not in {"100644", "100755"}:
                raise invalid("冲突侧必须为普通文件")
            blob = subprocess.run(["git", "--no-replace-objects", "cat-file", "blob", oid], cwd=repo, capture_output=True)
            if blob.returncode:
                raise invalid(blob.stderr.decode(errors="replace").strip())
            records.extend(parse(blob.stdout).items())
    return records


def command_evidence_lock(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    path = repo / EVIDENCE_LOCK
    original = read_lock(repo)
    conflict = conflict_records(repo) if args.action == "resolve" else None
    if conflict is None and run(["git", "ls-files", "-u"], cwd=repo).stdout:
        raise invalid("请先解决 index 冲突")
    with target_tree(repo) as tree:
        update(repo, args, path, original, conflict, tree)


def update(repo, args, path, original, conflict, tree):
    records = parse(original) if original is not None and conflict is None else {}
    if args.action == "record":
        key, pair = record_pair(repo, args, tree)
        records[key] = pair
    else:
        dirty = run(["git", "diff", "--name-only", "--no-renames", "-z", "--", *FACT_ROOTS], cwd=repo)
        new = run(["git", "ls-files", "--others", "--exclude-standard", "-z", "--", *FACT_ROOTS], cwd=repo)
        if any(fact_name(name) for name in (dirty.stdout + new.stdout).split("\0")):
            raise invalid("请先暂存改动或删除的事实页")
        items = records.items() if conflict is None else conflict
        history, fingerprints = GitPathIndex(repo), Fingerprints(repo)
        records = {key: pair for key, pair in items if matches(key, pair, tree) and declared_in_tree(key, tree)
                   and (args.action != "prune" or not redundant(repo, key, pair, history, fingerprints))}
    data = encode(records) if original is not None or records or conflict is not None else None
    changed = data != original
    if changed and not args.dry_run:
        with NamedTemporaryFile(dir=path.parent, delete=False) as output:
            pending = Path(output.name)
            try:
                output.write(data)
                output.close()
                with target_tree(repo) as current:
                    if read_lock(repo) != original or tree.ref != current.ref:
                        raise invalid("写入前输入已变化")
                if args.action == "record":
                    record_pair(repo, args, tree)
                pending.replace(path)
            finally:
                pending.unlink(missing_ok=True)
    if args.action == "resolve" and data is not None:
        run(["git", "add", "--", EVIDENCE_LOCK], cwd=repo)
    emit({"ok": True, "operation": "evidence-lock", "action": args.action, "changed": changed, "records": len(records)})

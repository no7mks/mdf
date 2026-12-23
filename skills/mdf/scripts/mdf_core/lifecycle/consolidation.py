"""交付材料、对象状态和版本聚合的统一完成入口。"""
import contextlib
import io
import json

from mdf_core.foundation.errors import MDFError, emit
from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.lifecycle.stage_route import parse_items, _tick
from mdf_core.workspace.gitutil import branch_details, current_branch, ensure_clean, repo_path, require_git_root
from mdf_core.workspace.merge_policy import git, sha, ancestor
from mdf_core.workspace.squash import common_dir


def record_path(repo, source):
    return common_dir(repo) / "mdf/consolidate" / (source + ".json")


def pending_attempt(repo, source):
    path = record_path(repo, source)
    return path.is_file() and read_json(path).get("pending") is True


def mark_pending(repo, source):
    path = record_path(repo, source)
    state = read_json(path) if path.is_file() else {}
    kept = {key: state[key] for key in ("identity", "proofs") if key in state}
    write_json(path, {**state, **kept, "pending": True})


def require_consolidated(repo, source):
    from mdf_core.lifecycle.catchup import require_completed_attempt
    require_completed_attempt(repo, source)
    path = record_path(repo, source)
    state = read_json(path) if path.is_file() else {}
    head = state.get("head")
    if state.get("pending") or not head or git(repo, "cat-file", "-e", head, check=False).returncode:
        raise MDFError("先执行 consolidate 收敛交付材料", code="consolidation_required")
    changed = git(repo, "diff", "--name-only", head, "HEAD").stdout.splitlines()
    if changed:
        raise MDFError("consolidate 后有新增内容，完成增量验收并重新 consolidate", code="consolidation_required")
    return head


def validate_candidate(repo, source, head):
    """在已提交的候选上执行与 IG 相同的全库检查。"""
    from mdf_core.commands_misc import validation_payload
    from mdf_core.lifecycle.target_integration import require_current_head
    if branch_details(source, repo=repo)["kind"] not in {"feature", "bugfix", "release", "hotfix"}:
        return {}
    require_current_head(repo, source, head)
    result, code = validation_payload(repo, "strict")
    require_current_head(repo, source, head)
    reviewed = {"head": head, "findings": result["findings"]}
    if code:
        raise MDFError("交付候选未通过 validate --level strict", code="post_validation_failed", details=reviewed)
    return reviewed


def require_strict_candidate(repo, source, head):
    if branch_details(source, repo=repo)["kind"] == "adhoc":
        return
    path = record_path(repo, source)
    receipt = read_json(path)
    if receipt.get("strict", {}).get("head") != head:
        reviewed = validate_candidate(repo, source, head)
        write_json(path, {**receipt, "strict": reviewed})


def update_child_objects(repo, root, data):
    from mdf_core.foundation.yamlutil import read_frontmatter, set_frontmatter_field
    from mdf_core.lifecycle.closeout_objects import active_objects
    path = root / "CHANGE.md"
    if not path.is_file():
        raise MDFError("consolidate 需要本次 CHANGE.md", code="missing_change")
    change, _ = read_frontmatter(path)
    if change.get("source_branch") != data["branch"]:
        raise MDFError("Change 与交付分支不符", code="invalid_change")
    objects = active_objects(repo)
    owned = set()
    if any(key not in objects or objects[key][0] != 'bug' or objects[key][2].get('status') not in ('open', 'fixed', 'closed')
           for key in change.get('fixed', [])):
        raise MDFError("修复 outcome 与 Bug 状态不符", code="invalid_change")
    if any(objects[key][2]['status'] == 'open' for key in change.get('fixed', [])):
        from .archive_proof import verify_fixed_report
        verify_fixed_report(repo, data, sha(repo, 'HEAD'), read_json(root / 'verification-report.json'))
    proposal = data.get("proposal")
    if proposal:
        if change.get("proposals") != [proposal] or proposal not in objects:
            raise MDFError("Change 必须引用本次唯一 PRP", code="invalid_proposal")
        kind, path, meta = objects[proposal]
        if kind != "proposal" or meta.get("status") not in {"ready", "implemented"}:
            raise MDFError("PRP 尚未就绪或状态不符", code="invalid_proposal")
        path.write_text(set_frontmatter_field(path.read_text(), "status", "implemented"))
        owned.add(path.relative_to(repo).as_posix())
    for identifier in change.get("fixed", []):
        if identifier not in objects:
            raise MDFError("Change 引用了不存在的 Bug", code="invalid_change")
        kind, path, meta = objects[identifier]
        if kind != "bug" or meta.get("status") not in {"open", "fixed", "closed"}:
            raise MDFError("修复 outcome 与 Bug 状态不符", code="invalid_change")
        if meta["status"] == "open":
            report = read_json(root / "verification-report.json")
            if report.get("all_passed") is not True:
                raise MDFError("更新 fixed 需要通过的验收证据", code="verification_report_not_reusable")
            path.write_text(set_frontmatter_field(path.read_text(), "status", "fixed"))
            owned.add(path.relative_to(repo).as_posix())
    return owned


def release_paths(repo, result, version):
    owned = {"CHANGELOG.md", ".mdf/manifest.yaml", f"changes/{version}/CHANGE.md", f"changes/{version}/delivery.json"}
    if (repo / "changes" / version / "commit-notes.json").is_file():
        owned.update(f"changes/{version}/{name}" for name in ("commit-notes.json", "release-reconciliation.md"))
    owned.update(result.get("rewrites", []))
    from mdf_core.lifecycle.closeout_objects import active_objects
    objects = active_objects(repo)
    for identifiers in result.get("outcomes", {}).values():
        for identifier in identifiers:
            if identifier in objects:
                owned.add(objects[identifier][1].relative_to(repo).as_posix())
    for move in result.get("moves", []):
        source, target = move["from"], move["to"]
        for path in filter(None, git(repo, "ls-files", "-z", "--", source).stdout.split("\0")):
            owned.add(path)
            owned.add(target + path[len(source):])
    return owned



def commit_materials(repo, source, start_head, changed):
    """只为固定 parent 与预期 index tree 写 receipt，失败回到增量验收。"""
    from mdf_core.lifecycle.catchup import reopen_attempt
    try:
        if current_branch(repo) != source or sha(repo, "HEAD") != start_head:
            raise MDFError("consolidate 期间工作分支变化，保留现场重新增量验收", code="consolidation_required")
        if changed:
            git(repo, "add", "-A", "--", *changed)
            expected_tree = git(repo, "write-tree").stdout.strip()
            staged = set(git(repo, "diff", "--name-only", start_head, expected_tree).stdout.splitlines())
            if staged - set(changed):
                raise MDFError("consolidate index 夹带其他改动，保留现场重新验收", code="consolidation_required")
            git(repo, "commit", "--only", "-m", "docs(delivery): 收敛交付材料与对象记录", "--", *changed)
            head = sha(repo, "HEAD")
            parents = git(repo, "show", "-s", "--format=%P", head).stdout.split()
            tree = git(repo, "rev-parse", f"{head}^{{tree}}").stdout.strip()
            if parents != [start_head] or tree != expected_tree:
                raise MDFError("consolidate 提交夹带未验收变化，保留现场重新验收", code="consolidation_required")
        else:
            head = start_head
        if current_branch(repo) != source or sha(repo, "HEAD") != head:
            raise MDFError("consolidate 完成前工作分支变化，重新验收", code="consolidation_required")
        ensure_clean(repo)
    except Exception:
        reopen_attempt(repo, source, start_head)
        raise
    return head, expected_tree if changed else None


def consolidate(repo, args):
    from mdf_core.inspection.check_engine import check_payload
    ensure_clean(repo)
    source = current_branch(repo)
    start_head = sha(repo, "HEAD")
    root, data = locate(repo)
    from mdf_core.reviewing.material_pending import seal
    seal(repo, data)
    if data["branch"] != source:
        raise MDFError("该阶段须在交付 owner 工作分支执行", code="stage_branch")
    path = root / "objectives.md"
    text = path.read_text()
    items = parse_items(text)
    item = next((i for i in items if i["name"] == "consolidate"), None)
    if item is None:
        raise MDFError("objectives 缺少 consolidate", code="invalid_objectives")
    pending = [i["name"] for i in items[:items.index(item)] if not i["checked"]]
    if pending:
        raise MDFError("consolidate 前置未完成", code="stage_prerequisite", details={"pending": pending})
    from mdf_core.lifecycle.catchup import require_completed_attempt
    require_completed_attempt(repo, source)
    details = branch_details(source, repo=repo)
    if details["kind"] != "adhoc":
        from mdf_core.execution.coverage import valid_coverage
        from mdf_core.execution.verification import repo_verification
        path_report = root / "verification-report.json"
        report = read_json(path_report) if path_report.is_file() else {}
        if not valid_coverage(repo_verification(repo), source, report):
            raise MDFError("coverage 未通过或与当前配置不符", code="verification_report_not_reusable")
    versioned = details["kind"] in {"release", "hotfix"}
    version = details["version"] or data.get("version")
    result = None
    owned = set()
    reviewed_start = None
    if versioned and args.incremental:
        from mdf_core.reviewing.attempt import active
        from mdf_core.reviewing.history import verify_integration
        pending = active(repo, data)
        if pending and pending[1].get('checked_review') and pending[1].get('review_bound'):
            from pathlib import Path
            state = pending[1]
            run = Path(state['review_binding']['run_dir'])
            verified = read_json(run / 'verification.json')
            if verified['checked_head'] == start_head and digest(verified) == state['checked_review']:
                verify_integration(repo, run, start_head, replay=True)
                reviewed_start = start_head
    if versioned:
        if not (repo / "changes" / str(version) / "CHANGE.md").exists():
            from mdf_core.lifecycle.commands_release import release_closeout
            args.require_release_notes = True
            with contextlib.redirect_stdout(io.StringIO()) as captured:
                release_closeout(repo, args)
            result = json.loads(captured.getvalue())
            owned.update(release_paths(repo, result, result["version"]))
    else:
        owned.update(update_child_objects(repo, root, data))
    root, data = locate(repo)
    version = details["version"] or data.get("version")
    if versioned:
        from mdf_core.lifecycle.closeout_render import changelog_excerpt
        changelog_excerpt((repo / "CHANGELOG.md").read_text(), version)
    pending_page = None
    if versioned and result is None:
        archive = root / "commit-notes.json"
        archive_path = archive.relative_to(repo).as_posix()
        additions = git(repo, "log", "--reverse", "--diff-filter=A", "--format=%H", "--", archive_path).stdout.split()
        if archive.is_file() or additions or getattr(args, "commit_notes_json", None):
            if not archive.is_file() or not additions:
                raise MDFError("锁定轮缺少首次归档的 commit-notes", code="invalid_reconciliation")
            from mdf_core.lifecycle.release_commits import validate_notes
            from mdf_core.foundation.yamlutil import read_frontmatter
            notes = read_json(archive)
            previous = read_frontmatter(root / "CHANGE.md")[0]["previous_version"]
            base = sha(repo, f"refs/tags/v{previous}") if previous != "none" else notes["base"]
            recorded = additions[0]
            if (json.loads(git(repo, "show", f"{recorded}:{archive_path}").stdout) != notes
                    or not ancestor(repo, notes["head"], recorded)):
                raise MDFError("锁定轮的 commit-notes 与首次归档不符", code="invalid_reconciliation")
            validate_notes(repo, notes, base, notes["head"])
            if args.commit_notes_json and json.loads(args.commit_notes_json) != notes:
                raise MDFError("锁定轮须复用已归档的 commit-notes", code="invalid_reconciliation")
    if versioned and (result is None or details["kind"] == "hotfix"):
        from mdf_core.documents.release_notes import prepare_release_notes
        pending_page = prepare_release_notes(repo, str(version), required=details["kind"] == "release")
    if result is None:
        checked, code = check_payload(repo, "closeout", "branch", base=data["start_commit"])
        if code:
            raise MDFError("consolidate 文档检查未通过，保留材料供修复", code="post_validation_failed",
                           details={"findings": checked["findings"]})
    if pending_page:
        rel, page = pending_page
        destination = repo / rel
        if not destination.is_file() or destination.read_text(encoding="utf-8") != page:
            destination.write_text(page, encoding="utf-8")
        owned.add(rel)
    path = root / "objectives.md"
    text = path.read_text()
    item = next(i for i in parse_items(text) if i["name"] == "consolidate")
    path.write_text(_tick(text, item, "consolidate", {}))
    owned.add(path.relative_to(repo).as_posix())
    from mdf_core.lifecycle.commands_release import written_paths
    changed = written_paths(repo)
    foreign = sorted(set(changed) - owned)
    if foreign:
        from mdf_core.lifecycle.catchup import reopen_attempt
        reopen_attempt(repo, source, start_head)
        raise MDFError("出现本次 consolidate 之外的改动，保留现场", code="unrelated_staged_changes", details={"paths": foreign})
    head, expected_tree = commit_materials(repo, source, start_head, changed)
    receipt = {"head": head, "start_head": start_head, "version": version, "incremental": args.incremental}
    record = record_path(repo, source)
    try:
        reviewed = validate_candidate(repo, source, head)
    except MDFError as exc:
        if exc.code == "post_validation_failed":
            mark_pending(repo, source)
        else:
            from mdf_core.lifecycle.catchup import reopen_attempt
            reopen_attempt(repo, source, start_head)
        raise
    if reviewed:
        receipt["strict"] = reviewed
    from mdf_core.lifecycle.consolidate_proof import attach_receipt, inherited_proofs, receipt_identity, write_proof
    try:
        ident = receipt_identity(repo, data)
        if details["kind"] in {"feature", "bugfix", "release", "hotfix"} and head != start_head:
            ensure_clean(repo)
            if current_branch(repo) != source or sha(repo, "HEAD") != head:
                raise MDFError("strict 后现场变化", code="consolidation_required")
            proofs, ident = write_proof(repo, data, start_head=start_head, head=head, expected_tree=expected_tree,
                                        incremental=args.incremental, reviewed=reviewed, release=result, page=pending_page,
                                        kind=details["kind"], version=version, args=args)
        else:
            proofs = inherited_proofs(repo, source, ident)
        attach_receipt(receipt, proofs, ident)
        if versioned:
            from .archive_proof import release_inputs
            prior = read_json(record) if record.exists() else {}
            if prior.get('identity') != ident:
                prior = {}
            if reviewed_start:
                prior = dict(prior, head=reviewed_start)
            receipt['input_proofs'] = release_inputs(repo, data, start_head, head, version, result, pending_page, reviewed, prior, receipt)
        write_json(record, receipt)
        if versioned:
            from mdf_core.reviewing.material_records import retain_receipt
            retain_receipt(repo, data, receipt)
    except (MDFError, OSError) as exc:
        mark_pending(repo, source)
        paths = sorted(p for p in owned if p.startswith("docs/proposals/"))
        details = getattr(exc, "details", None) or {}
        left, right = details.get('left', start_head), details.get('head', head)
        raise MDFError(f"{left}..{right} {paths} 证明或回执写入失败，保留现场并核对原件后增量收敛：{exc}",
                       code="consolidation_required", details=getattr(exc, "details", None)) from exc
    if not args.incremental:
        from mdf_core.lifecycle.target_integration import state_path
        integration_path = state_path(repo, source)
        state = read_json(integration_path) if integration_path.is_file() else {}
        if not state.get("target") or state.get("accepted_head"):
            write_json(integration_path, {"base": head})
    return {"completed": True, "head": head, "release": result, **({"strict": reviewed} if reviewed else {})}


def command_consolidate(args):
    from mdf_core.lifecycle.pull_finish import finish_lock
    repo = repo_path(args.repo)
    require_git_root(repo)
    with finish_lock(repo):
        result = consolidate(repo, args)
    emit({"ok": True, "operation": "consolidate", **result})

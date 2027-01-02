"""Run the Git examples from the distributed References in disposable repositories."""

import os
import re
import shlex
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

REFERENCES = Path(__file__).resolve().parents[1] / "skills/mdf/references"


def examples():
    commands = {}
    for name in ("git-scope", "github-flow", "pr-observe"):
        text = (REFERENCES / f"{name}.md").read_text(encoding="utf-8")
        for block in re.findall(r"^```sh\n(.*?)^```$", text, re.M | re.S):
            label = re.match(r"# cmd: ([\w-]+)\n", block)
            if not label or label[1] in commands:
                raise ValueError(f"Missing or duplicate command ID in {name}: {block}")
            commands[label[1]] = block
    return {k: v for k, v in commands.items() if "\ngh " not in v}


class GitFlow(unittest.TestCase):
    commands = examples()
    used = set()

    @classmethod
    def tearDownClass(cls):
        missing = cls.commands.keys() - cls.used
        if missing:
            raise AssertionError(f"Untested Git examples: {sorted(missing)}")

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.repo = self.root / "local"
        self.remote = self.root / "remote.git"
        self.wt = self.root / "other worktree"
        self.msg = self.root / "message"
        self.msg.write_text("Combined change\n")
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        self.env.update(
            HOME=str(self.root), XDG_CONFIG_HOME=str(self.root),
            GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_ATTR_NOSYSTEM="1",
            GIT_TERMINAL_PROMPT="0", GIT_EDITOR="false", GIT_ALLOW_PROTOCOL="file", LC_ALL="C",
            GIT_AUTHOR_NAME="Test", GIT_AUTHOR_EMAIL="test@example.org",
            GIT_COMMITTER_NAME="Test", GIT_COMMITTER_EMAIL="test@example.org",
        )
        self.git("init", "-b", "trunk", self.repo, cwd=self.root)
        self.git("init", "--bare", "-b", "trunk", self.remote)
        self.git("remote", "add", "upstream", self.remote)
        (self.repo / ".gitignore").write_text("cache\n")
        self.base = self.change("fixed")
        self.git("push", "upstream", "trunk")

    def execute(self, args, cwd=None, fail=False, **variables):
        env = self.env | {key: str(value) for key, value in variables.items()}
        p = subprocess.run(args, cwd=cwd or self.repo, env=env, text=True, capture_output=True)
        self.assertEqual(p.returncode != 0, fail, f"{args}\nexit {p.returncode}\n{p.stdout}\n{p.stderr}")
        return p

    def git(self, *args, **options):
        return self.execute(["git", *args], **options).stdout.rstrip("\n")

    def example(self, name, **options):
        defaults = dict(REMOTE="upstream", TARGET="trunk", BRANCH="feature", WT=self.wt,
                        TARGET_WT=self.repo, T=self.base, MSG_FILE=self.msg)
        self.used.add(name)
        return self.execute(["sh", "-c", self.commands[name]], **(defaults | options))

    def cmd(self, name, **options):
        return self.example(name, **options).stdout.rstrip("\n")

    def rev(self, ref="HEAD", cwd=None):
        return self.git("rev-parse", "--verify", ref, cwd=cwd)

    def change(self, name, value=None, cwd=None):
        cwd = cwd or self.repo
        (cwd / name).write_text((value or name) + "\n")
        self.git("add", ".", cwd=cwd)
        self.git("commit", "-m", name, cwd=cwd)
        return self.rev(cwd=cwd)

    def clone(self, name, *args):
        path = self.root / name
        self.git("clone", "-o", "upstream", *args, self.remote.as_uri(), path)
        return path

    def snapshot(self, cwd):
        fetch = cwd / ".git/FETCH_HEAD"
        files = {f.name: f.read_bytes() for f in cwd.iterdir() if f.is_file()}
        return (self.git("show-ref", cwd=cwd), self.git("ls-files", "-s", cwd=cwd),
                fetch.read_bytes() if fetch.exists() else None, files)

    def scope(self, name, **options):
        cwd = options.get("cwd", self.repo)
        before = self.snapshot(cwd)
        result = self.cmd(name, **options)
        self.assertEqual(before, self.snapshot(cwd))
        return result

    def test_a01_against(self):
        self.git("switch", "-c", "feature")
        tip = self.change("feature")
        self.git("switch", "trunk")
        target = self.change("target")
        self.assertEqual(self.scope("resolve", REF="trunk"), target)
        self.assertEqual(self.scope("resolve", REF="feature"), tip)
        args = dict(BASE=target, HEAD_SHA=tip)
        diff = self.scope("net-diff", **args)
        self.assertIn("-target", diff)
        self.assertIn("+feature", diff)
        self.assertEqual(self.scope("history", **args), tip)
        self.assertEqual(self.scope("local-messages", **args), f"{tip} feature")
        self.scope("resolve", REF="missing", fail=True)
        self.git("tag", "feature")
        self.git("config", "core.warnAmbiguousRefs", "false")
        self.scope("resolve", REF="feature", fail=True)

    def test_a02_branch(self):
        target = self.change("target")
        self.git("switch", "-c", "feature", self.base)
        first = self.change("first")
        second = self.change("second")
        base = self.scope("branch-base", TARGET_SHA=target, HEAD_SHA=second)
        self.assertEqual(base, self.base)
        args = dict(BASE=base, HEAD_SHA=second)
        self.assertEqual(self.scope("history", **args).splitlines(), [second, first])
        diff = self.scope("net-diff", **args)
        self.assertIn("+first", diff)
        self.assertIn("+second", diff)
        self.assertNotIn("target", diff)
        self.cmd("integrate", T=target)
        merged = self.rev()
        self.assertEqual(self.scope("branch-base", TARGET_SHA=target, HEAD_SHA=merged), target)
        self.assertEqual(self.scope("net-diff", BASE=target, HEAD_SHA=merged), diff)
        tree = self.rev("HEAD^{tree}")
        other = self.git("commit-tree", tree, "-p", target, "-p", second, "-m", "opposite")
        self.scope("branch-base", TARGET_SHA=other, HEAD_SHA=merged, fail=True)
        unrelated = self.git("commit-tree", tree, "-m", "root")
        self.scope("branch-base", TARGET_SHA=unrelated, HEAD_SHA=merged, fail=True)
        self.git("switch", "-c", "undo", first)
        self.git("revert", "--no-edit", first)
        undo = self.rev()
        base = self.scope("branch-base", TARGET_SHA=target, HEAD_SHA=undo)
        self.assertEqual(self.scope("net-diff", BASE=base, HEAD_SHA=undo), "")
        self.assertEqual(self.scope("history", BASE=base, HEAD_SHA=undo).splitlines(), [undo, first])

    def test_a03_full(self):
        tip = self.change("added")
        (self.repo / "loose").touch()
        (self.repo / "fixed").write_text("edited")
        self.assertEqual(self.scope("full", HEAD_SHA=tip).splitlines(), [".gitignore", "added", "fixed"])
        self.assertEqual(self.scope("read-file", HEAD_SHA=tip, FILE="fixed"), "fixed")
        self.scope("read-file", HEAD_SHA=tip, FILE="loose", fail=True)

    def test_a04_release(self):
        self.git("tag", "-a", "line-1", "-m", "release")
        tip = self.change("next")
        self.git("tag", "line-2")
        base = self.scope("release-base", TAG="line-1")
        self.assertEqual(base, self.base)
        self.assertEqual(self.scope("history", BASE=base, HEAD_SHA=tip), tip)
        self.scope("release-base", TAG="missing", fail=True)
        empty = self.scope("first-base")
        diff = self.scope("net-diff", BASE=empty, HEAD_SHA=tip)
        for name in (".gitignore", "fixed", "next"):
            self.assertIn(f"+++ b/{name}", diff)
        self.assertEqual(self.scope("first-history", HEAD_SHA=tip).splitlines(), [tip, base])

    def test_a05_dirty(self):
        (self.repo / "cache").touch()
        for command in ("scope-status", "staged", "unstaged", "untracked"):
            self.assertEqual(self.scope(command), "")
        file = self.repo / "fixed"
        file.write_text("staged\n")
        self.git("add", "fixed")
        file.write_text("fixed\n")
        (self.repo / "loose").touch()
        self.assertIn("+staged", self.scope("staged"))
        self.assertIn("-staged", self.scope("unstaged"))
        self.assertEqual(self.scope("untracked"), "loose")
        self.assertIn("MM fixed", self.scope("scope-status"))
        file.unlink()
        self.assertIn("deleted file", self.scope("unstaged"))
        self.git("switch", "--orphan", "new", cwd=self.clone("empty"))
        unborn = self.root / "empty"
        (unborn / "new").write_text("new\n")
        self.git("add", "new", cwd=unborn)
        (unborn / "new").write_text("edit\n")
        self.assertIn("+new", self.scope("staged", cwd=unborn))
        self.assertIn("+edit", self.scope("unstaged", cwd=unborn))

    def test_a06_shallow(self):
        base = self.change("before")
        tip = self.change("after")
        self.git("push", "upstream", "trunk")
        shallow = self.clone("shallow", "--depth=2")
        (shallow / "fixed").write_text("dirty\n")
        before = self.snapshot(shallow)
        self.assertIn("incomplete", self.example("scope-depth", cwd=shallow).stderr)
        self.assertEqual(before, self.snapshot(shallow))
        diff = self.scope("net-diff", BASE=base, HEAD_SHA=tip, cwd=shallow)
        self.assertIn("+after", diff)
        self.assertNotIn("dirty", diff)
        self.scope("resolve", REF=self.base, cwd=shallow, fail=True)
        self.assertEqual(self.example("scope-depth").stderr, "")

    def test_pr_closure_queries(self):
        text = (REFERENCES / "pr-observe.md").read_text()
        for name, fields in (("view", {"title", "body", "headRefOid"}), ("closing", {"closingIssuesReferences"})):
            line = re.search(rf"^# cmd: {name}\n(.+)$", text, re.M)[1]
            args = shlex.split(line)
            self.assertLessEqual(fields, set(args[args.index("--json") + 1].split(",")))

    def test_partial_clone_local_reads(self):
        self.assertIn("git version", self.cmd("local-git"))
        tip = self.change("added")
        self.git("push", "upstream", "trunk")
        self.git("config", "uploadpack.allowFilter", "true", cwd=self.remote)
        self.git("config", "uploadpack.allowAnySHA1InWant", "true", cwd=self.remote)
        partial = self.clone("partial", "--filter=blob:none", "--no-checkout")
        trace = self.root / "trace"
        trace.touch()
        args = dict(cwd=partial, GIT_TRACE=trace, BASE=self.base, HEAD_SHA=tip, FILE="added")

        def missing():
            objects = self.git("rev-list", "--objects", "--all", "--missing=print", cwd=partial)
            return {line[1:] for line in objects.splitlines() if line.startswith("?")}

        before = missing()
        self.assertIn(self.rev("HEAD:added"), before)
        self.assertEqual(self.cmd("local-messages", **args), f"{tip} added")
        later = self.change("later")
        self.git("push", "upstream", "trunk")
        self.cmd("local-messages", fail=True, **(args | {"HEAD_SHA": later}))
        for command in ("net-diff", "read-file", "staged"):
            self.cmd(command, fail=True, **args)
            self.assertEqual(missing(), before)
            self.assertNotIn("upload-pack", trace.read_text())

        # Prove the remote works and the trace detects a real request.
        self.assertIn("+added", self.git("diff", self.base, tip, **args))
        self.assertIn("upload-pack", trace.read_text())
        self.assertLess(missing(), before)
        self.assertIn("+added", self.cmd("net-diff", **args))

    def test_shell_examples(self):
        text = (REFERENCES.parent / "intents/init.md").read_text()
        variable, command = re.search(r"Set `(\w+)` to each safe target in turn\. Run `([^`]+)`", text).groups()
        a = self.change("a")
        self.git("switch", "-c", "side", self.base)
        b = self.change("b")
        tree = self.rev("HEAD^{tree}")
        left = self.git("commit-tree", tree, "-p", a, "-p", b, "-m", "left")
        right = self.git("commit-tree", tree, "-p", b, "-p", a, "-m", "right")
        for shell in (["sh"], ["zsh", "-f"]):
            if not shutil.which(shell[0]):
                with self.subTest(shell=shell):
                    self.skipTest(f"{shell[0]} unavailable")
                continue
            for name, code in (("cache", 0), ("loose", 1)):
                with self.subTest(shell=shell, name=name):
                    check = f'{variable}="$1"; {command}'
                    p = self.execute([*shell, "-c", check, "init", name], fail=bool(code))
                    self.assertEqual(p.returncode, code)
            for target, code in ((a, 0), (right, 1)):
                with self.subTest(shell=shell, target=target):
                    p = self.execute([*shell, "-c", self.commands["branch-base"]],
                                     TARGET_SHA=target, HEAD_SHA=left, fail=bool(code))
                    self.assertEqual(p.returncode, code)
                    self.assertEqual(p.stdout, "" if code else a + "\n")
                    if code:
                        self.assertIn("Multiple merge bases", p.stderr)

    def test_squash_range_after_revert(self):
        self.git("switch", "-c", "feature")
        base = self.change("kept")
        for message in ("ordinary", "Closes " + "#42"):
            with self.subTest(message=message):
                (self.repo / "fixed").write_text("temporary")
                self.git("commit", "-am", message)
                change = self.rev()
                self.git("revert", "--no-edit", change)
                old = self.rev()
                self.cmd("push")
                self.assertEqual(self.rev(f"{base}^{{tree}}"), self.rev("HEAD^{tree}"))
                result = self.cmd("squash-range", BASE=base, OLD=old)
                self.assertEqual(result, "Same tree\n" + self.cmd("local-messages", BASE=base, HEAD_SHA=old))
                self.assertIn(f"{change} {message}", result)
                self.cmd("source-preserved", VERIFIED=self.source(), BASE=base, fail=True)
                self.assertEqual(self.rev(), old)
                self.assertEqual(self.source(), old)
                base = old
        self.cmd("squash-range", BASE="missing", OLD=old, fail=True)

    def test_a07_isolation(self):
        (self.repo / "fixed").write_text("staged\n")
        self.git("add", "fixed")
        (self.repo / "fixed").write_text("edited\n")
        refs, index, _, files = self.snapshot(self.repo)
        self.assertEqual(self.cmd("index"), "fixed")
        self.assertIn("upstream", self.cmd("identity"))
        tip = self.cmd("target")
        self.assertEqual(tip, self.base)
        fetched = (self.repo / ".git/FETCH_HEAD").read_bytes()
        self.assertEqual(fetched.split()[0].decode(), tip)
        self.cmd("isolate", T=tip)
        self.assertIn(str(self.wt), self.cmd("identity"))
        self.assertEqual(self.git("status", "--porcelain", cwd=self.wt), "")
        self.git("rev-parse", "--verify", "@{u}", cwd=self.wt, fail=True)
        self.cmd("isolate", WT=self.root / "duplicate", fail=True)
        paths = self.root / "paths"
        paths.write_bytes(b"mine [1]\0")
        (self.wt / "mine [1]").touch()
        (self.wt / "other").touch()
        self.git("add", "other", cwd=self.wt)
        self.cmd("commit", cwd=self.wt, PATHS_FILE=paths)
        self.assertEqual(self.git("diff", "--name-only", self.base, "feature"), "mine [1]")
        self.assertEqual(self.git("status", "--porcelain", cwd=self.wt), "A  other")
        expected = sorted([*refs.splitlines(), f"{self.rev('feature')} refs/heads/feature"])
        after, *state = self.snapshot(self.repo)
        self.assertEqual(sorted(after.splitlines()), expected)
        self.assertEqual(state, [index, fetched, files])
        self.assertEqual(self.rev(), self.base)

    def test_commit_staged_deletions_and_rename(self):
        (self.repo / "dir").mkdir()
        self.change("dir/one")
        self.change("dir/two")
        self.change("remove")
        self.change("edit")
        old = self.rev()
        self.git("switch", "-c", "feature")
        self.git("rm", "-r", "dir", "remove")
        self.git("mv", "fixed", "renamed")
        self.assertEqual(self.cmd("index").splitlines(), ["dir/one", "dir/two", "fixed", "remove", "renamed"])
        (self.repo / "new").touch()
        (self.repo / "edit").write_text("edited")
        (self.repo / "other").touch()
        self.git("add", "other")
        other = self.rev(":other")
        paths = self.root / "paths"
        paths.write_bytes(b"dir\0remove\0fixed\0renamed\0new\0edit\0")
        self.cmd("commit", PATHS_FILE=paths)
        self.assertEqual(self.git("diff", "--no-renames", "--name-status", old, "HEAD").splitlines(),
                         ["D\tdir/one", "D\tdir/two", "M\tedit", "D\tfixed", "A\tnew", "D\tremove", "A\trenamed"])
        self.assertEqual(self.cmd("index"), "other")
        self.assertEqual(self.rev(":other"), other)

    def test_commit_retry_deletion(self):
        self.git("switch", "-c", "feature")
        (self.repo / "fixed").unlink()
        paths = self.root / "paths"
        paths.write_bytes(b"fixed\0")
        hook = self.repo / ".git/hooks/pre-commit"
        hook.parent.mkdir(exist_ok=True)
        hook.write_text("#!/bin/sh\necho rejected >&2\nexit 1\n")
        hook.chmod(0o755)
        self.assertIn("rejected", self.example("commit", PATHS_FILE=paths, fail=True).stderr)
        self.assertEqual(self.cmd("index"), "fixed")
        hook.unlink()
        self.cmd("commit", PATHS_FILE=paths)
        self.assertEqual(self.git("diff", "--name-status", self.base, "HEAD"), "D\tfixed")
        self.assertEqual(self.cmd("index"), "")

    def test_commit_preflight(self):
        self.change("again")
        old = self.rev()
        self.git("switch", "-c", "feature")
        self.git("rm", "--cached", "fixed")
        self.git("rm", "again")
        (self.repo / "again").touch()
        (self.repo / "new").touch()
        paths = self.root / "paths"
        before = self.git("ls-files", "--stage")
        for entry in (b"\0", b"typo\0", b"new", b"./fixed\0", b"again\0"):
            with self.subTest(entry=entry):
                paths.write_bytes(b"new\0" + entry)
                result = self.example("commit", PATHS_FILE=paths, fail=True)
                self.assertTrue(result.stderr)
                self.assertEqual(self.git("ls-files", "--stage"), before)
                self.assertEqual(self.rev(), old)

    def test_a08_integration(self):
        target = self.change("forward")
        self.git("switch", "-c", "feature", self.base)
        self.cmd("integrate", T=target)
        self.assertEqual(self.git("show", "-s", "--format=%P"), f"{self.base} {target}")
        self.cmd("push")
        self.assertEqual(self.rev("feature", self.remote), self.rev())

    def squash(self, base, old, target):
        before = self.rev(f"{old}^{{tree}}")
        self.assertIn(old, self.cmd("candidates", OLD=old, T=target))
        self.assertEqual(self.cmd("squash-range", BASE=base, OLD=old), "Different trees")
        new = self.cmd("squash", OLD=old, BASE=base, T=target).splitlines()[-1]
        self.assertEqual(self.rev(), new)
        self.assertEqual(self.git("show", "-s", "--format=%P"), base)
        self.assertEqual(self.rev("HEAD^{tree}"), before)
        return new

    def source(self):
        sha, ref = self.cmd("source-tip").split()
        self.assertEqual(ref, "refs/heads/feature")
        return sha

    def test_a09_linear(self):
        self.git("switch", "-c", "feature")
        self.change("first")
        old = self.change("second")
        self.cmd("push")
        verified = self.source()
        self.cmd("source-in-history", VERIFIED=verified, OLD=old)
        self.cmd("source-preserved", VERIFIED=verified, BASE=self.base, fail=True)
        new = self.squash(self.base, old, self.base)
        self.cmd("push-lease", VERIFIED=verified, NEW=new)
        self.assertEqual(self.source(), new)
        self.git("switch", "-c", "local")
        self.git("push", "upstream", "local")
        self.change("three")
        tip = self.change("four")
        self.cmd("source-preserved", VERIFIED=new, BASE=new)
        combined = self.cmd("squash", BRANCH="local", OLD=tip, BASE=new).splitlines()[-1]
        self.assertEqual(self.rev("HEAD^"), new)
        self.assertEqual(self.rev("HEAD^{tree}"), self.rev(f"{tip}^{{tree}}"))
        self.cmd("push", BRANCH="local")
        self.assertEqual(self.rev("local", self.remote), combined)

        self.git("switch", "trunk")
        self.change("one")
        tip = self.change("two")
        self.cmd("squash", BRANCH="trunk", BASE=self.base, OLD=tip, fail=True)
        self.assertEqual(self.rev("trunk"), tip)

    def test_a10_partial(self):
        target = self.change("target")
        self.git("switch", "-c", "feature", self.base)
        first = self.change("first")
        self.cmd("integrate", T=target)
        merge = self.rev()
        second = self.change("second")
        tip = self.change("third")
        for base, old in ((first, tip), (second, tip), (merge, second)):
            self.cmd("squash", BASE=base, OLD=old, T=target, fail=True)
            self.assertEqual(self.rev(), tip)
        new = self.squash(merge, tip, target)
        self.assertEqual(self.rev(f"{new}^1^1"), first)
        self.assertEqual(self.rev(f"{new}^1^2"), target)
        self.git("revert", "--no-edit", new)
        empty = self.rev()
        self.cmd("squash", OLD=empty, BASE=merge, T=target, fail=True)
        self.assertEqual(self.rev(), empty)
        self.assertEqual(self.git("status", "--porcelain"), "")

    def test_a11_lease(self):
        self.git("switch", "-c", "feature")
        self.change("first")
        old = self.change("second")
        self.cmd("push")
        verified = self.source()
        new = self.squash(self.base, old, self.base)
        other = self.clone("collaborator", "-b", "feature")
        advanced = self.change("concurrent", cwd=other)
        self.git("push", "upstream", "feature", cwd=other)
        self.git("fetch", "--no-tags", "upstream", "feature")
        self.assertEqual(self.rev("upstream/feature"), advanced)
        self.cmd("push-lease", VERIFIED=verified, NEW=new, fail=True)
        self.assertEqual(self.source(), advanced)
        self.assertEqual(self.rev(), new)
        self.cmd("source-in-history", VERIFIED=advanced, OLD=old, fail=True)
        self.cmd("source-tip", BRANCH="absent", fail=True)
        self.git("switch", "-c", "absent")
        self.cmd("push-lease", BRANCH="absent", VERIFIED="", NEW=new, fail=True)
        self.git("show-ref", "--verify", "refs/heads/absent", cwd=self.remote, fail=True)
        self.git("switch", "feature")
        self.cmd("restore", OLD=self.base, NEW=new, fail=True)
        self.cmd("restore", OLD=old, NEW=new)
        self.assertEqual(self.rev(), old)
        self.assertEqual(self.git("status", "--porcelain"), "")

    def test_a12_reachable(self):
        self.git("switch", "-c", "feature")
        head = self.change("feature")
        self.cmd("push")
        self.git("switch", "trunk")
        self.git("merge", "--no-ff", "--no-edit", "feature")
        merged = self.rev()
        self.git("push", "upstream", "trunk")
        self.cmd("delete-remote", H=head)
        fresh = self.clone("fresh")
        self.git("rev-parse", "--verify", "upstream/feature", cwd=fresh, fail=True)
        for h in (head, merged):
            self.assertEqual(self.cmd("inclusion", H=h, cwd=fresh), "reachable")
        self.git("revert", "--no-edit", "-m", "1", merged)
        self.git("push", "upstream", "trunk")
        self.assertEqual(self.cmd("inclusion", H=head, cwd=fresh), "reachable")

    def test_a13_unreachable(self):
        self.git("switch", "-c", "feature")
        early = self.change("early")
        head = self.change("late")
        self.git("switch", "trunk")
        self.git("merge", "--no-ff", "--no-edit", early)
        self.git("push", "upstream", "trunk")
        self.assertEqual(self.cmd("inclusion", H=head), "unreachable")
        self.git("merge", "--squash", "feature")
        self.git("commit", "-m", "squashed")
        self.git("push", "upstream", "trunk")
        self.assertEqual(self.rev("HEAD^{tree}"), self.rev("feature^{tree}"))
        self.assertEqual(self.cmd("inclusion", H=head), "unreachable")
        self.git("switch", "feature")
        extra = self.change("extra")
        self.git("switch", "trunk")
        self.git("cherry-pick", extra)
        self.git("push", "upstream", "trunk")
        self.assertEqual(self.rev("HEAD^{tree}"), self.rev("feature^{tree}"))
        self.assertEqual(self.cmd("inclusion", H=extra), "unreachable")

    def test_a14_unknown(self):
        self.git("remote", "set-url", "upstream", self.root / "missing")
        self.assertEqual(self.rev("upstream/trunk"), self.base)
        self.assertEqual(self.cmd("inclusion", H=self.base), "unknown")
        self.git("remote", "set-url", "upstream", self.remote)
        self.change("next")
        self.git("push", "upstream", "trunk")
        shallow = self.clone("shallow", "--depth=1")
        self.git("fetch", "--no-tags", "upstream", self.base, cwd=shallow)
        self.assertEqual(self.rev(self.base, shallow), self.base)
        self.assertEqual(self.cmd("inclusion", H=self.base, cwd=shallow), "unknown")
        self.cmd("deepen", cwd=shallow)
        self.assertEqual(self.cmd("inclusion", H=self.base, cwd=shallow), "reachable")
        other = self.change("other")
        self.git("push", "upstream", "HEAD:refs/pull/7/head")
        self.assertEqual(self.cmd("inclusion", H=other, cwd=shallow), "unknown")
        self.cmd("fetch-head", PR=7, cwd=shallow)
        self.assertEqual(self.cmd("inclusion", H=other, cwd=shallow), "unreachable")

    def test_a15_sync(self):
        other = self.clone("publisher")
        tip = self.change("remote", cwd=other)
        self.git("push", "upstream", "trunk", cwd=other)
        self.assertEqual(self.cmd("target"), tip)
        self.git("config", "pull.rebase", "true")
        self.git("config", "merge.ff", "false")
        self.git("config", "merge.autoStash", "true")

        def blocked(target):
            before = self.snapshot(self.repo)
            self.cmd("sync", T=target, fail=True)
            self.assertEqual(before, self.snapshot(self.repo))
            self.assertEqual(self.git("stash", "list"), "")

        file = self.repo / "fixed"
        file.write_text("dirty")
        blocked(tip)
        file.write_text("fixed\n")
        self.git("merge", "--no-commit", "--no-ff", "-s", "ours", tip)
        self.assertEqual(self.git("status", "--porcelain"), "")
        blocked(tip)
        self.assertEqual(self.rev("MERGE_HEAD"), tip)
        self.git("merge", "--abort")
        self.cmd("sync", T=tip)
        self.assertEqual(self.rev(), tip)
        self.assertEqual((self.repo / "remote").read_text(), "remote\n")
        self.change("local")
        blocked(tip)
        advanced = self.change("another", cwd=other)
        self.git("push", "upstream", "trunk", cwd=other)
        self.assertEqual(self.cmd("target"), advanced)
        blocked(advanced)

    def test_a16_delete_remote(self):
        self.cmd("isolate")
        self.cmd("push", cwd=self.wt)
        head = self.source()
        advanced = self.change("later", cwd=self.wt)
        self.cmd("push", cwd=self.wt)
        self.cmd("delete-remote", H=head, fail=True)
        self.assertEqual(self.source(), advanced)
        self.cmd("delete-remote", H=advanced)
        self.cmd("source-tip", fail=True)

    def test_a17_remove_worktree(self):
        self.cmd("isolate")
        self.git("config", "status.showUntrackedFiles", "no")
        loose = self.wt / "loose"
        loose.write_text("private")
        for command in ("remove-worktree", "remove-disposable"):
            self.cmd(command, H=self.base, fail=True)
            self.assertEqual(loose.read_text(), "private")
        loose.unlink()
        cache = self.wt / "cache"
        cache.write_text("generated")
        self.assertIn("cache", self.example("remove-worktree", H=self.base, fail=True).stderr)
        self.assertEqual(cache.read_text(), "generated")
        self.cmd("remove-disposable", H=self.base)
        self.assertFalse(self.wt.exists())
        self.cmd("isolate", BRANCH="clean")
        self.cmd("remove-worktree", H=self.base, BRANCH="clean")
        self.assertFalse(self.wt.exists())
        self.cmd("isolate", BRANCH="active")
        tip = self.change("later", cwd=self.wt)
        for command in ("remove-worktree", "remove-disposable"):
            self.cmd(command, H=self.base, BRANCH="active", fail=True)
            self.assertEqual(self.rev(cwd=self.wt), tip)

    def test_a18_delete_local(self):
        self.git("switch", "-c", "feature")
        head = self.change("work")
        self.git("switch", "trunk")
        self.cmd("delete-local", H=head, fail=True)
        self.git("merge", "--no-ff", "--no-edit", "feature")
        target = self.rev()
        self.git("switch", "-c", "unrelated", self.base)
        self.change("unrelated")
        self.cmd("delete-local", H=head, T=target)
        self.git("show-ref", "--verify", "refs/heads/feature", fail=True)
        self.git("branch", "feature", target)
        self.cmd("delete-local", H=head, T=target, fail=True)
        self.assertEqual(self.rev("feature"), target)

    def test_a19_independent_cleanup(self):
        self.cmd("isolate")
        self.cmd("push", cwd=self.wt)
        head = self.source()
        local = self.change("unpublished", cwd=self.wt)
        self.cmd("remove-worktree", H=head, fail=True)
        self.cmd("delete-local", H=head, fail=True)
        self.cmd("delete-remote", H=head)
        self.cmd("source-tip", fail=True)
        self.assertEqual(self.rev("feature"), local)
        self.assertEqual(self.rev(cwd=self.wt), local)
        self.assertEqual((self.wt / "unpublished").read_text(), "unpublished\n")

    def test_a20_resume(self):
        self.git("switch", "-c", "feature")
        tip = self.change("feature")
        self.cmd("push")
        self.git("push", "upstream", "HEAD:refs/pull/7/head")
        fresh = self.clone("fresh", "--single-branch")
        args = dict(cwd=fresh, VERIFIED=self.source())
        self.cmd("resume", **args, fail=True)
        self.cmd("fetch-head", cwd=fresh, PR=7)
        before = self.snapshot(fresh)
        self.cmd("resume", **args, TARGET="feature", fail=True)
        self.assertEqual(self.snapshot(fresh), before)
        self.cmd("resume", **args)
        self.assertEqual(self.rev(cwd=self.wt), tip)
        self.assertEqual(self.git("branch", "--show-current", cwd=self.wt), "feature")
        self.git("rev-parse", "--verify", "@{u}", cwd=self.wt, fail=True)
        self.cmd("resume", **args, WT=self.root / "duplicate", fail=True)
        self.assertEqual(self.rev(cwd=fresh), self.base)
        self.assertEqual(self.git("status", "--porcelain", cwd=fresh), "")

    def test_a21_catch_up(self):
        self.git("switch", "-c", "feature")
        self.git("config", "pull.rebase", "true")
        first = self.change("first")
        self.cmd("push")
        peer = self.clone("peer", "-b", "feature")
        tip = self.change("peer", cwd=peer)
        self.cmd("push", cwd=peer)
        self.git("fetch", "upstream", "feature")

        def reject(verified, branch="feature"):
            before = self.snapshot(self.repo)
            head = self.rev()
            self.cmd("catch-up", VERIFIED=verified, BRANCH=branch, fail=True)
            self.assertEqual(self.rev(), head)
            self.assertEqual(self.snapshot(self.repo), before)
            self.assertEqual(self.git("stash", "list"), "")

        self.git("switch", "--detach")
        reject(tip, branch="")
        self.assertEqual(self.git("branch", "--show-current"), "")
        self.git("switch", "feature")
        loose = self.repo / "loose"
        loose.touch()
        reject(tip)
        loose.unlink()
        self.git("merge", "--no-ff", "--no-commit", tip)
        self.assertEqual(self.git("status", "--porcelain"), "A  peer")
        self.git("restore", "--source=HEAD", "--staged", "--worktree", "peer")
        self.assertEqual(self.git("status", "--porcelain"), "")
        reject(tip)
        self.assertEqual(self.rev("MERGE_HEAD"), tip)
        self.git("merge", "--abort")
        self.cmd("catch-up", VERIFIED=self.source())
        self.assertEqual(self.rev(), tip)
        reject(first)
        paths = self.root / "paths"
        paths.write_bytes(b"fix\0")
        (self.repo / "fix").touch()
        self.cmd("commit", PATHS_FILE=paths)
        self.assertEqual(self.rev("HEAD^"), tip)
        self.cmd("push")
        self.assertEqual(self.source(), self.rev())
        self.change("local")
        other = self.change("other", cwd=peer)
        self.git("fetch", peer, "feature")
        reject(other)
        self.git("replace", "--graft", other, "HEAD")
        self.git("merge-base", "--is-ancestor", "HEAD", other)
        self.git("--no-replace-objects", "merge-base", "--is-ancestor", "HEAD", other, fail=True)
        reject(other)

    def test_catch_up_uses_real_tree(self):
        self.git("switch", "-c", "feature")
        self.change("first")
        self.cmd("push")
        peer = self.clone("peer", "-b", "feature")
        tip = self.change("peer", cwd=peer)
        self.cmd("push", cwd=peer)
        self.git("fetch", "upstream", "feature")
        self.git("replace", tip, self.base)
        self.git("merge-base", "--is-ancestor", "HEAD", tip, fail=True)
        self.cmd("catch-up", VERIFIED=self.source())
        self.assertEqual(self.rev(), tip)
        self.assertEqual(self.git("write-tree"), self.rev("HEAD^{tree}", peer))
        self.assertEqual(self.git("--no-replace-objects", "status", "--porcelain"), "")

    def test_a22_conclude(self):
        self.change("fixed", "target")
        target = self.change("both", "target")
        self.git("switch", "-c", "feature", self.base)
        self.change("fixed", "feature")
        head = self.change("both", "feature")
        self.cmd("push")
        paths = self.root / "paths"
        paths.write_bytes(b"fixed\0")
        self.cmd("conclude", PATHS_FILE=paths, T=target, fail=True)
        self.cmd("integrate", T=target, fail=True)
        (self.repo / "fixed").write_text("combined\n")
        before = self.snapshot(self.repo)
        self.cmd("conclude", PATHS_FILE=paths, T=head, fail=True)
        self.assertEqual(self.snapshot(self.repo), before)
        self.cmd("conclude", PATHS_FILE=paths, T=target, fail=True)
        self.assertEqual(self.rev(), head)
        self.assertEqual(self.git("diff", "--name-only", "--diff-filter=U"), "both")
        (self.repo / "both").write_text("resolved\n")
        paths.write_bytes(b"both\0")
        self.cmd("conclude", PATHS_FILE=paths, T=target)
        self.assertEqual(self.git("show", "-s", "--format=%P"), f"{head} {target}")
        self.assertEqual(self.git("show", "HEAD:fixed"), "combined")
        self.assertEqual(self.git("show", "HEAD:both"), "resolved")
        self.cmd("push")
        merged = self.rev()
        self.assertEqual(self.source(), merged)
        self.git("switch", "trunk")
        self.git("merge", "--no-ff", "--no-edit", "feature")
        self.git("push", "upstream", "trunk")
        self.assertEqual(self.cmd("inclusion", H=merged), "reachable")

    def test_conclude_deletions_and_staged_resolution(self):
        self.change("remove")
        base = self.change("staged")
        self.git("rm", "fixed", "remove")
        target = self.change("staged", "target")
        self.git("switch", "-c", "feature", base)
        self.change("fixed", "edited")
        self.change("remove", "edited")
        head = self.change("staged", "feature")
        self.cmd("integrate", T=target, fail=True)
        (self.repo / "fixed").unlink()
        self.git("rm", "remove")
        (self.repo / "staged").write_text("resolved\n")
        self.git("add", "fixed", "staged")
        self.assertEqual(self.git("ls-files", "-u"), "")
        (self.repo / "unrelated").touch()
        paths = self.root / "paths"
        paths.touch()
        before = self.snapshot(self.repo)
        self.cmd("conclude", PATHS_FILE=paths, T=target, fail=True)
        self.assertEqual(self.snapshot(self.repo), before)
        self.assertEqual(self.rev(), head)
        self.assertEqual(self.rev("MERGE_HEAD"), target)
        self.git("restore", "--staged", "fixed")
        paths.write_bytes(b"fixed\0remove\0staged\0")
        self.cmd("conclude", PATHS_FILE=paths, T=target)
        self.assertEqual(self.git("show", "-s", "--format=%P"), f"{head} {target}")
        self.assertEqual(self.git("ls-tree", "--name-only", "HEAD"), ".gitignore\nstaged")
        self.assertEqual(self.git("show", "HEAD:staged"), "resolved")
        self.assertEqual(self.git("status", "--porcelain"), "?? unrelated")

    def test_conclude_validates_all_paths_before_staging(self):
        self.change("skip")
        self.change("assume")
        base = self.change("helper.py")
        target = self.change("fixed", "target")
        self.git("switch", "-c", "feature", base)
        head = self.change("fixed", "feature")
        self.cmd("integrate", T=target, fail=True)
        (self.repo / "fixed").write_text("resolved\n")
        (self.repo / "helper.py").write_text("staged\n")
        self.git("add", "helper.py")
        (self.repo / "helper.py").write_text("edited\n")
        self.git("update-index", "--skip-worktree", "skip")
        self.git("update-index", "--assume-unchanged", "assume")
        (self.repo / "assume").write_text("private\n")
        paths = self.root / "paths"

        def reject(path):
            paths.write_bytes(b"fixed\0" + path + b"\0")
            before = self.snapshot(self.repo)
            flags = self.git("ls-files", "-v")
            self.cmd("conclude", PATHS_FILE=paths, T=target, fail=True)
            self.assertEqual(self.snapshot(self.repo), before)
            self.assertEqual(self.git("ls-files", "-v"), flags)
            self.assertEqual(self.rev(), head)
            self.assertEqual(self.rev("MERGE_HEAD"), target)

        reject(b"skip")
        (self.repo / "skip").write_text("private\n")
        reject(b"skip")
        reject(b"assume")
        reject(b"hepler.py")
        reject(b"")
        reject(b".")
        paths.write_bytes(b"fixed\0helper.py\0")
        self.cmd("conclude", PATHS_FILE=paths, T=target)
        self.assertEqual(self.git("show", "HEAD:helper.py"), "edited")
        for path, flag in (("skip", "S"), ("assume", "h")):
            self.assertEqual(self.git("ls-files", "-v", "--", path), f"{flag} {path}")
            self.assertEqual(self.git("show", f"HEAD:{path}"), path)
            self.assertEqual((self.repo / path).read_text(), "private\n")

    def stage_conflict_deletion(self):
        base = self.change("helper")
        target = self.change("fixed", "target")
        self.git("switch", "-c", "feature", base)
        self.git("rm", "fixed")
        self.git("commit", "-m", "remove")
        self.cmd("integrate", T=target, fail=True)
        self.git("rm", "fixed")
        return target

    def test_conclude_exact_paths_and_staged_deletion(self):
        name = "-[1] space\nfile"
        (self.repo / name).write_text("base\n")
        target = self.stage_conflict_deletion()
        (self.repo / "helper").write_text("unstaged\n")
        (self.repo / name).write_text("edited\n")
        paths = self.root / "paths"
        paths.write_bytes(b"fixed\0" + os.fsencode(name) + b"\0")
        self.cmd("conclude", PATHS_FILE=paths, T=target)
        self.assertEqual(self.git("ls-tree", "HEAD", "fixed"), "")
        self.assertEqual(self.git("show", "HEAD:" + name), "edited")
        self.assertEqual(self.git("show", "HEAD:helper"), "helper")
        self.assertEqual((self.repo / "helper").read_text(), "unstaged\n")

    def test_conclude_only_staged_deletion(self):
        target = self.stage_conflict_deletion()
        (self.repo / "helper").write_text("unstaged\n")
        paths = self.root / "paths"
        paths.write_bytes(b"fixed\0")
        self.cmd("conclude", PATHS_FILE=paths, T=target)
        self.assertEqual(self.git("ls-tree", "HEAD", "fixed"), "")
        self.assertEqual(self.git("status", "--porcelain"), " M helper")


if __name__ == "__main__":
    unittest.main(verbosity=2)

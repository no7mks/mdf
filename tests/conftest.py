"""Pytest fixtures shared across the skills test-suite."""

from __future__ import annotations

import os
import sys
import time
from pathlib import Path

import pytest

from _support import REPO_ROOT, Skill, discover_skills, isolate_test_temp_root, prefer_direct_git

sys.path.insert(0, str(REPO_ROOT / "skills" / "mdf" / "scripts"))
from mdf_core.execution.run_logs import prune  # noqa: E402

# Make the venv interpreter that runs pytest the one the tests shell out to.
PYTHON = sys.executable

# 未接入 MDF 的临时目录上的 CLI 日志落到本仓库的 .test-reports/，不写用户目录。
os.environ.setdefault("MDF_LOG_DIR", str(REPO_ROOT / ".test-reports" / "mdf-logs"))

# 临时仓库与被测 CLI 的提交身份统一由环境提供，省去逐仓库 git config。
for _key in ("GIT_AUTHOR", "GIT_COMMITTER"):
    os.environ.setdefault(f"{_key}_NAME", "MDF Test")
    os.environ.setdefault(f"{_key}_EMAIL", "mdf@example.invalid")

# 临时仓库不触发后台 auto maintenance，避免它与文件快照断言竞态。
os.environ.update(GIT_CONFIG_COUNT="2", GIT_CONFIG_KEY_0="gc.auto", GIT_CONFIG_VALUE_0="0",
                  GIT_CONFIG_KEY_1="maintenance.auto", GIT_CONFIG_VALUE_1="false")


def skill_dir(name: str) -> Path:
    """Return a skill directory's absolute path for functional tests."""
    for skill in discover_skills():
        if skill.name == name:
            return skill.path
    raise LookupError(f"skill {name!r} not found under {REPO_ROOT}")


@pytest.fixture(scope="session")
def python_exe() -> str:
    return PYTHON


@pytest.fixture
def workdir(tmp_path: Path) -> Path:
    """A clean temp directory for a single test's artifacts."""
    return tmp_path


def pytest_generate_tests(metafunc):
    """Parametrize any test asking for a `skill` argument over all skills."""
    if "skill" in metafunc.fixturenames:
        skills = discover_skills()
        metafunc.parametrize("skill", skills, ids=[s.name for s in skills])


@pytest.hookimpl(tryfirst=True)
def pytest_configure(config: pytest.Config) -> None:
    """每次运行都写 JUnit XML（优先 MDF_REPORT_DIR），并清理 .test-reports/ 中 7 天前的内容。"""
    if hasattr(config, "workerinput"):
        return
    prefer_direct_git()
    isolate_test_temp_root()
    reports = REPO_ROOT / ".test-reports"
    prune(reports)
    prune(reports / "mdf-logs")
    if config.option.xmlpath:
        return
    root = os.environ.get("MDF_REPORT_DIR")
    if not root:
        stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
        root = str(REPO_ROOT / ".test-reports" / f"{stamp}-{os.getpid()}")
    config.option.xmlpath = str(Path(root) / "junit.xml")


def pytest_sessionfinish(session: pytest.Session, exitstatus: int) -> None:
    """skipped、xfailed 与 xpassed 都使本次运行失败。"""
    terminal = session.config.pluginmanager.get_plugin("terminalreporter")
    stats = terminal.stats if terminal else {}
    if (any(stats.get(key) for key in ("skipped", "xfailed", "xpassed"))
            and exitstatus == pytest.ExitCode.OK):
        session.exitstatus = pytest.ExitCode.TESTS_FAILED


@pytest.hookimpl(wrapper=True)
def pytest_xdist_auto_num_workers(config):
    """只调整 auto。保留 xdist 的 CPU 探测、显式覆盖和非实测平台的原上限。"""
    workers = yield
    if config.option.numprocesses != "auto" or os.environ.get("PYTEST_XDIST_AUTO_NUM_WORKERS"):
        return workers
    import resource
    import subprocess

    caps = [workers]

    def probe(query):
        try:
            caps.append(query())
        except (OSError, ValueError, subprocess.SubprocessError, ZeroDivisionError):
            caps.append(4)

    def cgroup(name):
        path = Path("/sys/fs/cgroup") / name
        return path.read_text().strip() if path.is_file() else "max"

    def quota():
        limit, *period = cgroup("cpu.max").split()
        if limit == "max":
            return workers
        interval, = period
        return int(limit) // int(interval)

    def rlimit(key, reserve):
        limit = resource.getrlimit(key)[0]
        return workers if limit == resource.RLIM_INFINITY else limit // reserve

    if sys.platform == "darwin":
        def sysctl(key):
            return int(subprocess.check_output(["/usr/sbin/sysctl", "-n", key], timeout=2))

        probe(lambda: workers if os.uname().machine == "arm64" else 4)
        probe(lambda: sysctl("hw.activecpu"))
        probe(lambda: sysctl("hw.memsize") // (2 * 1024**3))
    else:
        caps.append(4)
        if sys.platform == "linux":
            probe(quota)
            probe(lambda: workers if (limit := cgroup("memory.max")) == "max" else int(limit) // (2 * 1024**3))
    probe(lambda: rlimit(resource.RLIMIT_NOFILE, 32))
    probe(lambda: rlimit(resource.RLIMIT_NPROC, 16))
    return max(1, min(caps))


def pytest_configure_node(node):
    # xdist 会把 worker 本地的 dist 重置为 no。
    if node.config.option.dist == "worksteal":
        node.workerinput["mdf_worksteal"] = True


@pytest.hookimpl(trylast=True)
def pytest_collection_modifyitems(config, items):
    """将长 Review 链放在 worksteal 各初始队列前端，其余用例保持相对顺序。"""
    worker = getattr(config, "workerinput", {})
    if not worker.get("mdf_worksteal") or worker["workercount"] < 2:
        return
    chains = (
        "test_new_authorization_after_switch",
        "test_switched_repair_hub_round",
        "test_repair_next_chain_and_material_tail",
        "test_consecutive_merges_verify_e_and_drop_old_rechecks",
        "test_switch_bound_repair",
        "test_merge_design_snapshot_and_tail",
        "test_recheck_materials_and_merge_handoff",
        "test_superseded_preserves_inherited_item_and_rejects_missing_parent",
    )
    priority, rest = [], []
    for item in items:
        if getattr(item, "originalname", None) in chains:
            priority.append(item)
        else:
            rest.append(item)
    if not priority:
        return
    priority.sort(key=lambda item: chains.index(item.originalname))
    # xdist 依次将剩余项数整除以剩余 worker 数，余数留给后面的队列。
    count = min(worker["workercount"], len(items))
    start = 0
    for i in range(count):
        rest[start:start] = priority[i::count]
        start += (len(items) - start) // (count - i)
    items[:] = rest

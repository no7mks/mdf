"""自动并发的各个上限独立生效。"""
import resource
from types import SimpleNamespace
from unittest.mock import patch

import pytest
from conftest import pytest_collection_modifyitems, pytest_configure_node, pytest_xdist_auto_num_workers


def workers(mode='auto'):
    hook = pytest_xdist_auto_num_workers(SimpleNamespace(option=SimpleNamespace(numprocesses=mode)))
    next(hook)
    with pytest.raises(StopIteration) as stopped:
        hook.send(15)
    return stopped.value.value


def test_worker_limits_survive_probe_failure(monkeypatch):
    monkeypatch.delenv('PYTEST_XDIST_AUTO_NUM_WORKERS', raising=False)
    with patch('sys.platform', 'darwin'), patch('os.uname', return_value=SimpleNamespace(machine='arm64')), \
            patch('subprocess.check_output', side_effect=OSError()), \
            patch('resource.getrlimit', side_effect=lambda key: (32 if key == resource.RLIMIT_NOFILE else 4096, 4096)):
        assert workers() == 1
        assert workers(0) == workers(8) == 15
    with patch('sys.platform', 'linux'), patch('pathlib.Path.is_file', return_value=True), \
            patch('pathlib.Path.read_text', side_effect=[OSError(), '4294967296']), \
            patch('resource.getrlimit', return_value=(4096, 4096)):
        assert workers() == 2
    with patch('sys.platform', 'darwin'), patch('os.uname', side_effect=OSError()), \
            patch('subprocess.check_output', side_effect=[b'8', OSError()]), \
            patch('resource.getrlimit', side_effect=[OSError(), (16, 16)]):
        assert workers() == 1


def test_worksteal_spreads_review_chains():
    ordinary = [SimpleNamespace(originalname=f"case_{i}") for i in range(7)]
    repair = SimpleNamespace(originalname="test_repair_next_chain_and_material_tail")
    switch = SimpleNamespace(originalname="test_switched_repair_hub_round")
    first, second = [SimpleNamespace(originalname="test_new_authorization_after_switch", nested=value) for value in (False, True)]
    items = ordinary + [repair, switch, first, second]
    node = SimpleNamespace(config=SimpleNamespace(option=SimpleNamespace(dist="worksteal")), workerinput={"workercount": 3})
    pytest_configure_node(node)
    pytest_collection_modifyitems(node, items)
    # 11 项分到 3、4、4 个位置，普通项保序，参数化实例各自独立。
    assert items == [first, repair, ordinary[0], second, *ordinary[1:4], switch, *ordinary[4:]]
    single = [repair]
    pytest_collection_modifyitems(node, single)
    assert single == [repair]
    for worker in ({}, {"workercount": 3}, {"workercount": 1, "mdf_worksteal": True}):
        original = ordinary + [repair]
        pytest_collection_modifyitems(SimpleNamespace(workerinput=worker), original)
        assert original == ordinary + [repair]

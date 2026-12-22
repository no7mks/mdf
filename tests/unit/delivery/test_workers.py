"""自动并发的各个上限独立生效。"""
import resource
from types import SimpleNamespace
from unittest.mock import patch

import pytest
from conftest import pytest_xdist_auto_num_workers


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

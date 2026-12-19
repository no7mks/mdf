"""PRP 免审证明只认原始 blob 的 ready→implemented 字节替换。"""
import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.materials import prove_prp_bytes

LEFT = 'a' * 40
HEAD = 'b' * 40
PATH = 'docs/proposals/prp-0001-service-health.md'
READY = b'---\nid: prp-0001\nstatus: ready\ntitle: health\n---\n\n# Title\n'
DONE = b'---\nid: prp-0001\nstatus: implemented\ntitle: health\n---\n\n# Title\n'


def prove(before, after):
    prove_prp_bytes(before, after, LEFT, HEAD, HEAD, PATH)


def test_ready_to_implemented_accepts_exact_status_bytes():
    prove(READY, DONE)


@pytest.mark.parametrize('before,after', [
    (READY.replace(b'\n', b'\r\n'), DONE.replace(b'\n', b'\r\n')),
    (READY, DONE.replace(b'\n', b'\r\n')),
    (READY.replace(b'status: ready', b'status: ready\nstatus: ready'), DONE),
    (READY.replace(b'status: ready', b'  status: ready'), DONE),
    (READY.replace(b'status: ready', b'meta:\n  status: ready'), DONE),
    (READY.replace(b'status: ready', b'status: "ready"'), DONE),
    (READY.replace(b'status: ready', b'status: ready '), DONE),
    (READY.replace(b'status: ready', b'status: ready # keep'), DONE),
    (READY, DONE.replace(b'# Title\n', b'# Title\nextra\n')),
    (READY, DONE[:-1]),
])
def test_noncanonical_prp_transition_is_rejected(before, after):
    with pytest.raises(MDFError) as caught:
        prove(before, after)
    assert caught.value.code == 'invalid_review_report'
    assert caught.value.details['path'] == PATH
    assert caught.value.details['reason']

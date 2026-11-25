import hashlib
import json
from pathlib import Path

import pytest

from acp_assistant.analysis import Evidence


def test_rejected_prose_can_be_revised_before_finish(tmp_path):
    ref = "f_" + "a" * 24
    row = {"id": ref, "kind": "comparison", "value": "known", "label": "coverage"}
    path = tmp_path / "facts.jsonl"
    path.write_bytes((json.dumps(row) + "\n").encode())
    # Rules are supplied by the Go worker; use a small policy to exercise both diagnostics.
    rules = {"uncited_quantity": "三个", "private_text": ["/"]}
    evidence = Evidence(path, hashlib.sha256(path.read_bytes()).hexdigest(), {}, rules)
    evidence.page("comparison")
    finding = {"text": "三个口径", "next_check": "核对镜像/资源", "citations": [ref]}
    with pytest.raises(ValueError) as rejected:
        evidence.submit([finding], [])
    assert "findings[0].text: remove uncited quantity" in str(rejected.value)
    assert "findings[0].next_check: remove private text" in str(rejected.value)
    assert evidence.draft is None
    finding.update(text="按口径比较 {{" + ref + "}}", next_check="核对镜像和资源")
    assert evidence.submit([finding], []) == {"submitted": True}


def test_long_trace_and_scoped_citations(tmp_path):
    fixture = json.loads(
        (Path(__file__).parents[2] / "testdata/v05/holdout.json").read_text("utf-8")
    )
    records = [
        {
            "id": f"f_{i:024x}",
            "attempt_id": "selected",
            "kind": "node",
            "label": "tool_call",
            "value": f"step {i}",
        }
        for i in range(fixture["trace_nodes"])
    ]
    path = tmp_path / "facts.jsonl"
    path.write_bytes(b"".join((json.dumps(r) + "\n").encode() for r in records))
    rubric = json.loads(
        (Path(__file__).parents[1] / "acp_assistant/harbor-rubric.json").read_text(
            "utf-8"
        )
    )
    evidence = Evidence(path, hashlib.sha256(path.read_bytes()).hexdigest(), rubric)
    assert not evidence.page("evidence", attempt_id="unselected")["facts"]
    final_ref = records[-1]["id"]
    finding = {
        "status": "insufficient",
        "text": "需补充终态回执",
        "next_check": "查看资源记录",
        "citations": [final_ref],
    }
    with pytest.raises(ValueError, match="cite_only"):
        evidence.submit([finding], [])
    cursor, visited = 0, []
    while cursor is not None:
        page = evidence.page(
            "evidence", cursor=cursor, attempt_id="selected", kind="node"
        )
        visited.extend(row["id"] for row in page["facts"])
        cursor = page["next_cursor"]
    assert visited == [r["id"] for r in records]
    case = {
        "attempt_id": "foreign",
        "citations": [final_ref],
        "summary": "证据不足",
        "checks": {},
    }
    with pytest.raises(ValueError, match="scope_mismatch"):
        evidence.submit([finding], [case])
    assert evidence.submit([finding], []) == {"submitted": True}
    with pytest.raises(ValueError, match="already_submitted"):
        evidence.submit([finding], [])
    with pytest.raises(ValueError, match="digest_mismatch"):
        Evidence(path, "0" * 64, rubric)

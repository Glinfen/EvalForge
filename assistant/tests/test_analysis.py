import hashlib
from scripted_chat import scripted_chat
import json


def test_real_sdk_queries_and_submits(tmp_path, monkeypatch):
    monkeypatch.setenv("OH_PERSISTENCE_DIR", str(tmp_path / "sdk-state"))
    monkeypatch.setenv("LITELLM_LOCAL_MODEL_COST_MAP", "True")
    monkeypatch.setenv("OTEL_SDK_DISABLED", "true")
    from acp_assistant.runtime import run

    path = tmp_path / "facts.jsonl"
    ids = ["f_" + c * 24 for c in "abc"]
    rows = [
        {
            "id": ids[0],
            "kind": "comparison",
            "label": "grading_coverage",
            "value": "28/30",
        },
        {
            "id": ids[1],
            "kind": "case",
            "label": "example",
            "value": "missing",
            "attempt_id": "sample-attempt",
        },
        {
            "id": ids[2],
            "kind": "error",
            "label": "setup",
            "value": "create outcome unknown",
            "attempt_id": "sample-attempt",
        },
    ]
    path.write_bytes(b"".join((json.dumps(r) + "\n").encode() for r in rows))
    calls = []
    replies = [
        ("compare_profiles", {"query": "grading_coverage", "cursor": 0}),
        ("list_cases", {"query": "", "cursor": 0}),
        (
            "read_evidence",
            {
                "attempt_id": "sample-attempt",
                "query": "",
                "evidence_type": "error",
                "cursor": 0,
            },
        ),
        (
            "submit_report",
            {
                "findings": [
                    {
                        "status": "observed",
                        "text": "环境创建结果未知",
                        "next_check": "核对资源停止记录",
                        "citations": [ids[2]],
                    }
                ],
                "case_analyses": [],
            },
        ),
        ("finish", {"message": "done"}),
    ]

    workspace = tmp_path / "work"
    workspace.mkdir()
    with scripted_chat(replies, calls) as endpoint:
        report = run(
            {
                "model": "fixture",
                "effort": "none",
                "bundle_sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
                "question": "",
                "request_limit": 10,
            },
            path,
            endpoint,
            "synthetic",
            workspace,
        )
    assert len(calls) == 5
    for route, auth, body in calls:
        assert route == "/v1/chat/completions" and auth == "Bearer synthetic"
        assert body["model"] == "fixture" and body["reasoning_effort"] == "none"
        assert {t["function"]["name"] for t in body["tools"]} == {
            name for name, _ in replies
        }
    assert [s["tool"] for s in report["steps"]] == [name for name, _ in replies[:-1]]
    assert report["findings"][0]["citations"] == [ids[2]]

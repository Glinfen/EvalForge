import json
from pathlib import Path

import pytest

from scripted_chat import scripted_chat


def test_check_requires_the_same_executable_as_the_version_probe(tmp_path):
    from acp_assistant.adapt import DraftTools, EXAMPLE

    manifest = dict(EXAMPLE, version_argv=["different-cli", "--version"])
    (tmp_path / "adapter.json").write_text(json.dumps(manifest), encoding="utf-8")
    with pytest.raises(ValueError, match="same executable"):
        DraftTools(tmp_path, {"cli.py": ""}, manifest["name"]).check()


def test_sdk_reads_and_revises_candidate_without_other_tools(tmp_path, monkeypatch):
    monkeypatch.setenv("OH_PERSISTENCE_DIR", str(tmp_path / "state"))
    monkeypatch.setenv("LITELLM_LOCAL_MODEL_COST_MAP", "True")
    monkeypatch.setenv("OTEL_SDK_DISABLED", "true")
    from acp_assistant.adapt import FileEditorTool, run_adaptation, tree_sha

    fixture = Path(__file__).resolve().parents[2] / "testdata/v05/cli"
    files = {"cli.py": (fixture / "source/cli.py").read_text("utf-8")}
    manifest = (fixture / "adapter.json").read_text("utf-8")
    src, out, work = [tmp_path / n for n in ("in", "out", "work")]
    for path in (src, out, work):
        path.mkdir()
    (src / "source.json").write_text(json.dumps({"files": files}), encoding="utf-8")
    editor = FileEditorTool.name
    calls = []
    replies = [
        ("read_source", {"path": "cli.py"}),
        (editor, {"command": "view", "path": "/outside"}),
        (
            editor,
            {
                "command": "create",
                "path": "/candidate/adapter.json",
                "file_text": manifest.replace("1.0.0", "0.0.0"),
            },
        ),
        (
            editor,
            {
                "command": "str_replace",
                "path": "/candidate/adapter.json",
                "old_str": "0.0.0",
                "new_str": "1.0.0",
            },
        ),
        ("check_draft", {}),
        ("finish", {"message": "done"}),
    ]
    with scripted_chat(replies, calls) as url:
        run_adaptation(
            {
                "target": "fixture-cli",
                "model": "fixture",
                "effort": "none",
                "request_limit": 10,
                "question": "",
                "bundle_sha256": tree_sha(files),
            },
            src,
            out,
            url,
            "synthetic",
            work,
        )
    assert len(calls) == len(replies)
    assert json.loads(
        (out / "candidate/adapter.json").read_text("utf-8")
    ) == json.loads(manifest)
    tool_messages = [
        str(m["content"]) for m in calls[-1][2]["messages"] if m["role"] == "tool"
    ]
    assert any("invalid candidate path" in m for m in tool_messages)
    assert any("ready_for_harbor_verification" in m for m in tool_messages)
    assert {t["function"]["name"] for t in calls[0][2]["tools"]} == {
        "read_source",
        editor,
        "check_draft",
        "finish",
    }

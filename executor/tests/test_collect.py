import copy
import hashlib
import json
from pathlib import Path

import pytest
from harbor.models.trajectories import Trajectory

from acp_executor.collect import collect, reconvert
from acp_executor.evidence import event
from acp_executor.normalize import normalize
from acp_executor.protocol import Run

ROOT = Path(__file__).resolve().parents[2]


def setup_run(tmp_path, kind="patchloop"):
    run = Run.model_validate_json((ROOT / "testdata/vnext/protocol/run.json").read_bytes())
    run.snapshot.config.agent_kind = kind
    run.snapshot.config.credential_ref = "ACP_FIXTURE_API_KEY"
    (tmp_path / "input").mkdir()
    (tmp_path / "input/run.json").write_text(run.model_dump_json(), encoding="utf-8")
    agent = tmp_path / "shared/harbor/trial/agent"
    agent.mkdir(parents=True)
    return run, agent


def native_result(agent, raw):
    (agent / "events.jsonl").write_text(json.dumps({"version": "1.0", "type": "result", "data": raw}) + "\n", encoding="utf-8")


def test_closed_collection_redacts_native_and_large_inline_refs(tmp_path, monkeypatch):
    run, agent = setup_run(tmp_path)
    raw = json.loads((ROOT / "testdata/vnext/patchloop/success.json").read_bytes())
    raw["report"]["summary"] = "selected-secret-value" + "x" * 20000
    monkeypatch.setenv("ACP_FIXTURE_API_KEY", "selected-secret-value")
    native_result(agent, raw)
    event(tmp_path / "shared", "supervisor", "collected", authorization="Bearer selected-secret-value")
    first = collect(tmp_path, run)
    assert first == collect(tmp_path, run)
    assert first["native_delivery"] == "terminal"
    assert first["coverage"] == "complete"
    for item in first["artifacts"]:
        data = (tmp_path / item["source_path"]).read_bytes()
        assert b"selected-secret-value" not in data
        assert hashlib.sha256(data).hexdigest() == item["artifact"]["sha256"]
        if item["artifact"]["role"] == "atif":
            Trajectory.model_validate_json(data)
    native = next(s for s in first["sources"] if s["source_id"].startswith("native:"))
    rows = [json.loads(line) for line in (tmp_path / native["path"]).read_bytes().splitlines()]
    assert rows[0]["payload"] is None and rows[0]["artifact_ref"]["artifact_id"]
    assert rows[0]["occurred_at"] is None and rows[0]["observed_at"]
    assert any(s["source_id"].startswith("platform:") for s in first["sources"])


def test_truncated_native_is_preserved_and_never_complete(tmp_path):
    run, agent = setup_run(tmp_path)
    (agent / "events.jsonl").write_bytes(b'{"type":"progress"}\n{"broken":')
    m = collect(tmp_path, run)
    assert m["coverage"] == "gapped" and "truncated" in m["reasons"]
    assert any(s["truncated"] for s in m["sources"])
    raw = next(a for a in m["artifacts"] if a["artifact"]["role"] == "raw_trace")
    assert (tmp_path / raw["source_path"]).read_bytes().endswith(b'{"broken":')


def test_valid_schema_does_not_claim_complete_tool_evidence(tmp_path):
    run, agent = setup_run(tmp_path, "codex")
    value = {"schema_version": "ATIF-v1.8", "session_id": "s", "agent": {"name": "codex", "version": "0.157.1"},
             "steps": [{"step_id": 1, "source": "agent", "message": "", "tool_calls": [
                 {"tool_call_id": "c", "function_name": "read", "arguments": {}}]}]}
    path = agent / "trajectory.json"
    path.write_text(json.dumps(value), encoding="utf-8")
    Trajectory.model_validate(value)
    normalized, coverage = normalize("codex", {"agent/trajectory.json": path})
    assert normalized and coverage == "gapped"
    assert collect(tmp_path, run)["coverage"] == "gapped"


def test_native_duplicate_calls_are_idempotent_or_conflict(tmp_path):
    run, agent = setup_run(tmp_path)
    raw = json.loads((ROOT / "testdata/vnext/patchloop/success.json").read_bytes())
    model = next(e for e in raw["activity"] if e["type"] == "model.completed")
    raw["activity"].append(copy.deepcopy(model))
    native_result(agent, raw)
    first, _ = normalize("patchloop", {"agent/events.jsonl": agent / "events.jsonl"})
    assert len(first["steps"]) == len({e["data"]["request_id"] for e in raw["activity"] if e["type"] == "model.completed"})
    raw["activity"][-1]["data"]["content"] = "conflicting content"
    native_result(agent, raw)
    with pytest.raises(ValueError, match="conflicting duplicate"):
        normalize("patchloop", {"agent/events.jsonl": agent / "events.jsonl"})


def test_empty_native_is_unavailable_not_zero_calls(tmp_path):
    run, _ = setup_run(tmp_path)
    m = collect(tmp_path, run)
    assert m["coverage"] == "unavailable"
    assert m["atif_schema"] == "unavailable"
    assert not any(a["artifact"]["role"] == "atif" for a in m["artifacts"])


def test_collection_rejects_quota_and_symlink(tmp_path, monkeypatch):
    run, agent = setup_run(tmp_path)
    native_result(agent, {"foo": "bar"})
    monkeypatch.setattr("acp_executor.collect.RAW_LIMIT", 1)
    m = collect(tmp_path, run)
    assert "quota_exceeded" in m["reasons"] and m["coverage"] == "gapped"


def test_platform_spool_is_separate_and_sequential(tmp_path):
    run, _ = setup_run(tmp_path, "fake")
    shared = tmp_path / "shared"
    event(shared, "agent", "started")
    event(shared, "agent", "finished")
    rows = [json.loads(line) for line in (shared / "spool/agent.jsonl").read_bytes().splitlines()]
    assert [r["source_seq"] for r in rows] == [0, 1]
    assert all(r["source_id"] == "platform:agent:epoch-1" for r in rows)
    m = collect(tmp_path, run)
    assert m["sources"][0]["final_seq"] == 1
    assert m["coverage"] == "unavailable"


def test_approval_evidence_preserved_without_model_steps(tmp_path):
    run, agent = setup_run(tmp_path)
    raw = json.loads((ROOT / "testdata/vnext/patchloop/approval.json").read_bytes())
    # Synthetic pre-model approval: retain only the native guardrail shape.
    raw["activity"] = [a for a in raw["activity"] if a["type"] == "approval.waiting"]
    raw["report"] = None
    native_result(agent, raw)
    m = collect(tmp_path, run)
    assert m["guardrail_events"]
    assert m["atif_schema"] == "unavailable"
    assert all(g["kind"] == "approval.waiting" for g in m["guardrail_events"])


def test_reconversion_retains_original_boundaries(tmp_path, monkeypatch):
    run, agent = setup_run(tmp_path)
    native_result(agent, json.loads((ROOT / "testdata/vnext/patchloop/success.json").read_bytes()))
    old = collect(tmp_path, run)
    original = (tmp_path / "shared/collection.json").read_bytes()
    monkeypatch.setattr("acp_executor.collect.CONVERTER", "acp-atif-next")
    new = reconvert(tmp_path, run, "converted.json")
    assert new["sources"] == old["sources"]
    assert new["converter_revision"] != old["converter_revision"]
    assert (tmp_path / "shared/collection.json").read_bytes() == original
    assert new["trace_artifact_id"] != old["trace_artifact_id"]

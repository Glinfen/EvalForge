import copy
import hashlib
import json
from pathlib import Path

import pytest
from harbor.models.trajectories import Trajectory

from acp_executor.collect import collect, reconvert
from acp_executor.agent_contracts import codex_trajectory, jsonl
from acp_executor.evidence import event
from acp_executor.normalize import normalize
from acp_executor.protocol import Run
from acp_executor.rules import evaluate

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


@pytest.mark.parametrize("kind,name,data", [
    ("patchloop", "events.jsonl", b'[]\n'),
    ("patchloop", "events.jsonl", b'{"type":"result","data":null}\n'),
    ("patchloop", "events.jsonl", b'{"type":"result","data":{"activity":[null]}}\n'),
    ("codex", "rollout.jsonl", b'{"type":"event_msg","payload":null}\n'),
    ("codex", "rollout.jsonl", b'{"type":"token_usage_record","payload":null}\n'),
    ("codex", "rollout.jsonl", b'{"type":"session_meta","payload":[]}\n'),
])
def test_malformed_native_shape_keeps_verifier_and_closed_collection(tmp_path, kind, name, data):
    run, agent = setup_run(tmp_path, kind)
    (agent / name).write_bytes(data)
    verifier = {"schema": "acp.verifier/1", "verifier_revision": run.snapshot.case.verifier_revision,
        "contract": "binary_reward_v1", "state": "succeeded", "passed": True,
        "rewards": {"reward": 1}, "measurements": {}, "error_category": None}
    (tmp_path / "shared/verifier-record.json").write_text(json.dumps(verifier), encoding="utf-8")
    manifest = collect(tmp_path, run)
    assert manifest["coverage"] == "gapped"
    assert "conversion_failed" in manifest["reasons"]
    artifact = next(a for a in manifest["artifacts"] if a["artifact"]["role"] == "verifier_record")
    assert json.loads((tmp_path / artifact["source_path"]).read_bytes()) == verifier
    assert (agent / name).read_bytes() == data
    assert collect(tmp_path, run) == manifest


def collected_scores(root, manifest):
    artifact = next(a for a in manifest["artifacts"] if a["artifact"]["role"] == "atif")
    trajectory = json.loads((root / artifact["source_path"]).read_bytes())
    scores = evaluate(trajectory, coverage=manifest["coverage"], facts={})
    return trajectory, {s["metric_key"]: s for s in scores}


@pytest.mark.parametrize("fault", ["closed", "inflight", "wrong-session", "missing-boundary", "retry", "unpriced", "pending-tool", "truncated"])
def test_patchloop_timeout_uses_stopped_physical_attempts(tmp_path, fault):
    run, agent = setup_run(tmp_path)
    physical = {"input_tokens": 10, "output_tokens": 2, "cache_hit_tokens": 4, "cache_hit_tokens_source": "reported",
                "input_tokens_reported": True, "output_tokens_reported": True, "cost_status": "estimated", "cost_usd": 0.02}
    if fault != "unpriced":
        physical["pricing_version"] = "fixture-price-1"
    activity, attempts, stream = [], [], []
    def start(request, attempt, closed):
        ids = {"request_id": request, "attempt_id": attempt}
        activity.extend([{"type": "provider.request.started", "data": {"request_id": request}},
                         {"type": "provider.attempt.started", "data": ids}])
        stream.extend([{"type": "request_started", "request_id": request}, {"type": "attempt_started", **ids}])
        attempts.append({**ids, "status": "succeeded" if closed else "running",
                         "usage_status": "reported" if closed else "unknown", "usage": physical if closed else None})
        if closed:
            stream.append({"type": "response_completed", **ids})
            tools = [{"id":"t1","name":"read_file","arguments":{}}] if fault == "pending-tool" else []
            activity.append({"type": "model.completed", "data": {"request_id": request, "content": "fixed", "tool_calls": tools, "usage": physical}})
    start("r1", "a1", True)
    if fault in {"inflight", "retry"}:
        start("r2" if fault == "inflight" else "r1", "a2", False)
    (agent / "events.jsonl").write_bytes(b"".join(json.dumps(e).encode() + b"\n" for e in stream)
                                         + (b'{"partial":' if fault == "truncated" else b""))
    (agent / "interrupted-session.json").write_text(json.dumps({"schema":"acp.patchloop-interruption/1",
        "session_id":"s", "task_id":"task", "activity":activity, "attempts":attempts}), encoding="utf-8")
    if fault != "missing-boundary":
        (agent / "acp-result.json").write_text(json.dumps({"session_id":"wrong" if fault=="wrong-session" else "s",
            "category":"timeout", "timed_out":True, "overflow":False}), encoding="utf-8")
    manifest = collect(tmp_path, run)
    if fault in {"wrong-session","missing-boundary"}:
        assert manifest["coverage"] == "gapped" and not any(a["artifact"]["role"] == "atif" for a in manifest["artifacts"])
        return
    traj, scores = collected_scores(tmp_path, manifest)
    assert traj["extra"]["termination"] == "timeout" and len(traj["steps"]) == (2 if fault == "inflight" else 1)
    if fault == "inflight":
        assert traj["steps"][-1]["extra"]["response_observed"] is False and "metrics" not in traj["steps"][-1]
    assert manifest["coverage"] == ("complete" if fault in {"closed","unpriced"} else "gapped")
    assert scores["cost.coverage_state"]["value"] == ("complete" if fault in {"closed","pending-tool"} else "unknown")
    if fault != "unpriced":
        assert scores["cost.known_usd"]["value"] == "0.02"
    assert scores["usage.input_tokens"]["value"] == (10 if fault in {"closed","unpriced","pending-tool"} else None)


def test_patchloop_context_compression_and_approval_replay_are_counted_once(tmp_path):
    run, agent = setup_run(tmp_path)
    raw = json.loads((ROOT / "testdata/vnext/patchloop/success.json").read_bytes())
    raw["activity"].extend([{"type":"tool.replayed","data":{"call_id":"already-observed","tool_name":"read_file"}},
                            {"type":"provider.request.started","data":{"request_id":"compression","purpose":"epoch_compression"}}])
    usage = {"input_tokens_reported":True,"output_tokens_reported":True,"input_tokens":11,"output_tokens":2,
             "cache_hit_tokens":3,"cache_hit_tokens_source":"reported","cost_status":"estimated","cost_usd":0.01,"pricing_version":"fixture"}
    raw["report"]["input_tokens"] += 11
    raw["report"]["output_tokens"] += 2
    ids = {"request_id":"compression","attempt_id":"p1"}
    rows = [{"type":"usage","usage":usage,**ids},{"type":"response_completed",**ids},
            {"type":"result","version":"1.0","data":raw}]
    (agent/"events.jsonl").write_bytes(b"".join(json.dumps(row).encode()+b"\n" for row in rows))
    manifest = collect(tmp_path,run)
    traj,scores = collected_scores(tmp_path,manifest)
    assert manifest["coverage"] == "complete" and scores["usage.input_tokens"]["value"] == raw["report"]["input_tokens"]
    auxiliary, = [s for s in traj["steps"] if s["extra"].get("purpose") == "epoch_compression"]
    assert auxiliary["extra"]["content_exported"] is False and not auxiliary.get("tool_calls")


@pytest.mark.parametrize("native_atif", [False, True], ids=["rollout-only", "native-atif-and-rollout"])
def test_codex_collection_binds_unique_native_usage_before_grading(tmp_path, native_atif):
    run, agent = setup_run(tmp_path, "codex")
    events = [json.loads(line) for line in (ROOT / "testdata/vnext/codex/success.jsonl").read_bytes().splitlines()]
    if native_atif:
        # Harbor's native ATIF carries the steps and unscoped cumulative totals.
        (agent / "trajectory.json").write_text(codex_trajectory(events).model_dump_json(), encoding="utf-8")
    record = next(e for e in events if e["type"] == "token_usage_record")
    events.insert(events.index(record), copy.deepcopy(record))
    native = agent / "rollout.jsonl"
    native.write_text("".join(json.dumps(e) + "\n" for e in events), encoding="utf-8")
    original = native.read_bytes()
    manifest = collect(tmp_path, run)
    trajectory, scores = collected_scores(tmp_path, manifest)
    assert manifest["coverage"] == "complete"
    assert manifest["atif_schema"] == trajectory["schema_version"] == "ATIF-v1.7"
    assert trajectory["extra"]["native_response_ids"] == ["resp_fixture"]
    assert trajectory["extra"]["usage_complete"] is True
    for key, expected in (("input_tokens", 120), ("output_tokens", 7), ("cached_input_tokens", 20)):
        assert (scores["usage." + key]["status"], scores["usage." + key]["value"]) == ("valid", expected)
    assert scores["cost.known_usd"]["value"] is None
    assert native.read_bytes() == original


@pytest.mark.parametrize(("changes", "source", "expected", "coverage"), [
    pytest.param({}, "closed", "0.10", "complete", id="reported"),
    pytest.param({"cost_status": "exact", "cost_usd_decimal": "0"}, "closed", "0", "complete", id="explicit-zero"),
    pytest.param({"cost_status": "estimated", "price_revision": "fixture-1"}, "closed", "0.10", "complete", id="versioned-estimate"),
    pytest.param({"cost_status": "estimated"}, "closed", None, "unknown", id="unversioned-estimate"),
    pytest.param({"usage_scope": "historical_context"}, "closed", None, "unknown", id="unscoped-cost"),
    pytest.param({"cost_usd_decimal": 0.10}, "closed", None, "unknown", id="float-only"),
    pytest.param({}, "unbound-session", None, "unknown", id="unbound-session"),
    pytest.param({}, "truncated", "0.10", "unknown", id="known-subtotal"),
    pytest.param({"usage_scope": "session_inclusive", "includes_children": True},
                 "with-child", "0.10", "complete", id="inclusive-fee-without-inclusive-tokens"),
    pytest.param({}, "with-child", None, "unknown", id="unspecified-child-scope"),
])
def test_codex_collection_reconciles_native_cost(tmp_path, changes, source, expected, coverage):
    run, agent = setup_run(tmp_path, "codex")
    events = [json.loads(line) for line in (ROOT / "testdata/vnext/codex/success.jsonl").read_bytes().splitlines()]
    native_atif = codex_trajectory(events).to_json_dict()
    extra = {"usage_scope": "unique_response_delta", "cost_status": "reported", "cost_usd_decimal": "0.10", **changes}
    if source == "with-child":
        native_atif["subagent_trajectories"] = [{
            "schema_version": native_atif["schema_version"], "session_id": "child", "trajectory_id": "child",
            "agent": native_atif["agent"], "steps": [{"step_id": 1, "source": "agent", "message": "child"}],
        }]
        native_atif["final_metrics"] = {}
    native_atif["final_metrics"]["extra"] = extra
    (agent / "trajectory.json").write_text(json.dumps(native_atif), encoding="utf-8")
    if source == "unbound-session":
        events = [e for e in events if e["type"] != "session_meta"]
        for e in events:
            if e["type"] == "token_usage_record":
                del e["payload"]["session_id"]
    data = "".join(json.dumps(e) + "\n" for e in events)
    (agent / "rollout.jsonl").write_text(data + ('{"broken":' if source == "truncated" else ""), encoding="utf-8")
    manifest = collect(tmp_path, run)
    trajectory, scores = collected_scores(tmp_path, manifest)
    assert scores["cost.known_usd"]["value"] == expected
    assert scores["cost.coverage_state"]["value"] == coverage
    if expected is not None:
        assert trajectory["final_metrics"]["extra"] == extra
        assert scores["cost.known_units"]["value"] == 1
    if source == "truncated":
        assert scores["usage.input_tokens"]["status"] == "missing"
        assert scores["cost.unknown_units"]["value"] is None
    if source == "with-child":
        assert all(scores["usage." + k]["status"] == "missing" for k in ("input_tokens", "output_tokens", "cached_input_tokens"))


@pytest.mark.parametrize("fault", ["missing-usage", "truncated", "unfinished-turn", "missing-rollout"])
def test_codex_collection_never_fills_unknown_usage_from_native_atif(tmp_path, fault):
    run, agent = setup_run(tmp_path, "codex")
    events = [json.loads(line) for line in (ROOT / "testdata/vnext/codex/success.jsonl").read_bytes().splitlines()]
    (agent / "trajectory.json").write_text(codex_trajectory(events).model_dump_json(), encoding="utf-8")
    if fault == "missing-usage":
        events = [e for e in events if e["type"] != "token_usage_record"]
    if fault == "unfinished-turn":
        events.append({"type": "event_msg", "payload": {"type": "task_started"}})
    if fault != "missing-rollout":
        data = "".join(json.dumps(e) + "\n" for e in events)
        (agent / "rollout.jsonl").write_text(data + ('{"broken":' if fault == "truncated" else ""), encoding="utf-8")
    manifest = collect(tmp_path, run)
    trajectory, scores = collected_scores(tmp_path, manifest)
    assert trajectory["extra"]["usage_complete"] is False
    assert not trajectory.get("final_metrics")
    assert all(scores["usage." + key]["status"] == "missing" for key in ("input_tokens", "output_tokens", "cached_input_tokens"))
    if fault in {"truncated", "unfinished-turn"}:
        assert manifest["coverage"] == "gapped"


def test_codex_collection_keeps_production_quota_when_reusing_probe_parser(tmp_path):
    run, agent = setup_run(tmp_path, "codex")
    # An unconverted native diagnostic must not reduce the existing 64 MiB
    # collection quota to the probe parser's 16 MiB fixture limit.
    diagnostic = json.dumps({"type": "diagnostic", "payload": "x" * (16 * 1024 * 1024)}) + "\n"
    native = agent / "rollout.jsonl"
    native.write_bytes(diagnostic.encode() + (ROOT / "testdata/vnext/codex/success.jsonl").read_bytes())
    with pytest.raises(ValueError, match="limit"):
        jsonl(native)
    manifest = collect(tmp_path, run)
    _, scores = collected_scores(tmp_path, manifest)
    assert manifest["coverage"] == "complete"
    assert (scores["usage.input_tokens"]["status"], scores["usage.input_tokens"]["value"]) == ("valid", 120)


@pytest.mark.parametrize("fault", ["conflicting-response", "session-mismatch", "total-mismatch"])
def test_codex_collection_rejects_conflicting_native_accounting(tmp_path, fault):
    run, agent = setup_run(tmp_path, "codex")
    events = [json.loads(line) for line in (ROOT / "testdata/vnext/codex/success.jsonl").read_bytes().splitlines()]
    native_atif = codex_trajectory(events).to_json_dict()
    if fault == "conflicting-response":
        record = copy.deepcopy(next(e for e in events if e["type"] == "token_usage_record"))
        record["payload"]["usage"]["input_tokens"] += 1
        events.append(record)
    elif fault == "session-mismatch":
        native_atif["session_id"] = "another-session"
    else:
        native_atif["final_metrics"]["total_prompt_tokens"] += 1
    (agent / "trajectory.json").write_text(json.dumps(native_atif), encoding="utf-8")
    (agent / "rollout.jsonl").write_text("".join(json.dumps(e) + "\n" for e in events), encoding="utf-8")
    manifest = collect(tmp_path, run)
    assert manifest["coverage"] == "gapped" and "conversion_failed" in manifest["reasons"]
    assert not any(a["artifact"]["role"] == "atif" for a in manifest["artifacts"])


@pytest.mark.parametrize("unknown_field", ["model_usage_exact", "unknown_model_usage_calls", "unknown_usage_attempts"])
def test_patchloop_collection_preserves_incomplete_usage_and_known_cost(tmp_path, unknown_field):
    run, agent = setup_run(tmp_path)
    raw = json.loads((ROOT / "testdata/vnext/patchloop/success.json").read_bytes())
    raw["report"][unknown_field] = False if unknown_field == "model_usage_exact" else 1
    # Give every visible physical request a known cost so the missing attempt,
    # not another unavailable price, is what prevents complete cost coverage.
    for event in raw["activity"]:
        if event["type"] == "model.completed":
            event["data"]["usage"].update(cost_status="reported", cost_usd="0.10")
    native_result(agent, raw)
    manifest = collect(tmp_path, run)
    trajectory, scores = collected_scores(tmp_path, manifest)
    assert manifest["coverage"] == "complete"
    assert manifest["atif_schema"] == trajectory["schema_version"] == "ATIF-v1.8"
    assert trajectory["extra"]["usage_complete"] is False
    for field in ("unknown_model_usage_calls", "unknown_usage_attempts"):
        assert trajectory["extra"][field] == raw["report"][field]
    assert all(scores["usage." + key]["status"] == "missing" for key in ("input_tokens", "output_tokens", "cached_input_tokens"))
    assert (scores["cost.known_usd"]["status"], scores["cost.known_usd"]["value"]) == ("valid", "1.30")
    assert scores["cost.known_units"]["value"] == 13
    assert scores["cost.unknown_units"]["status"] == "missing"
    assert scores["cost.unknown_units"]["value"] is None
    assert scores["cost.coverage_state"]["value"] == "unknown"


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
    trajectory, scores = collected_scores(tmp_path, first)
    assert trajectory["extra"]["usage_complete"] is True
    assert (scores["usage.input_tokens"]["status"], scores["usage.input_tokens"]["value"]) == ("valid", 147697)
    assert (scores["usage.output_tokens"]["status"], scores["usage.output_tokens"]["value"]) == ("valid", 1005)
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


def test_optional_evidence_failure_preserves_actual_verifier_reward(tmp_path):
    run, _ = setup_run(tmp_path)
    shared = tmp_path / "shared"
    record = {"schema": "acp.verifier/2", "state": "succeeded", "rewards": {"reward": 0.75}}
    (shared / "verifier-record.json").write_text(json.dumps(record))
    (shared / "spool").mkdir()
    (shared / "spool/optional.jsonl").write_bytes(b"invalid-json\n")
    result = collect(tmp_path, run)
    assert result["coverage"] == "gapped" and result["reasons"] == ["optional_evidence_unavailable"]
    items = {a["artifact"]["role"]: a for a in result["artifacts"]}
    assert set(items) == {"verifier_record", "trace_manifest"}
    assert json.loads((tmp_path / items["verifier_record"]["source_path"]).read_bytes()) == record
    assert collect(tmp_path, run) == result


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

import copy
import hashlib
import inspect
import json
from pathlib import Path

import pytest
from harbor.agents.installed.codex import Codex, CodexOptions
from harbor.models.trajectories import Trajectory

from acp_executor.agent_contracts import EvidenceError, bind_codex_usage, codex_contract, jsonl, patchloop_contract, patchloop_projection

ROOT = Path(__file__).resolve().parents[2]
FIXTURES = ROOT / "testdata/vnext"


@pytest.mark.parametrize("raw", [[], {"schema_version": "1.0", "activity": [None]},
    {"schema_version": "1.0", "activity": [{"type": "model.completed", "data": []}]},
    {"schema_version": "1.0", "activity": [], "report": []}])
def test_patchloop_malformed_objects_raise_evidence_error(raw):
    with pytest.raises(EvidenceError):
        patchloop_projection(raw)


def test_codex_malformed_usage_raises_evidence_error():
    with pytest.raises(EvidenceError, match="usage"):
        bind_codex_usage(None, [{"type": "token_usage_record", "payload": {"response_id": "r", "usage": None}}], complete=True)


def test_provenance_hashes_and_pinned_adapter():
    provenance = json.loads((FIXTURES / "provenance.json").read_text("utf-8"))
    assert len(provenance["cases"]) == 12
    for case in provenance["cases"]:
        assert hashlib.sha256((FIXTURES / case["fixture"]).read_bytes()).hexdigest() == case["fixture_sha256"]
        assert case["source_kind"] in {"native_cli_projection", "native_cli_stub_provider", "synthetic_fault"}
        if case["source_kind"] == "synthetic_fault":
            assert case["real_model"] is False and "parser only" in case["coverage"]
        if case["agent"] == "codex" and case["case"] == "interrupted":
            assert case["kill_after_request_accepted"] is True
    versions = json.loads((FIXTURES / "versions.json").read_text("utf-8"))
    assert hashlib.sha256(Path(inspect.getfile(Codex)).read_bytes()).hexdigest() == versions["harbor"]["adapter_sha256"]
    assert versions["codex"]["version"] == "0.157.1"
    for request in versions["codex"]["native_transport"]:
        assert request["path"] == "/responses" and request["model"] == "fixture-model"
        assert request["reasoning"]["effort"] == "high" and not request["authorization_present"]


def test_pinned_codex_adapter_configuration(tmp_path):
    agent = Codex(logs_dir=tmp_path, model_name="openai/fixture-model", version="0.157.1", reasoning_effort="high",
                  config={"model_provider": "fixture", "model_providers": {"fixture": {"name": "fixture", "wire_api": "responses"}}})
    assert "model_reasoning_effort=high" in agent.compile_cli_flags()
    config = agent._build_effective_config("http://127.0.0.1:1234")
    assert config["model_providers"]["fixture"]["base_url"] == "http://127.0.0.1:1234"
    assert agent.parse_version("codex-cli 0.157.1") == "0.157.1"
    with pytest.raises(ValueError):
        CodexOptions(reasoning_effort="unreviewed-effort")
    # This exact pinned adapter intentionally delegates sandboxing to its
    # outer container. CLI read-only fixture capture does not validate this.
    run = inspect.getsource(Codex.run)
    assert "--dangerously-bypass-approvals-and-sandbox" in run and "--json" in run


@pytest.mark.parametrize("case,code,state,collection", [
    ("success", 0, "completed", "complete"), ("failure", 1, "failed", "complete"),
    ("interrupted", 1, "cancelled", "partial"),
])
def test_native_codex_terminal_and_usage(case, code, state, collection):
    result = codex_contract(FIXTURES / f"codex/{case}.jsonl", FIXTURES / f"codex/{case}.stdout.jsonl", code,
                            controller_cancelled=case == "interrupted")
    assert (result["state"], result["collection"]) == (state, collection)
    assert result["cost_status"] == "unknown" and result["ttft_status"] == "not_supported"
    if case == "success":
        assert result["usage"] == {"input_tokens": 120, "output_tokens": 7, "cached_input_tokens": 20}
        assert result["response_ids"] == ["resp_fixture"]
        trajectory = Trajectory.model_validate(result["trajectory"].model_dump())
        assert trajectory.final_metrics.total_prompt_tokens == 120
        assert sum(s.metrics.prompt_tokens for s in trajectory.steps if s.metrics) == 120
    else:
        assert result["usage"] is None


@pytest.mark.parametrize("case", ["missing-usage", "truncated"])
def test_codex_missing_evidence_is_never_zero(case):
    result = codex_contract(FIXTURES / f"codex/{case}.jsonl", FIXTURES / "codex/success.stdout.jsonl", 0)
    assert result["usage_status"] == "unknown" and result["trajectory"].final_metrics is None
    if case == "truncated":
        assert result["collection"] == "partial"


def test_codex_does_not_infer_cancel_from_exit_code_or_warning():
    result = codex_contract(FIXTURES / "codex/interrupted.jsonl", FIXTURES / "codex/interrupted.stdout.jsonl", 1)
    assert result["state"] == "unknown"
    events, partial = jsonl(FIXTURES / "codex/approval.jsonl")
    assert not partial and events[0]["payload"]["type"] == "approval_required"
    with pytest.raises(EvidenceError, match="exit/terminal"):
        codex_contract(FIXTURES / "codex/success.jsonl", FIXTURES / "codex/success.stdout.jsonl", 1)


def test_corrupt_middle_jsonl_is_rejected(tmp_path):
    path = tmp_path / "broken.jsonl"
    path.write_text('{}\n{broken\n{}\n')
    with pytest.raises(EvidenceError, match="corrupt native record"):
        jsonl(path)


def test_native_patchloop_reconciles_calls_usage_and_approval_replay():
    result = patchloop_contract(FIXTURES / "patchloop/success.json")
    assert (result["model_calls"], result["tool_calls"], result["tool_results"], result["tool_successes"]) == (13, 14, 14, 12)
    assert result["approval_events"] == 6 and result["pending_tool_ids"] == []
    trajectory = Trajectory.model_validate(result["trajectory"].model_dump())
    assert trajectory.final_metrics.total_prompt_tokens == 147697
    assert trajectory.final_metrics.total_completion_tokens == 1005
    assert sum(s.metrics.prompt_tokens for s in trajectory.steps) == 147697
    assert trajectory.final_metrics.extra["cost_status"] == "estimated"


@pytest.mark.parametrize("case,state", [("approval", "approval_required"), ("failure", "failed"), ("interrupted", "cancelled"), ("missing-usage", "completed")])
def test_patchloop_faults_keep_unknown_usage(case, state):
    result = patchloop_contract(FIXTURES / f"patchloop/{case}.json")
    assert result["state"] == state and result["usage_status"] == "unknown"
    if result["trajectory"]:
        assert result["trajectory"].final_metrics is None


def test_patchloop_corruption_and_conflicting_replay_rejected(tmp_path):
    with pytest.raises(EvidenceError, match="incomplete"):
        patchloop_contract(FIXTURES / "patchloop/truncated.json")
    source = json.loads((FIXTURES / "patchloop/success.json").read_text("utf-8"))
    duplicate = copy.deepcopy(source["activity"][0])
    duplicate["data"]["usage"]["input_tokens"] += 1
    source["activity"].append(duplicate)
    path = tmp_path / "conflict.json"
    path.write_text(json.dumps(source), encoding="utf-8")
    with pytest.raises(EvidenceError, match="conflicting duplicate"):
        patchloop_contract(path)

import hashlib
import json
from pathlib import Path

import pytest

from acp_executor.protocol import (
    canonical_json, canonicalize, load_json, parse_run, parse_launch, parse_result, Score,
)

FIXTURES = Path(__file__).resolve().parents[2] / "testdata/vnext/protocol"


def read(name):
    return (FIXTURES / name).read_bytes()


@pytest.mark.parametrize("scenario", ["success", "test_failure", "verifier_error", "timed_out_pass", "user_cancelled", "trace_gap"])
def test_shared_results(scenario):
    run = parse_run(read("run.json"))
    parse_launch(read("launch.json"), run)
    result = parse_result(read(f"result-{scenario}.json"), run)
    if scenario in ("timed_out_pass", "user_cancelled"):
        assert result.initial_evaluation.scores[0].value is True
    if scenario == "verifier_error":
        assert result.agent_execution.state == "succeeded"
        assert result.initial_evaluation.scores == []


def test_independent_grade_owner():
    run = parse_run(read("run-grade.json"))
    result = parse_result(read("result-grade.json"), run)
    assert result.agent_execution is None
    assert run.owner.id != run.attempt_id


@pytest.mark.parametrize("vector", json.loads(read("reject-vectors.json")), ids=lambda v: v["name"])
def test_shared_rejections(vector):
    run = parse_run(read("run.json"))
    with pytest.raises(ValueError):
        raw = canonical_json(vector["document"])
        if vector["kind"] == "run":
            parse_run(raw)
        elif vector["kind"] == "launch":
            parse_launch(raw, run)
        elif vector["kind"] == "grade_result":
            parse_result(raw, parse_run(read("run-grade.json")))
        elif vector["kind"] == "result":
            parse_result(raw, run)
        else:
            pytest.fail("unknown vector kind: " + vector["kind"])


@pytest.mark.parametrize("vector", json.loads(read("accept-vectors.json")), ids=lambda v: v["name"])
def test_shared_accepted_boundaries(vector):
    run = parse_run(read("run-grade.json" if vector["kind"] == "grade_result" else "run.json"))
    raw = canonical_json(vector["document"])
    if vector["kind"] == "launch":
        parse_launch(raw, run)
    else:
        parse_result(raw, run)


@pytest.mark.parametrize("vector", json.loads(read("canonical-vectors.json")))
def test_shared_canonical_json(vector):
    canonical = canonicalize(vector["input"].encode())
    assert canonical.decode() == vector["canonical"]
    assert hashlib.sha256(canonical).hexdigest() == vector["sha256"]


@pytest.mark.parametrize("raw", [b'{"x":1,"x":2}', b'{"x":"\\ud800"}', b'{"x":"\\udc00"}', b'{} {}', b'{"x":NaN}'])
def test_ambiguous_json(raw):
    with pytest.raises(ValueError):
        load_json(raw)


def test_hash_tamper_and_missing_required_field():
    run = parse_run(read("run.json"))
    result = json.loads(read("result-success.json"))
    result["result_sha256"] = "0" * 64
    with pytest.raises(ValueError):
        parse_result(canonical_json(result), run)
    document = json.loads(read("run.json"))
    del document["evidence"]
    with pytest.raises(ValueError):
        parse_run(canonical_json(document))


@pytest.mark.parametrize("kind,value", [("boolean", False), ("number", 0.125), ("number", 0), ("category", "ok"), ("text", "说明"), ("decimal", "0.100")])
def test_score_typed_values(kind, value):
    score = json.loads(read("result-success.json"))["initial_evaluation"]["scores"][0]
    score.update(metric_key="fixture.measurement", value_type=kind, value=value)
    Score.model_validate(score)


@pytest.mark.parametrize("status", ["not_supported", "not_applicable", "missing", "error"])
def test_missing_score_requires_reason(status):
    score = json.loads(read("result-success.json"))["initial_evaluation"]["scores"][0]
    score.update(status=status, value=None, reason_code="fixture_reason")
    Score.model_validate(score)
    score["reason_code"] = ""
    with pytest.raises(ValueError):
        Score.model_validate(score)


def test_run_hash_binds_evaluator_and_evidence():
    run = json.loads(read("run.json"))
    run["evaluator_revision_id"] = "00000000-0000-4000-8000-000000000099"
    with pytest.raises(ValueError):
        parse_run(canonical_json(run))

"""Supervisor publication contracts with fixed local trials; no Docker/model."""
import json
from pathlib import Path
from types import SimpleNamespace

import pytest
from harbor.models.trial.result import ExceptionInfo
from harbor.trial.trial import Trial

from acp_executor.agents.patchloop import ApprovalRequired
from acp_executor.protocol import canonical_json, parse_result, parse_run, result_hash
from test_grade import source

ROOT = Path(__file__).resolve().parents[2]


@pytest.mark.parametrize("fault", ["approval", "adapter-shape"])
def test_trial_once_publishes_native_failure_and_independent_verifier(tmp_path, monkeypatch, fault):
    import acp_executor.main as main
    import acp_executor.supervisor as supervisor
    import acp_executor.collect as collector

    _, trial_path, result = source(tmp_path)
    run = parse_run((ROOT / "testdata/vnext/protocol/run.json").read_bytes())
    (tmp_path / "input").mkdir()
    (tmp_path / "input/run.json").write_bytes(canonical_json(run.model_dump()))
    (tmp_path / "input/owner.json").write_text(json.dumps(run.owner.model_dump()), encoding="utf-8")
    (tmp_path / "shared").mkdir()
    if fault == "approval":
        result.exception_info = ExceptionInfo.from_exception(ApprovalRequired("fixed policy requires approval"))
        result.verifier_result = None
    else:
        def invalid_adapter(*args):
            raise AttributeError("unsupported nested native event shape")
        monkeypatch.setattr(collector, "normalize", invalid_adapter)

    async def no_op(*args, **kwargs):
        return None

    async def fixed_result():
        return result

    fake_trial = SimpleNamespace(agent=SimpleNamespace(run=no_op), _run_separate_verifier=no_op,
        run=fixed_result, paths=SimpleNamespace(trial_dir=trial_path, verifier_dir=trial_path / "verifier"))

    async def create(config):
        return fake_trial

    monkeypatch.setattr(main, "inputs", lambda root: (run, None))
    monkeypatch.setattr(supervisor, "config_for", lambda *args: SimpleNamespace(agent=SimpleNamespace(), verifier=SimpleNamespace()))
    monkeypatch.setattr(Trial, "create", create)
    # All awaits use immediate stubs; exercise publication without a lifecycle.
    with pytest.raises(StopIteration):
        main.trial_once(tmp_path).send(None)
    emitted = json.loads((tmp_path / "shared/result.json").read_bytes())
    emitted["collection"]["resources_stopped"] = True  # independent controller stop proof
    emitted["result_sha256"] = result_hash(canonical_json(emitted))
    parse_result(canonical_json(emitted), run)
    if fault == "approval":
        assert emitted["agent_execution"]["state"] == "failed"
        assert emitted["agent_execution"]["error"]["category"] == "agent_error"
        assert emitted["agent_execution"]["error"]["native_type"] == "ApprovalRequired"
    else:
        assert emitted["agent_execution"]["state"] == "succeeded"
        assert emitted["initial_evaluation"]["state"] == "succeeded"
        assert emitted["collection"]["trace_completeness"] == "gapped"
        assert any(a["role"] == "verifier_record" for a in emitted["artifact_manifest"])
        assert json.loads((tmp_path / "shared/verifier-record.json").read_bytes())["passed"] is True

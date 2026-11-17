import json
import os
import sys
import time
from pathlib import Path

import pytest

from acp_runner.artifacts import Redactor, write_artifacts
from acp_runner.fake import payload
from acp_runner.patchloop import ProtocolError, command, parse_cli
from acp_runner.process import ProcessResult, clean_environment, run_process
from acp_runner.protocol import MAX_JSON, Result


def stub(tmp_path, data, code=0):
    path = tmp_path / "stub.py"
    path.write_text(f"import sys\nsys.stdout.write({json.dumps(data)!r})\nsys.exit({code})\n", encoding="utf-8")
    return run_process([sys.executable, str(path)], tmp_path, 5, clean_environment())


@pytest.mark.parametrize("code,status,outcome,condition", [
    (0, "completed", "completed", "ended"), (1, "failed", "failed", "ended"),
    (10, "waiting_for_approval", "active", "waiting_for_approval"),
    (11, "paused", "active", "paused"), (13, "recovery_required", "active", "recovery_required"),
    (14, "cancelled", "cancelled", "ended")])
def test_all_task_exit_codes(request_input, tmp_path, code, status, outcome, condition):
    data = payload()
    data.update(status=status, outcome=outcome, runtime_condition=condition)
    result = Result.initial(request_input)
    parse_cli(stub(tmp_path, data, code), result)
    assert result.cli_exit_code == code
    assert result.agent_outcome == outcome
    assert (result.state == "succeeded") == (code == 0)


@pytest.mark.parametrize("code,category", [(1, "execution_failed"), (2, "usage_error"), (12, "conflict"), (13, "recovery_required")])
def test_structured_errors(request_input, tmp_path, code, category):
    data = {"schema_version": "1.0", "status": "error", "error_category": category,
            "error": {"category": category, "message": "fixed error"}}
    result = Result.initial(request_input)
    parse_cli(stub(tmp_path, data, code), result)
    assert result.state == "failed" and result.error_category


@pytest.mark.parametrize("field,value", [("status", "failed"), ("outcome", "active"),
                                         ("runtime_condition", "running"), ("schema_version", "2.0"),
                                         ("report", None)])
def test_conflicting_fields_are_not_success(request_input, tmp_path, field, value):
    data = payload()
    data[field] = value
    with pytest.raises(ProtocolError):
        parse_cli(stub(tmp_path, data), Result.initial(request_input))


@pytest.mark.parametrize("data", [b"{", b"{}", b"[]", b'{}\n{}', b'{"schema_version":"1.0","report":NaN}'])
def test_malformed_json(request_input, data):
    with pytest.raises(ProtocolError):
        parse_cli(ProcessResult(0, data, b""), Result.initial(request_input))


def test_output_limit_and_timeout(request_input, tmp_path):
    result = run_process([sys.executable, "-c", f"import sys;sys.stdout.write('x'*{MAX_JSON+100000})"], tmp_path, 10, clean_environment())
    assert result.overflow and len(result.stdout) == MAX_JSON
    with pytest.raises(ProtocolError):
        parse_cli(result, Result.initial(request_input))
    result = run_process([sys.executable, "-c", "import time;time.sleep(60)"], tmp_path, 0.2, clean_environment())
    assert result.timed_out


def test_evaluation_output_quota_does_not_stop_work_or_cancel_deadline(tmp_path):
    code = "import sys,time; from pathlib import Path; print('x'*70000,flush=True); time.sleep(.2); Path('done').touch()"
    result = run_process([sys.executable, "-c", code], tmp_path, 5, clean_environment(), 64, stop_on_output_limit=False)
    assert result.overflow and len(result.stdout) == 64 and result.returncode == 0 and (tmp_path / "done").exists()
    code = "import time; print('x'*70000,flush=True); time.sleep(10)"
    result = run_process([sys.executable, "-c", code], tmp_path, .5, clean_environment(), 64, stop_on_output_limit=False)
    assert result.overflow and result.timed_out


@pytest.mark.skipif(os.name != "posix", reason="requires real Linux process-group semantics")
def test_timeout_kills_descendant(tmp_path):
    pidfile = tmp_path / "child.pid"
    code = "import subprocess,time;from pathlib import Path;p=subprocess.Popen(['sleep','60']);Path('child.pid').write_text(str(p.pid));time.sleep(60)"
    result = run_process([sys.executable, "-c", code], tmp_path, 0.5, clean_environment())
    assert result.timed_out
    pid = int(pidfile.read_text())
    stat = Path(f"/proc/{pid}/stat")
    for _ in range(20):
        if not stat.exists() or stat.read_text().split()[2] == "Z":
            break
        time.sleep(0.05)
    else:
        pytest.fail("descendant survived timeout")


def test_unknown_cost_null_and_precise_decimal(request_input):
    data = payload()
    data["report"].update(cost_usd=0, cost_status="unknown")
    result = Result.initial(request_input)
    parse_cli(ProcessResult(0, json.dumps(data).encode(), b""), result)
    assert result.cost_usd is None
    raw = json.dumps(data).replace('"cost_usd": 0', '"cost_usd": 0.1234567890123456789').replace('"cost_status": "unknown"', '"cost_status": "estimated"')
    parse_cli(ProcessResult(0, raw.encode(), b""), result)
    assert result.cost_usd == "0.1234567890123456789"


def test_artifacts_remove_test_credentials(request_input, tmp_path):
    secret = "test-key-not-for-any-provider"
    result = Result.initial(request_input)
    write_artifacts(tmp_path, result, {"summary": secret}, secret.encode(), secret.encode(), secret.encode(), Redactor([secret]))
    for path in tmp_path.iterdir():
        assert secret.encode() not in path.read_bytes()


def test_command_is_fixed_argv(request_input, tmp_path):
    request_input.snapshot.config.provider = "deepseek"
    request_input.snapshot.config.model = "deepseek-flash"
    request_input.snapshot.case.goal = "goal ; echo unsafe"
    argv = command(request_input, tmp_path)
    assert argv[:3] == ["patchloop", "run", "goal ; echo unsafe"]
    assert argv[argv.index("--sandbox")+1] == "local"
    assert argv[argv.index("--provider")+1] == "deepseek"
    assert argv[argv.index("--model")+1] == "deepseek-flash"
    assert "--json" in argv and "--non-interactive" in argv


def test_vnext_effort_uses_reviewed_provider_binding(tmp_path):
    from patchloop.providers.config import ProfileResolver
    # An explicit empty file avoids loading a user's provider configuration.
    config = tmp_path / "providers.toml"
    config.write_text("schema_version = 1\n", encoding="utf-8")
    binding = ProfileResolver().resolve("deepseek", "deepseek-flash", config_path=config)
    assert binding.model == "deepseek-flash"
    assert binding.generation.reasoning_effort == "high"


def test_recorded_cli_fixture(request_input):
    fixture = Path(__file__).resolve().parents[2] / "testdata/runner/cli-completed.json"
    result = Result.initial(request_input)
    parse_cli(ProcessResult(0, fixture.read_bytes(), b""), result)
    assert result.state == "succeeded" and result.cost_usd is None


@pytest.mark.parametrize("case,code", [("success", 0), ("approval", 10), ("failure", 1), ("interrupted", 14), ("missing-usage", 0)])
def test_vnext_native_and_fault_envelopes(request_input, case, code):
    fixture = Path(__file__).resolve().parents[2] / "testdata/vnext/patchloop" / f"{case}.json"
    result = Result.initial(request_input)
    parse_cli(ProcessResult(code, fixture.read_bytes(), b""), result)
    assert result.cli_exit_code == code
    if case == "success":
        assert result.input_tokens == 147697 and result.output_tokens == 1005
    if case == "missing-usage":
        assert result.input_tokens is None and result.output_tokens is None


def test_redaction_expansion_produces_structured_failure(request_input, tmp_path, monkeypatch):
    from acp_runner import artifacts
    monkeypatch.setattr(artifacts, "MAX_JSON", 100)
    result = Result.initial(request_input)
    write_artifacts(tmp_path, result, {"summary": "x"*90}, b"", b"", b"", Redactor(["x"]))
    saved = json.loads((tmp_path / "result.json").read_bytes())
    assert saved["state"] == "failed" and saved["error_category"] == "artifact_limit"
    assert json.loads((tmp_path / "agent.json").read_bytes())["collection_error"]

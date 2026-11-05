import json
import os
import subprocess
import sys
from pathlib import Path

import pytest

from acp_runner.__main__ import run
from acp_runner.artifacts import AlreadyStarted, Redactor, claim, existing_result
from acp_runner.protocol import RunInput, canonical, digest, load_json


def test_input_hash_and_no_secret_fields(input_payload, tmp_path):
    path = tmp_path / "input.json"
    path.write_bytes(canonical(input_payload))
    RunInput.read(path)
    input_payload["snapshot"]["config"]["api_key"] = "test-secret"
    path.write_bytes(canonical(input_payload))
    with pytest.raises(ValueError):
        RunInput.read(path)
    del input_payload["snapshot"]["config"]["api_key"]
    input_payload["snapshot"]["config"]["budget"]["max_steps"] += 1
    path.write_bytes(canonical(input_payload))
    with pytest.raises(ValueError, match="fingerprint"):
        RunInput.read(path)


@pytest.mark.parametrize("raw", [b'{"x":1,"x":2}', b'{"x":NaN}', b'{"x":1e999}', b'{} {}', b'[]'])
def test_strict_json(raw):
    with pytest.raises(ValueError):
        load_json(raw)


def test_fake_run_and_read_only_reuse(request_input, fixture_root, tmp_path):
    out, work = tmp_path / "output", tmp_path / "workspace"
    result = run(request_input, out, fixture_root, work)
    assert (result.state, result.verdict, result.source_kind) == ("succeeded", "passed", "fake"), result
    assert result.cost_usd is None and result.cost_status == "unknown"
    mtimes = {p.name: p.stat().st_mtime_ns for p in out.iterdir()}
    # Valid result wins even if the source/workspace are no longer present.
    reused = run(request_input, out, tmp_path / "absent", tmp_path / "different-workspace")
    assert result == reused
    assert mtimes == {p.name: p.stat().st_mtime_ns for p in out.iterdir()}
    assert not (tmp_path / "different-workspace").exists()
    (out / "agent.json").write_text("{}")
    with pytest.raises(AlreadyStarted):
        existing_result(out, request_input)


def test_marker_without_result_never_writes_workspace(request_input, fixture_root, tmp_path):
    out, work = tmp_path / "output", tmp_path / "workspace"
    claim(out, request_input)
    before = (out / "started.json").read_bytes()
    with pytest.raises(AlreadyStarted):
        run(request_input, out, fixture_root, work)
    assert not work.exists()
    assert (out / "started.json").read_bytes() == before
    assert not (out / "result.json").exists()


def test_concurrent_entry_only_starts_one_agent(input_payload, fixture_root, tmp_path):
    out, work, inp = tmp_path / "out", tmp_path / "workspace", tmp_path / "input.json"
    # wait keeps ownership live while the second process tries to claim it.
    config = input_payload["snapshot"]["config"]
    config["scenarios"]["calculator-division"] = "wait"
    input_payload["snapshot"]["config_sha256"] = digest(canonical(config))
    input_payload["input_sha256"] = digest(canonical(input_payload["snapshot"]))
    inp.write_bytes(canonical(input_payload))
    env = {**os.environ, "ACP_FIXTURE_ROOT": str(fixture_root), "ACP_WORKSPACE": str(work)}
    argv = [sys.executable, "-m", "acp_runner", "--input", str(inp), "--output", str(out)]
    processes = [subprocess.Popen(argv, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE) for _ in range(2)]
    outputs = [p.communicate(timeout=30) for p in processes]
    assert sorted(p.returncode for p in processes) == [0, 3], outputs
    result = json.loads((out / "result.json").read_bytes())
    assert result["state"] == "timed_out"
    assert len(list(out.glob("started.json"))) == 1
    assert (work / ".patchloop/fake-starts.log").read_text().splitlines() == ["started"]


@pytest.mark.parametrize("scenario,state,verdict,category", [
    ("test_failure", "succeeded", "failed", None),
    ("protocol_error", "failed", "not_run", "protocol_error"),
    ("crash", "failed", "not_run", "protocol_error"),
])
def test_fake_scenarios(request_input, fixture_root, tmp_path, scenario, state, verdict, category):
    request_input.snapshot.config.scenarios[request_input.snapshot.case.id] = scenario
    result = run(request_input, tmp_path / "out", fixture_root, tmp_path / "work")
    assert (result.state, result.verdict, result.error_category) == (state, verdict, category)


def test_redaction():
    secret = "fixture-secret-123456789"
    redactor = Redactor([secret])
    payload = {"summary": f"key {secret}", "nested": {"api_key": secret},
               "log": "Bearer tok-example password=foo postgres://user:pass@db/acp"}
    encoded = json.dumps(redactor.value(payload))
    for value in (secret, "tok-example", "password=foo", "user:pass@"):
        assert value not in encoded


def test_host_real_mode_refused_before_workspace(request_input, fixture_root, tmp_path):
    if Path("/etc/acp-runner-container").is_file():
        pytest.skip("host-only guard check")
    request_input.snapshot.source_kind = "real"
    request_input.snapshot.config.credential_env = "TEST_API_KEY"
    result = run(request_input, tmp_path / "out", fixture_root, tmp_path / "work")
    assert result.state == "failed"
    assert not (tmp_path / "work").exists()


@pytest.mark.skipif(os.name != "posix", reason="Linux hard deadline uses SIGALRM")
def test_overall_hard_deadline(request_input, fixture_root, tmp_path, monkeypatch):
    from acp_runner import __main__ as entry
    from acp_runner.process import run_process, clean_environment
    budget = request_input.snapshot.config.budget
    budget.agent_seconds, budget.verifier_seconds, budget.hard_seconds = 1, 1, 3
    # Stall a preparation subprocess, outside the per-Agent/per-verifier limits.
    def stalled_git(workspace, timeout):
        run_process([sys.executable, "-c", "import time;time.sleep(60)"], workspace, 60, clean_environment())
    monkeypatch.setattr(entry, "initialize_git", stalled_git)
    result = run(request_input, tmp_path / "out", fixture_root, tmp_path / "work")
    assert result.state == "timed_out" and result.error_category == "runner_timeout"
    assert result.duration_ms < 8000


def test_real_adapter_pipeline_with_stub_only(request_input, fixture_root, tmp_path, monkeypatch):
    from acp_runner import __main__ as entry
    from acp_runner.process import run_process, clean_environment
    from acp_runner.fake import payload
    from acp_runner.protocol import ProfileConfig
    request_input.snapshot.source_kind = "real"
    request_input.snapshot.config = ProfileConfig(
        budget=request_input.snapshot.config.budget, provider="test", model="test",
        credential_env="TEST_API_KEY")
    secret = "test-pipeline-credential"
    monkeypatch.setenv("TEST_API_KEY", secret)
    monkeypatch.setattr(entry, "require_container", lambda: None)
    cli_payload = payload()
    cli_payload["report"]["summary"] = secret
    # This injected stub is test-only. The production entry point has no
    # configurable executable override and still refuses real runs on the host.
    def stub_execute(request, workspace, timeout):
        code = ("from pathlib import Path; import sys; "
                "p=Path('calculator.py'); p.write_bytes(p.read_bytes().replace(b' // ',b' / ')); "
                f"print({json.dumps(cli_payload)!r}); print({secret!r}, file=sys.stderr)")
        return run_process([sys.executable, "-c", code], workspace, timeout, clean_environment()), [secret]
    monkeypatch.setattr(entry, "execute", stub_execute)
    result = run(request_input, tmp_path / "out", fixture_root, tmp_path / "workspace")
    assert (result.state, result.verdict) == ("succeeded", "passed"), result
    for artifact in (tmp_path / "out").iterdir():
        assert secret.encode() not in artifact.read_bytes()

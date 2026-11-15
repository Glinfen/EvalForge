import asyncio
import copy
import json
from pathlib import Path

import pytest
from harbor.agents.factory import AgentFactory
from harbor.agents.installed.codex import Codex
from harbor.environments.base import ExecResult
from harbor.models.agent.context import AgentContext
from harbor.trial.errors import AgentTimeoutError

from acp_executor.agents.patchloop import ApprovalRequired, PatchLoop, PatchLoopFailure
from acp_executor.catalog import AGENTS, binding_for, configure_real
from acp_executor.evidence import digest
from acp_executor.protocol import Run, run_hash, canonical_json
from acp_executor.supervisor import config_for
from acp_executor.task_runtime import classify_events, patchloop_command

ROOT = Path(__file__).resolve().parents[2]
FIXTURE = ROOT / "testdata/vnext/task07"


def bindings():
    return {"schema_version": 1, "providers": {"fixture": {
        "base_url": "http://127.0.0.1:17891", "credential_env": "ACP_FIXTURE_API_KEY",
        "models": {"fixture-model": {"reasoning_efforts": ["high"]}},
        "patchloop_toml": (FIXTURE / "providers.toml").read_text("utf-8")}}}


def real_run(kind):
    value = json.loads((ROOT / "testdata/vnext/protocol/run.json").read_text("utf-8"))
    config = value["snapshot"]["config"]
    config.update(agent_kind=kind, provider="fixture", model="fixture-model", credential_ref="ACP_FIXTURE_API_KEY")
    config["versions"].update(agent=AGENTS[kind][0], adapter=AGENTS[kind][1])
    config["model_parameters"]["reasoning_effort"] = "high"
    config["budget"].update(agent_ms=60000, verifier_ms=120000, hard_ms=240000, max_cost_usd="1.00")
    value["snapshot"].update(source_kind="real", config_sha256=digest(config))
    value["required_versions"] = config["versions"]
    value["input_sha256"] = run_hash(canonical_json(value))
    return Run.model_validate(value)


@pytest.mark.parametrize("kind", ["codex", "patchloop"])
def test_factory_uses_pinned_implementations_and_exact_configuration(tmp_path, kind):
    task = ROOT / "datasets/harbor-mvp/tasks/calculator-division"
    from acp_executor.identity import Owner
    config = config_for({"owner": Owner("test", "attempt", "a" * 32, "b" * 64).as_dict(), "trial_name": "trial"}, task, tmp_path)
    run = real_run(kind)
    config = configure_real(config, run, task, bindings())
    agent = AgentFactory.create_agent_from_config(config.agent, logs_dir=tmp_path / "logs")
    assert config.agent.model_name == "fixture-model"
    assert config.agent.model_api_key_name == "ACP_FIXTURE_API_KEY"
    assert config.agent.skip_model_parsing is True
    if kind == "codex":
        assert type(agent) is Codex
        assert "model_reasoning_effort=high" in agent.compile_cli_flags()
        assert agent._build_effective_config(config.agent.base_url)["model_providers"]["acp"]["env_key"] == "ACP_FIXTURE_API_KEY"
    else:
        assert type(agent) is PatchLoop
        argv = patchloop_command({**agent.request(), "instruction": "fix"}, Path("providers.toml"))
        assert "--events-jsonl" in argv and "--non-interactive" in argv
        assert argv[argv.index("--model") + 1] == "fixture-model"
        assert "resume" not in argv


@pytest.mark.parametrize("kind", ["codex", "patchloop"])
@pytest.mark.parametrize("task_name", ["harbor-mvp/tasks/calculator-division", "real-subset/tasks/open-jarvis__OpenJarvis-465"])
def test_main_evaluation_profile_selects_registered_agent(tmp_path, monkeypatch, kind, task_name):
    from acp_executor.identity import Owner
    from acp_executor.catalog import load_provider_bindings
    monkeypatch.syspath_prepend(str(ROOT / "scripts"))
    from prepare_harbor_tasks import DEFAULT_BINDINGS, EVALUATION_PROFILES, evaluation_profiles, materialize

    binding = load_provider_bindings(DEFAULT_BINDINGS)
    run = real_run(kind).model_dump(mode="json", exclude_none=True)
    profiles = evaluation_profiles(run["executor_image"], binding, json.loads(EVALUATION_PROFILES.read_bytes()))
    config = next(p["config"] for p in profiles if p["config"]["agent_kind"] == kind)
    source = ROOT / "datasets" / task_name
    suite = source.parents[1]
    tasks = json.loads((suite / "manifest.json").read_bytes())["tasks"]
    images = {t["id"]: "sha256:" + digest(t) for t in tasks}
    prepared = tmp_path / "prepared"
    dataset = materialize(suite, images, prepared)
    case = next(t for t in dataset["manifest"]["tasks"] if t["id"] == source.name)
    run["snapshot"].update(config=config, config_sha256=digest(config), case=case,
                           manifest_sha256=digest(dataset["manifest"]), source_sha256=dataset["source_sha256"])
    run["required_versions"] = config["versions"]
    run["input_sha256"] = run_hash(canonical_json(run))
    frozen = Run.model_validate(run)
    task = prepared / case["task_path"]
    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    trial = config_for({"owner": owner.as_dict(), "trial_name": "trial"}, task, tmp_path)
    trial = configure_real(trial, frozen, task, binding)
    agent = AgentFactory.create_agent_from_config(trial.agent, logs_dir=tmp_path / "logs")
    assert trial.agent.base_url == "https://api.deepseek.com" and trial.agent.model_api_key_name == "DEEPSEEK_API_KEY"
    assert (trial.agent.model_name, trial.agent.override_timeout_sec) == ("deepseek-flash", 300)
    if kind == "patchloop":
        assert isinstance(agent, PatchLoop) and agent.config["versions"]["adapter"] == "acp-patchloop-eval-1"
        assert agent.recipe["case_id"] == task.name
    else:
        assert isinstance(agent, Codex) and "model_reasoning_effort=high" in agent.compile_cli_flags()


@pytest.mark.parametrize("field", ["effort", "credential", "version", "endpoint", "environment_override", "capability"])
def test_real_configuration_fails_closed(field, tmp_path):
    run, catalog = real_run("patchloop"), bindings()
    if field == "effort":
        run.snapshot.config.model_parameters.reasoning_effort = "low"
    elif field == "credential":
        run.snapshot.config.credential_ref = "OTHER_API_KEY"
    elif field == "version":
        run.required_versions.agent = "latest"
    elif field == "endpoint":
        catalog["providers"]["fixture"]["base_url"] = "https://user:password@example.com"
    elif field == "capability":
        run.snapshot.config.capabilities.live_trace = True
    else:
        binding = catalog["providers"]["fixture"]
        binding["patchloop_toml"] = binding["patchloop_toml"].replace('[profiles.fixture]\n', '[profiles.fixture]\nreasoning_effort_env = "OVERRIDE"\n')
    from acp_executor.catalog import validate_versions
    with pytest.raises((ValueError, KeyError)):
        validate_versions(run)
        binding_for(run.snapshot.config, catalog)


@pytest.mark.parametrize("code,outcome,condition,category", [
    (0, "completed", "ended", None), (1, "failed", "ended", "agent_error"),
    (10, "active", "waiting_for_approval", "approval_required"), (14, "cancelled", "ended", "user_cancelled")])
def test_jsonl_terminal_mapping(code, outcome, condition, category):
    event = {"version": "1.0", "type": "result", "data": {"session_id": "native-session", "outcome": outcome, "runtime_condition": condition}}
    raw = json.dumps(event).encode() + b"\n"
    assert classify_events(raw, code) == (category, "native-session")
    with pytest.raises(ValueError):
        classify_events(raw + b'{}\n', code)
    with pytest.raises(ValueError):
        classify_events(raw + raw, code)


@pytest.mark.parametrize("code,category,exception", [(0, None, None), (10, "approval_required", ApprovalRequired), (1, "agent_error", PatchLoopFailure), (-9, "timeout", AgentTimeoutError)])
def test_patchloop_invokes_once_and_passes_only_selected_key(tmp_path, monkeypatch, code, category, exception):
    run = real_run("patchloop")
    recipe = json.loads((ROOT / "datasets/harbor-mvp/tasks/calculator-division/acp-task.json").read_text("utf-8"))
    agent = PatchLoop(logs_dir=tmp_path, acp_config=run.snapshot.config.model_dump(), acp_binding=bindings()["providers"]["fixture"], acp_recipe=recipe)
    monkeypatch.setenv("ACP_FIXTURE_API_KEY", "synthetic-selected")
    monkeypatch.setenv("OTHER_API_KEY", "must-not-propagate")
    calls = []
    class Environment:
        async def exec(self, command, **kwargs):
            calls.append((command, kwargs))
            (tmp_path / "acp-result.json").write_text(json.dumps({"category": category, "session_id": "native-session"}))
            return ExecResult(return_code=code)
    context = AgentContext()
    if exception:
        with pytest.raises(exception):
            asyncio.run(agent.run("fix", Environment(), context))
    else:
        asyncio.run(agent.run("fix", Environment(), context))
    assert len(calls) == 1
    assert calls[0][1]["env"] == {"ACP_FIXTURE_API_KEY": "synthetic-selected"}
    assert "synthetic-selected" not in calls[0][0] and context.metadata["session_id"] == "native-session"


def test_evaluation_cannot_run_before_harbor_setup(tmp_path):
    config = real_run("patchloop").snapshot.config.model_dump()
    config["versions"]["adapter"] = "acp-patchloop-eval-1"
    agent = PatchLoop(logs_dir=tmp_path, acp_config=config, acp_binding={}, acp_recipe={})
    with pytest.raises(PatchLoopFailure, match="verified Harbor environment"):
        asyncio.run(agent.run("fix", None, AgentContext()))


@pytest.mark.parametrize("network", [False, True])
@pytest.mark.parametrize("role", ["agent", "verifier"])
def test_only_agent_can_enable_network(tmp_path, network, role):
    from test_harbor_environment import environment
    from acp_executor.catalog import PATCHLOOP_SOURCE
    from acp_executor.evidence import read_json
    env = environment(tmp_path, session_id="trial__env" if role == "agent" else "trial__verifier__trial",
        acp_policy={"network": network, "workspace": "/workspace/repo", "agent_kind": "codex",
                    "agent_version": "0.157.1", "patchloop_source": PATCHLOOP_SOURCE})
    assert env.acp_plan["network_internal"] is (not network or role == "verifier")
    assert read_json(env.acp_overlay)["networks"]["default"]["internal"] is (not network or role == "verifier")
    assert read_json(env.acp_overlay)["services"]["main"].get("environment", {}) == (
        {"CODEX_HOME": "/installed-agent/codex-home"} if role == "agent" else {})


def test_control_refuses_extra_keys_and_fake_credentials():
    from acp_executor.control import operate
    request = {"action": "create", "run": real_run("codex").model_dump(), "credentials": {"ACP_FIXTURE_API_KEY": "synthetic", "OTHER_API_KEY": "synthetic"}}
    with pytest.raises(ValueError, match="exact registered"):
        operate(request)
    request["run"]["snapshot"]["source_kind"] = "fake"
    with pytest.raises(ValueError, match="only accepted"):
        operate(request)


def test_docker_inspection_evidence_redacts_all_environment_values(monkeypatch):
    from acp_executor.resources import Docker
    monkeypatch.setattr(Docker, "run", lambda *args: json.dumps([{"Config": {"Env": ["SELECTED_API_KEY=synthetic", "PATH=/bin"]}}]))
    result = Docker().inspect("container", "fixture")
    assert result["Config"]["Env"] == ["SELECTED_API_KEY=[redacted]", "PATH=[redacted]"]


@pytest.mark.parametrize("kind", ["codex", "patchloop"])
def test_native_trial_preflight_with_prepared_task(tmp_path, monkeypatch, kind):
    import sys
    sys.path.insert(0, str(ROOT / "scripts"))
    from prepare_harbor_tasks import materialize
    from acp_executor.identity import Owner
    from harbor.trial.trial import Trial
    monkeypatch.setenv("ACP_FIXTURE_API_KEY", "synthetic-selected")
    template = ROOT / "datasets/harbor-mvp"
    images = {p.name: "sha256:" + "c" * 64 for p in (template / "tasks").iterdir()}
    materialize(template, images, tmp_path / "prepared")
    task = tmp_path / "prepared/tasks/calculator-division"
    config = config_for({"owner": Owner("test", "attempt", "a" * 32, "b" * 64).as_dict(), "trial_name": "trial"}, task, tmp_path / "shared")
    config = configure_real(config, real_run(kind), task, bindings())
    trial = asyncio.run(Trial.create(config))
    assert type(trial.agent) is (Codex if kind == "codex" else PatchLoop)
    assert trial.task.config.verifier.environment_mode.value == "separate"

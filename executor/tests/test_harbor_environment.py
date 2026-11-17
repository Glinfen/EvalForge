import asyncio
import importlib.metadata
from pathlib import Path

import pytest
from harbor.models.task.verifier_mode import resolve_verifier_environment_definition
from harbor.environments.factory import EnvironmentFactory
from harbor.models.task.config import EnvironmentConfig as TaskEnvironmentConfig
from harbor.models.trial.config import EnvironmentConfig
from harbor.models.trial.paths import TrialPaths
from harbor.trial.trial import Trial

from acp_executor import HARBOR_VERSION
from acp_executor.evidence import read_json
from acp_executor.harbor_environment import HarborEnvironment
from acp_executor.identity import Owner
from acp_executor.supervisor import config_for

FIXTURE = Path(__file__).resolve().parents[2] / "testdata" / "harbor" / "lifecycle"
IMAGE = "python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c"


def owner():
    return Owner("test", "attempt", "a" * 32, "b" * 64)


def environment(tmp_path, **overrides):
    shared = tmp_path / "shared"
    kwargs = {"environment_dir": FIXTURE / "environment", "environment_name": "lifecycle",
              "session_id": "trial__env", "trial_paths": TrialPaths(trial_dir=shared / "harbor" / "trial"),
              "task_env_config": TaskEnvironmentConfig(docker_image=IMAGE),
              "acp_owner": owner().as_dict(), "acp_shared": str(shared), "acp_trial_name": "trial"}
    kwargs.update(overrides)
    return HarborEnvironment(**kwargs)


def test_pinned_factory_and_real_separate_verifier(tmp_path, monkeypatch):
    assert importlib.metadata.version("harbor") == HARBOR_VERSION
    started, stopped = [], []

    async def start(self, force_build):
        started.append(self)

    async def stop(self, delete):
        stopped.append(self)

    monkeypatch.setattr(HarborEnvironment, "start", start)
    monkeypatch.setattr(HarborEnvironment, "stop", stop)
    shared = tmp_path / "shared"
    spec = {"owner": owner().as_dict(), "trial_name": "trial"}

    async def exercise():
        config = config_for(spec, FIXTURE, shared)
        trial = await Trial.create(config)
        assert isinstance(trial.agent_environment, HarborEnvironment)
        definition = resolve_verifier_environment_definition(trial.task.config, trial.task.paths, None)
        plan = trial._network_plan(None, env_config=definition.config)
        async with trial._separate_verifier_env(definition, key="trial", plan=plan) as verifier:
            assert isinstance(verifier, HarborEnvironment)
            assert verifier.acp_role == "verifier"
            assert verifier.extra_docker_compose_paths == []
            for env in (trial.agent_environment, verifier):
                overlay = read_json(env.acp_overlay)
                labels = owner().labels(env.acp_role)
                assert overlay["services"]["main"]["labels"] == labels
                assert overlay["networks"]["default"]["labels"] == labels
                assert overlay["volumes"]["scratch"]["labels"] == labels
                assert env._docker_compose_paths[-1] == env.acp_overlay
                assert env._keep_containers is True
        assert started == stopped == [verifier]

    asyncio.run(exercise())


@pytest.mark.parametrize("override", [
    {"stream": True}, {"keep_containers": False}, {"extra_docker_compose": ["untrusted.yaml"]},
    {"mounts": [{"source": "/var/run/docker.sock", "target": "/var/run/docker.sock", "type": "bind"}]},
    {"session_id": "trial__verifier__unexpected"},
    {"task_env_config": TaskEnvironmentConfig(docker_image="python:latest")},
])
def test_rejects_unregistered_configuration(tmp_path, override):
    with pytest.raises(ValueError):
        environment(tmp_path, **override)


def test_no_destructive_down_and_keep_containers_stop(tmp_path, monkeypatch):
    env = environment(tmp_path)
    env.acp_plan["create"] = "completed"
    calls = []

    async def command(self, args, **kwargs):
        calls.append(args)
        from harbor.environments.base import ExecResult
        return ExecResult(return_code=0)

    async def logs(self):
        pass

    from harbor.environments.docker.docker import DockerEnvironment
    monkeypatch.setattr(DockerEnvironment, "_run_docker_compose_command", command)
    monkeypatch.setattr(DockerEnvironment, "prepare_logs_for_host", logs)
    monkeypatch.setattr(HarborEnvironment, "_assert_owned", logs)
    asyncio.run(env._run_docker_compose_command(["down", "--remove-orphans"]))
    asyncio.run(env.stop(delete=True))
    assert calls == [["stop"]]


def test_startup_failure_never_executes_or_stops_a_conflict(tmp_path, monkeypatch):
    from harbor.environments.docker.docker import DockerEnvironment
    from acp_executor.resources import OwnershipError
    env = environment(tmp_path)
    calls = []

    async def command(self, args, **kwargs):
        calls.append(args)

    monkeypatch.setattr(DockerEnvironment, "_run_docker_compose_command", command)
    asyncio.run(env.stop(delete=True))
    with pytest.raises(OwnershipError):
        asyncio.run(env._run_docker_compose_command(["exec", "main", "true"]))
    assert calls == []


def test_import_path_kwargs_and_mount_boundaries(tmp_path):
    shared = tmp_path / "shared"
    config = EnvironmentConfig(import_path="acp_executor.harbor_environment:HarborEnvironment",
                               kwargs={"acp_owner": owner().as_dict(), "acp_shared": str(shared),
                                       "acp_trial_name": "trial", "keep_containers": True})
    with pytest.raises(ValueError, match="bind mount"):
        EnvironmentFactory.create_environment_from_config(
            config=config, environment_dir=FIXTURE / "environment", environment_name="lifecycle",
            session_id="trial__env", trial_paths=TrialPaths(trial_dir=tmp_path / "outside"),
            task_env_config=TaskEnvironmentConfig(docker_image=IMAGE))


@pytest.mark.parametrize("lost_operation", ["create", "start"])
def test_intent_precedes_rpc_and_response_loss_never_replays(tmp_path, monkeypatch, lost_operation):
    from harbor.environments.base import ExecResult
    from harbor.environments.docker.docker import DockerEnvironment
    import acp_executor.harbor_environment as adapter
    env = environment(tmp_path)
    calls = []

    async def command(self, args, **kwargs):
        operation = args[0]
        calls.append(operation)
        if operation == "start":
            assert args == ["start", "--wait"]
        assert read_json(self.acp_intent)[operation] == "unknown"
        if operation == lost_operation:
            raise RuntimeError("injected unknown response")
        return ExecResult(return_code=0)

    monkeypatch.setattr(DockerEnvironment, "_run_docker_compose_command", command)
    monkeypatch.setattr(adapter, "inventory", lambda *args, **kwargs: [])
    with pytest.raises(RuntimeError, match="unknown response"):
        asyncio.run(env._run_docker_compose_command(["up", "-d", "--wait"]))
    assert read_json(env.acp_intent)[lost_operation] == "unknown"
    with pytest.raises(RuntimeError, match="replay is forbidden"):
        asyncio.run(env._run_docker_compose_command(["up", "-d"]))
    assert calls == (["create"] if lost_operation == "create" else ["create", "start"])

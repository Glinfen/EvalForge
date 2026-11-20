import asyncio
import json
import os
import subprocess
import sys
import threading
import time
from types import SimpleNamespace
from unittest.mock import AsyncMock
from uuid import uuid4

import pytest

from acp_executor import native_tool_container as tools
from acp_executor.evidence import read_json
from acp_executor.identity import Owner
from acp_executor.resources import Docker, DockerError, stopped


def test_create_late_observation_never_reissues(tmp_path, monkeypatch):
    class Lost:
        sends = reads = 0

        def run(self, *args):
            self.sends += 1
            raise DockerError("lost response") from subprocess.TimeoutExpired("docker", 25)

        def inspect(self, kind, name):
            self.reads += 1
            return None if self.reads == 1 else {"Name": name}

    checked = []
    monkeypatch.setattr(tools, "check_resource", lambda *a: checked.append(a[-1]["Name"]))
    d = Lost()
    obj = tools.create_once(
        d,
        None,
        {"names": {"container": "owned"}, "create": "not_requested"},
        tmp_path / "tools.json",
        "container",
        ("create",),
        time.monotonic() + 2,
        threading.Event(),
    )
    assert d.sends == 1 and checked == [obj["Name"]]


@pytest.mark.parametrize("kind", ["volume", "container"])
def test_cancel_after_intent_does_not_leave_an_unsent_create_unresolved(tmp_path, monkeypatch, kind):
    from acp_executor.resources import unresolved

    cancelled = threading.Event()
    persist = tools.atomic_json
    intent = tmp_path / "tools.json"
    plan = {"role": "tools", "names": {"volume": "v", "container": "c"},
            "create": "not_requested", "start": "not_requested"}
    rows = []
    if kind == "container":
        plan.update(create="unknown", creating_kind="volume")
        rows = [{"role": "tools", "kind": "volume", "inspect": {}}]

    def cancel_when_persisted(path, value):
        persist(path, value)
        if value.get("creating_kind") == kind:
            cancelled.set()

    monkeypatch.setattr(tools, "atomic_json", cancel_when_persisted)
    with pytest.raises(tools.ToolSetupError, match="before dispatch"):
        tools.create_once(None, None, plan, intent, kind, ("create",), time.monotonic() + 2, cancelled)

    restored = read_json(intent)
    assert restored == plan and unresolved([restored], rows) == []


@pytest.mark.parametrize(
    "primary,stage", [("ToolCleanupError", "cleanup"), ("ToolSetupError", "preparing")]
)
def test_attributed_missing_reward_and_actual_reward(primary, stage):
    from harbor.models.trial.error_policy import FailureCause
    from acp_executor.grade import verifier_record
    from acp_executor.native import HARBOR_REWARDS

    failure = SimpleNamespace(
        exception_type=primary,
        exception_message="CancelledError",
        policy=SimpleNamespace(cause=next(c for c in FailureCause if c != FailureCause.VERIFIER_FAILED)),
    )
    result = SimpleNamespace(verifier_result=None, exception_info=failure)
    r = verifier_record(result, "native@1", {}, HARBOR_REWARDS)
    assert (r["schema"], r["error_category"], r["error_stage"], r["primary_error"]) == (
        "acp.verifier/3",
        "resource_error",
        stage,
        "CancelledError",
    )
    for reward in (0, 1):
        result.verifier_result = SimpleNamespace(rewards={"reward": reward})
        assert verifier_record(result, "native@1", {}, HARBOR_REWARDS)["rewards"] == {"reward": reward}


@pytest.mark.parametrize("stamp", ["old", "", "0001-01-01T00:00:00Z", None])
def test_previous_start_cannot_release_unconfirmed_writer(tmp_path, monkeypatch, stamp):
    tool = tools.ToolContainer(
        None, {"start": "unknown"}, "c", tmp_path / "intent", "/testbed", time.monotonic() + 0.15
    )
    monkeypatch.setattr(tool, "inspect", lambda docker: {"State": {"StartedAt": stamp}})

    async def run():
        spawn = asyncio.create_task(
            asyncio.sleep(0, result=SimpleNamespace(returncode=0, communicate=AsyncMock()))
        )
        with pytest.raises(tools.ToolCleanupError):
            await tool.settle(spawn, "old")

    asyncio.run(run())
    assert tool.failed and tool.plan["start"] == "unknown"


@pytest.mark.parametrize("confirmed", [True, False])
def test_harbor_calls_verifier_once_only_after_confirmed_timeout(confirmed):
    from pathlib import Path
    from unittest.mock import Mock
    from harbor.models.task.task import Task
    from harbor.trial.errors import AgentTimeoutError
    from harbor.trial.single_step import SingleStepTrial

    trial = SimpleNamespace(
        task=Task(Path(__file__).resolve().parents[2] / "testdata/harbor/lifecycle"),
        result=object(),
        _agent_timeout_sec=1,
        _load_trajectory=None,
        _sync_agent_output=AsyncMock(),
        _record_exception=Mock(),
        _upload_agent_logs=AsyncMock(),
        _collect_artifacts=AsyncMock(),
        _stop_agent_environment=AsyncMock(),
        _run_verifier=AsyncMock(),
    )
    problem = (
        AgentTimeoutError("native timeout") if confirmed else tools.ToolCleanupError("CancelledError")
    )
    trial._run_agent_phase = AsyncMock(side_effect=problem)
    trial._run_agent = lambda: SingleStepTrial._run_agent(trial)
    if confirmed:
        asyncio.run(SingleStepTrial._run(trial))
        trial._record_exception.assert_called_once_with(problem)
        trial._run_verifier.assert_awaited_once()
    else:
        with pytest.raises(tools.ToolCleanupError):
            asyncio.run(SingleStepTrial._run(trial))
        trial._run_verifier.assert_not_awaited()


@pytest.mark.docker
@pytest.mark.skipif(
    sys.platform != "linux" or not os.environ.get("ACP_TOOL_RECOVERY_IMAGE"),
    reason="isolated Linux Docker gate",
)
def test_daemon_created_before_lost_reply_and_cancelled_active_writer(tmp_path, monkeypatch):
    docker = Docker()
    owner = Owner("v031-test", "attempt", uuid4().hex, "a" * 64)
    image = docker.inspect("image", os.environ["ACP_TOOL_RECOVERY_IMAGE"])["Id"]
    project = owner.project("agent")
    names = {"volume": project + "-scratch", "network": project + "-net"}
    main = {
        "role": "agent",
        "names": names,
        "image": image,
        "image_id": image,
        "network_internal": True,
        "nano_cpus": 1000000000,
        "memory_bytes": 256 * 1024 * 1024,
        "pids_limit": 64,
    }
    labels = {**owner.labels("agent"), "com.docker.compose.project": project}
    flags = [arg for k, v in labels.items() for arg in ("--label", k + "=" + v)]
    docker.run("volume", "create", *flags, names["volume"])
    container = owner.project("tools") + "-main"

    def remove(kind, name):
        obj = docker.inspect(kind, name)
        if obj:
            labels = obj["Config"]["Labels"] if kind == "container" else obj["Labels"]
            assert labels["acp.owner_id"] == owner.owner_id
            docker.run(kind, "rm", *(["-f"] if kind == "container" else []), name)

    try:
        docker.run("network", "create", "--internal", *flags, names["network"])
        env = SimpleNamespace(
            acp_owner=owner,
            acp_plan=main,
            acp_policy={"workspace": "/testbed"},
            acp_agent_user="0",
            acp_shared=tmp_path,
        )
        sends = []
        original = Docker.run

        def lose_reply(self, *args):
            data = original(self, *args)
            if args[0] == "create":
                sends.append(args)
                raise DockerError("response lost") from subprocess.TimeoutExpired("docker", 25)
            return data

        monkeypatch.setattr(Docker, "run", lose_reply)
        tool = tools.create_tool_container(
            env, time.monotonic() + 45, threading.Event(), time.monotonic() + 90
        )
        assert len(sends) == 1 and read_json(tool.intent)["create"] == "completed"

        async def run():
            ready = asyncio.Event()

            class Writer:
                def write(self, data):
                    if b"started" in data:
                        ready.set()

                async def drain(self):
                    pass

            cmd = json.dumps(
                {
                    "argv": ["/bin/sh", "-c", "echo started; sleep 25; touch late-write"],
                    "cwd": "/testbed",
                    "timeout": 35,
                }
            ).encode()
            job = asyncio.create_task(tool.run(cmd, asyncio.StreamReader(), Writer()))
            await asyncio.wait_for(ready.wait(), 15)
            job.cancel()
            with pytest.raises(asyncio.CancelledError):
                await job
            assert (
                not tool.failed
                and stopped(tool.inspect())
                and read_json(tool.intent)["start"] == "completed"
            )

        asyncio.run(run())
    finally:
        remove("container", container)
        remove("volume", owner.project("tools") + "-scratch")
        remove("network", names["network"])
        remove("volume", names["volume"])

"""No-daemon watchdog regressions with validated, independent child resources."""
import copy
from datetime import datetime, timedelta, timezone
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
from types import SimpleNamespace

import pytest

from acp_executor import main, resources
from acp_executor.control import observe, stop_children
from acp_executor.evidence import atomic_json, read_json
from acp_executor.identity import Owner


def child_fixture(root, source_kind="fake"):
    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    image = "sha256:" + "c" * 64
    real = source_kind == "real"
    cpus, memory, pids = (1_000_000_000, 2_147_483_648, 256) if real else (500_000_000, 268_435_456, 64)
    request = {"run": {"snapshot": {"source_kind": source_kind, "config": {"network": real},
                                    "case": {"environment_image": image}}}}
    objects, commands = {}, []
    atomic_json(root / "input/owner.json", owner.as_dict())
    for role in ("agent", "verifier"):
        project = owner.project(role)
        names = {"container": project + "-main", "network": project + "-net", "volume": project + "-scratch"}
        labels = {**owner.labels(role), "com.docker.compose.project": project, "com.docker.compose.service": "main"}
        plan = {"owner": owner.as_dict(), "role": role, "project": project, "names": names,
                "image": image, "image_id": image, "mounts": [], "nano_cpus": cpus,
                "memory_bytes": memory, "pids_limit": pids, "network_internal": not (real and role == "agent"),
                "create": "completed", "start": "completed"}
        atomic_json(root / "shared/intents" / f"{role}.json", plan)
        objects[("container", names["container"])] = {
            "Name": "/" + names["container"], "Id": role + "-id", "Image": image, "Mounts": [],
            "Config": {"User": "10001:10001", "Labels": labels},
            "HostConfig": {"Privileged": False, "NanoCpus": cpus, "Memory": memory,
                           "PidsLimit": pids, "NetworkMode": names["network"]},
            "NetworkSettings": {"Networks": {names["network"]: {}}},
            "State": {"Status": "running", "Running": True, "Paused": False, "StartedAt": "2026-11-08T00:00:00Z"},
        }
        objects[("network", names["network"])] = {"Name": names["network"], "Id": role + "-net-id", "Labels": labels, "Internal": plan["network_internal"]}
        objects[("volume", names["volume"])] = {"Name": names["volume"], "Labels": labels}

    class ChildDocker:
        before_stop = lambda self: None

        def listed(self, kind, labels):
            return [obj.get("Id", obj["Name"]) for (k, _), obj in objects.items()
                    if k == kind and all((obj.get("Config", {}).get("Labels") if k == "container" else obj["Labels"]).get(key) == value for key, value in labels.items())]

        def inspect(self, kind, name):
            return next((copy.deepcopy(obj) for (k, n), obj in objects.items()
                         if k == kind and name in (n, obj.get("Id"))), None)

        def run(self, *args):
            self.before_stop()
            commands.append(args)
            assert args[0] == "stop"
            obj = next(obj for (k, _), obj in objects.items() if k == "container" and obj["Id"] == args[-1])
            obj["State"].update(Status="exited", Running=False)

    return owner, request, ChildDocker(), objects, commands


def live_fixture(root):
    owner, request, docker, objects, commands = child_fixture(root, "real")
    name = owner.project("supervisor")
    plan = read_json(root / "shared/intents/agent.json")
    plan.update(role="supervisor", project=name, names={"container": name})
    atomic_json(root / "control/supervisor.json", plan)
    creator = copy.deepcopy(objects[("container", owner.project("agent") + "-main")])
    creator.update(Name="/" + name, Id="supervisor-id")
    creator["Config"]["Labels"] = owner.labels("supervisor")
    objects[("container", name)] = creator
    return owner, request, docker, objects, commands


@pytest.mark.parametrize("late_intent", [True, False], ids=["intent-after-snapshot", "endpoint-after-container-list"])
def test_live_verifier_start_during_observation(tmp_path, late_intent):
    owner, request, docker, objects, commands = live_fixture(tmp_path)
    project = owner.project("verifier")
    path = tmp_path / "shared/intents/verifier.json"
    plan = read_json(path)
    if late_intent:
        path.unlink()
    container = objects.pop(("container", project + "-main"))
    objects[("network", project + "-net")]["Containers"] = {"verifier-id": {}}
    original = docker.listed

    def listed(kind, labels):
        if kind == "network" and ("container", project + "-main") not in objects:
            if late_intent:
                atomic_json(path, plan)
            objects[("container", project + "-main")] = container
        return original(kind, labels)

    docker.listed = listed
    result = observe(request, tmp_path, owner, docker)
    assert result["state"] == "running" and len(result["resources"]) == 7 and not result["unresolved"]
    assert not commands and not (tmp_path / "control/stop.json").exists()


def test_live_conflict_requires_the_same_foreign_endpoint_twice(tmp_path):
    owner, request, docker, objects, commands = live_fixture(tmp_path)
    network = objects[("network", owner.project("verifier") + "-net")]
    network["Containers"] = {"foreign-id": {}}
    original = docker.inspect
    checks = []

    def inspect(kind, name):
        if name == "foreign-id":
            checks.append(name)
            return {"Id": name, "Config": {"Labels": {}}}
        return original(kind, name)

    docker.inspect = inspect
    result = observe(request, tmp_path, owner, docker)
    assert result == {"state": "cleanup_required", "resources": [], "unresolved": ["network_contains_a_foreign_endpoint"]}
    assert len(checks) == 2 and not commands


def test_live_docker_failure_only_defers_observation(tmp_path):
    owner, request, docker, _, commands = live_fixture(tmp_path)
    def unavailable(*args):
        raise resources.DockerError("untrusted daemon detail")
    docker.listed = unavailable
    result = observe(request, tmp_path, owner, docker)
    assert result["state"] == "inspection_pending" and result["unresolved"] == ["docker_inspection_unavailable"]
    assert "untrusted" not in (tmp_path / "evidence/last-inspection-error.json").read_text()
    assert not commands and not (tmp_path / "control/stop.json").exists()


def test_changing_endpoint_on_both_passes_is_deferred(tmp_path):
    owner, request, docker, objects, commands = live_fixture(tmp_path)
    network = objects[("network", owner.project("verifier") + "-net")]
    network["Containers"] = {"departed-endpoint": {}}
    result = observe(request, tmp_path, owner, docker)
    assert result == {"state": "inspection_pending", "resources": [], "unresolved": ["inventory_changed"]}
    assert read_json(tmp_path / "evidence/last-inspection-error.json")["phase"] == "docker_inventory"
    assert not commands and not (tmp_path / "control/stop.json").exists()


def test_stable_invalid_intent_is_reported_without_mutation(tmp_path):
    owner, request, docker, _, commands = live_fixture(tmp_path)
    path = tmp_path / "shared/intents/verifier.json"
    plan = read_json(path)
    plan["image"] = "sha256:" + "d" * 64
    atomic_json(path, plan)
    result = observe(request, tmp_path, owner, docker)
    assert result["state"] == "cleanup_required" and result["unresolved"] == ["unexpected_child_image"]
    assert read_json(tmp_path / "evidence/last-inspection-error.json")["phase"] == "intent_read"
    assert not commands


@pytest.mark.parametrize("exit_code", [None, 0, 7, -9], ids=["timeout", "success", "failure", "signal"])
@pytest.mark.parametrize("source_kind", ["fake", "real"])
def test_watchdog_stops_children_after_trial_exit_without_control_mount(tmp_path, monkeypatch, exit_code, source_kind):
    owner, request, docker, objects, commands = child_fixture(tmp_path, source_kind)
    run = SimpleNamespace(input_sha256=owner.input_sha256, owner=SimpleNamespace(kind=owner.owner_kind, id=owner.owner_id),
                          model_dump=lambda **kwargs: request["run"])
    launch = SimpleNamespace(deadline=(datetime.now(timezone.utc) + timedelta(seconds=.1 if exit_code is None else 60)).isoformat())
    monkeypatch.setattr(main, "inputs", lambda root: (run, launch))
    child = SimpleNamespace(pid=12345, returncode=exit_code)
    child.poll = lambda: child.returncode
    child.wait = lambda **kwargs: setattr(child, "returncode", -15 if child.returncode is None else child.returncode)
    monkeypatch.setattr(main.subprocess, "Popen", lambda *args, **kwargs: child)
    signals = []
    monkeypatch.setattr(main.signal, "SIGKILL", 9, raising=False)  # Windows runs use the fake process only.
    monkeypatch.setattr(main.os, "killpg", lambda pid, sig: signals.append(sig), raising=False)

    def factory(*, deadline):
        assert 0 < deadline - time.monotonic() <= main.WATCHDOG_CLEANUP_SECONDS
        return docker

    def creator_exited():
        assert child.returncode is not None
        assert signals == [signal.SIGTERM, signal.SIGKILL]
        assert (tmp_path / "shared/watchdog-stop.json").exists()

    docker.before_stop = creator_exited
    monkeypatch.setattr(main, "Docker", factory)
    original = {p: p.read_bytes() for p in (tmp_path / "shared/intents").glob("*.json")}
    published = tmp_path / "shared/result.json"
    published.write_bytes(b'{"published":"unchanged"}\n')
    original[published] = published.read_bytes()
    assert main.supervise(tmp_path) == (124 if exit_code is None else exit_code)
    assert {cmd[-1] for cmd in commands} == {"agent-id", "verifier-id"}
    assert all(not obj["State"]["Running"] for (kind, _), obj in objects.items() if kind == "container")
    assert read_json(tmp_path / "shared/watchdog-cleanup.json")["state"] == "children_stopped"
    assert read_json(tmp_path / "shared/watchdog-stop.json")["reason"] == ("timeout" if exit_code is None else "trial_exited")
    assert not (tmp_path / "control").exists()
    assert all(path.read_bytes() == raw for path, raw in original.items())


@pytest.mark.skipif(sys.platform != "linux", reason="real process group semantics require Linux")
def test_trial_exit_still_kills_surviving_process_group(tmp_path):
    marker = tmp_path / "descendant.pid"
    script = """
import os, signal, sys, time
from pathlib import Path
marker = Path(sys.argv[1])
if os.fork() == 0:
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    marker.write_text(str(os.getpid()))
    time.sleep(60)
else:
    while not marker.exists():
        time.sleep(.01)
    os._exit(7)
"""
    leader = subprocess.Popen([sys.executable, "-c", script, str(marker)], start_new_session=True)
    descendant = None
    try:
        assert leader.wait(timeout=5) == 7
        descendant = int(marker.read_text())
        os.kill(descendant, 0)
        main.terminate_trial(leader)
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            try:
                state = Path(f"/proc/{descendant}/stat").read_text().split(")", 1)[1].split()[0]
            except FileNotFoundError:
                break
            if state in {"Z", "X"}:
                break
            time.sleep(.01)
        else:
            pytest.fail("trial descendant survived the group stop")
        assert leader.returncode == 7
    finally:
        try:
            os.killpg(leader.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        leader.wait(timeout=2)
        if descendant is not None:
            try:
                os.waitpid(descendant, 0)  # Reap when pytest is PID 1 in its test container.
            except ChildProcessError:
                pass


@pytest.mark.parametrize("fault", ["foreign_owner", "unknown_create", "daemon_error"])
def test_watchdog_preserves_uncertainty_and_stops_other_valid_role(tmp_path, fault):
    owner, request, docker, objects, commands = child_fixture(tmp_path)
    if fault == "foreign_owner":
        objects[("container", owner.project("agent") + "-main")]["Config"]["Labels"]["acp.owner_id"] = "d" * 32
    elif fault == "unknown_create":
        path = tmp_path / "shared/intents/agent.json"
        plan = read_json(path)
        plan.update(create="unknown", start="not_requested")
        atomic_json(path, plan)
        for key in list(objects):
            if owner.project("agent") in key[1]:
                del objects[key]
    else:
        inspect = docker.inspect

        def unavailable(kind, name):
            if "agent" in name:
                raise resources.DockerError("daemon query unavailable")
            return inspect(kind, name)

        docker.inspect = unavailable
    result = stop_children(request, tmp_path, owner, docker)
    assert result["state"] == "cleanup_required"
    assert [cmd[-1] for cmd in commands] == ["verifier-id"]
    if fault == "unknown_create":
        assert result["unresolved"] == ["agent.create"]
        assert read_json(tmp_path / "shared/intents/agent.json")["create"] == "unknown"


def test_watchdog_docker_calls_share_one_cleanup_deadline(monkeypatch):
    clock, timeouts = [10.0], []
    monkeypatch.setattr(resources.time, "monotonic", lambda: clock[0])

    def run(*args, **kwargs):
        timeouts.append(kwargs["timeout"])
        return SimpleNamespace(returncode=0, stdout="", stderr="")

    monkeypatch.setattr(resources.subprocess, "run", run)
    docker = resources.Docker(deadline=40.0)
    docker.run("container", "ls")
    clock[0] = 39.5
    docker.run("container", "ls")
    clock[0] = 40.0
    with pytest.raises(resources.DockerError, match="deadline"):
        docker.run("container", "ls")
    assert timeouts == [25, 0.5]

"""Explicit server-only evidence. Skipped tests are NOT a passed B1 gate."""

import json
import os
from pathlib import Path
import subprocess
import sys
import time
import uuid

import pytest

from acp_executor.evidence import atomic_json, read_json
from acp_executor.identity import Owner, fixed_image
from acp_executor.probe import finish, launch, prepare
from acp_executor.resources import Docker, inventory, load_plans

pytestmark = [pytest.mark.docker, pytest.mark.skipif(
    sys.platform != "linux" or os.environ.get("ACP_HARBOR_TESTS") != "1" or os.environ.get("ACP_DOCKER_TESTS") != "1",
    reason="requires explicitly enabled isolated Linux/server Docker verification")]
FIXTURE = Path(__file__).resolve().parents[2] / "testdata" / "harbor" / "lifecycle"


def await_fact(predicate, message, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.05)  # Poll an observed fact, not a substitute for a barrier.
    pytest.fail(message)


def identity(root):
    return Owner(**read_json(root / "input" / "probe.json")["owner"])


def wait_barrier(root, point):
    await_fact(lambda: (root / "shared" / "barriers" / f"{point}.reached.json").exists(),
               f"barrier {point} not reached; evidence: {root}")


def release(root, point):
    atomic_json(root / "shared" / "barriers" / f"{point}.release.json", {"release": point})
    # The supervisor UID must be able to read a host-created release.
    os.chmod(root / "shared" / "barriers" / f"{point}.release.json", 0o644)


def one_start(root, expected=1):
    path = root / "shared" / "timeline" / "agent.jsonl"
    events = [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []
    assert sum(e["event"] == "agent_started" for e in events) == expected
    assert sum(e["event"] == "start_completed" for e in events) <= 1


@pytest.fixture
def runs():
    image = fixed_image(os.environ["ACP_TEST_EXECUTOR_IMAGE"])
    parent = Path(os.environ["ACP_HARBOR_EVIDENCE_ROOT"])
    assert parent.is_dir() and parent.is_absolute() and parent.resolve() == parent
    assert parent.is_relative_to(Path("/data/agent-control-plane")), "use this project's isolated /data directory"
    docker = Docker()
    assert docker.run("info", "--format", "{{.OSType}}") == "linux"
    assert docker.inspect("image", image) is not None
    roots = []

    def new(point=None, socket_path=Path("/var/run/docker.sock")):
        root = prepare(parent, FIXTURE, image, point=point, docker_socket=socket_path)
        roots.append(root)
        return root

    yield new, docker, parent
    errors = []
    for root in roots:
        # Teardown never uses prune, foreign IDs, or force removal of unknowns.
        try:
            outcome = finish(root, docker, remove=True)
            if outcome["state"] != "stopped":
                errors.append(str(root))
        except Exception as exc:
            errors.append(f"{root}: {exc}")
    assert not errors, "cleanup remains unconfirmed; retain evidence and inspect: " + "; ".join(errors)


def test_normal_trial(runs):
    new, docker, _ = runs
    root = new()
    assert launch(root, docker) == "started"
    await_fact(lambda: (root / "shared" / "result.json").exists(), "single trial did not publish")
    outcome = finish(root, docker)
    assert outcome["state"] == "stopped"
    result = outcome["result"]
    assert result["collection"] == "complete" and result["trial"]["exception_info"] is None
    assert result["trial"]["verifier_result"]["rewards"] == {"reward": 1.0}
    one_start(root)
    plans = load_plans(root)
    assert {p["role"] for p in plans} == {"supervisor", "agent", "verifier"}
    # Child networks and named volumes must still exist with keep_containers.
    rows = inventory(docker, identity(root), plans)
    assert len(rows) == 7
    assert all(r["inspect"]["State"]["Status"] == "exited" for r in rows if r["kind"] == "container")


def test_worker_lost_adopts_without_restart(runs):
    new, docker, _ = runs
    root = new("agent.running")
    # The killed process is the DB-free controller surrogate; TASK-06 repeats
    # this with the real River worker and persisted business state.
    code = "import sys,time; from pathlib import Path; from acp_executor.probe import launch; from acp_executor.resources import Docker; launch(Path(sys.argv[1]), Docker()); time.sleep(150)"
    worker = subprocess.Popen([sys.executable, "-c", code, str(root)])
    try:
        wait_barrier(root, "agent.running")
        worker.kill()
        worker.wait(timeout=10)
        assert launch(root, docker) == "adopt"
        release(root, "agent.running")
        await_fact(lambda: (root / "shared" / "result.json").exists(), "adopted trial did not finish")
        assert finish(root, docker)["result"]["collection"] == "complete"
        one_start(root)
    finally:
        if worker.poll() is None:
            worker.kill()
            worker.wait(timeout=10)


@pytest.mark.parametrize("point,starts,complete", [
    ("agent.running", 1, False),
    ("supervisor.published", 1, True),
    ("verifier.create_response", 1, False),
    ("agent.start_response", 0, False),
])
def test_supervisor_kill_and_lost_responses(runs, point, starts, complete):
    new, docker, _ = runs
    root = new(point)
    launch(root, docker)
    wait_barrier(root, point)
    original = (root / "shared" / "result.json").read_bytes() if complete else None
    docker.run("kill", identity(root).project("supervisor"))
    outcome = finish(root, docker)
    assert outcome["state"] == "stopped"
    assert (outcome["result"]["collection"] == "complete") == complete
    if complete:
        assert (root / "shared" / "result.json").read_bytes() == original
    one_start(root, starts)
    with pytest.raises(RuntimeError, match="sealed"):
        launch(root, docker)


def test_cancel_during_verifier_create(runs):
    new, docker, _ = runs
    root = new("verifier.before_create")
    launch(root, docker)
    wait_barrier(root, "verifier.before_create")
    assert finish(root, docker)["state"] == "stopped"
    assert docker.inspect("container", identity(root).project("verifier") + "-main") is None
    one_start(root)


def test_delayed_create_stays_active_until_observed(runs):
    from docker_proxy import DelayedCreateProxy
    new, docker, parent = runs
    proxy_evidence = parent / ("proxy-" + uuid.uuid4().hex)
    proxy_evidence.mkdir()
    # Must be visible at the same path to both the harness and host daemon.
    # Keep the name short enough for the Unix socket path limit.
    socket_path = parent / ("p-" + uuid.uuid4().hex[:12] + ".sock")
    with DelayedCreateProxy(socket_path, proxy_evidence) as proxy:
        root = new(socket_path=socket_path)
        proxy.target = identity(root).project("verifier") + "-main"
        launch(root, docker)
        assert proxy.reached.wait(90), f"create not accepted: {root}; proxy: {proxy.error}"
        first = finish(root, docker)
        assert first["state"] == "cleanup_required" and "verifier.create" in first["unresolved"]
        assert docker.inspect("container", proxy.target) is None
        # A second empty container observation is still not a stop proof.
        assert finish(root, docker)["state"] == "cleanup_required"
        proxy.release.set()
        assert proxy.completed.wait(30) and not proxy.error
        await_fact(lambda: docker.inspect("container", proxy.target) is not None, "late resource not visible")
        assert finish(root, docker)["state"] == "stopped"
        one_start(root)


def test_docker_unavailable_keeps_active(runs):
    new, docker, parent = runs
    root = new("agent.running")
    launch(root, docker)
    wait_barrier(root, "agent.running")
    outcome = finish(root, Docker("unix://" + str(parent / "nonexistent.sock")))
    assert outcome["state"] == "cleanup_required"
    assert docker.inspect("container", identity(root).project("supervisor"))["State"]["Running"]
    assert finish(root, docker)["state"] == "stopped"


def test_no_cross_owner_cleanup(runs):
    new, docker, _ = runs
    first, foreign = new("agent.running"), new("agent.running")
    launch(first, docker)
    launch(foreign, docker)
    wait_barrier(first, "agent.running")
    wait_barrier(foreign, "agent.running")
    before = inventory(docker, identity(foreign), load_plans(foreign))
    assert finish(first, docker)["state"] == "stopped"
    after = inventory(docker, identity(foreign), load_plans(foreign))
    assert {r["inspect"].get("Id", r["inspect"]["Name"]) for r in before} == {
        r["inspect"].get("Id", r["inspect"]["Name"]) for r in after}
    assert all(r["inspect"]["State"]["Running"] for r in after if r["kind"] == "container")
    atomic_json(first / "evidence" / "foreign-owner-before.json", before)
    atomic_json(first / "evidence" / "foreign-owner-after.json", after)

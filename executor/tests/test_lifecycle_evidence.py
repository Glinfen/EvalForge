import copy
import pytest

from acp_executor.evidence import atomic_json, claim, digest
from acp_executor.identity import Owner
from acp_executor.resources import Docker, DockerError, OwnershipError, check_resource, cleanup, inventory, load_plans, resolve_observed, unresolved
from acp_executor.supervisor import file_manifest, recover_result


def test_duplicate_launch_is_irreversible(tmp_path):
    path = tmp_path / "launch.json"
    claim(path, {"owner": "one"})
    before = path.read_bytes()
    with pytest.raises(FileExistsError):
        claim(path, {"owner": "two"})
    assert path.read_bytes() == before


@pytest.mark.parametrize("message,missing", [
    ("Error response from daemon: network owned-net not found", True),
    ("Cannot connect to Docker: network owned-net not found", False),
])
def test_docker_network_absence_is_not_daemon_failure(monkeypatch, message, missing):
    docker = Docker()

    def fail(*args):
        raise DockerError(message)

    monkeypatch.setattr(docker, "run", fail)
    if missing:
        assert docker.inspect("network", "owned-net") is None
    else:
        with pytest.raises(DockerError):
            docker.inspect("network", "owned-net")


def test_pending_create_cannot_be_resolved_by_empty_or_partial_inventory():
    plan = {"role": "verifier", "names": {"container": "c", "network": "n", "volume": "v"},
            "create": "unknown", "start": "not_requested"}
    for _ in range(3):
        assert unresolved([plan], []) == ["verifier.create"]
    rows = [{"kind": "network", "role": "verifier", "inspect": {}}]
    assert unresolved([plan], rows) == ["verifier.create"]
    rows += [{"kind": k, "role": "verifier", "inspect": {}} for k in ("container", "volume")]
    assert unresolved([plan], rows) == []


def test_inventory_deduplicates_short_and_full_network_ids():
    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    plan = {"role": "agent", "names": {"network": "owned-net"}}
    obj = {"Id": "c" * 64, "Name": "owned-net", "Internal": True,
           "Labels": {**owner.labels("agent"), "com.docker.compose.project": owner.project("agent")}}

    class ListedDocker:
        def listed(self, kind, labels):
            return ["c" * 12] if kind == "network" else []

        def inspect(self, kind, name):
            return obj

    assert inventory(ListedDocker(), owner, [plan]) == [{"kind": "network", "role": "agent", "inspect": obj}]


def test_start_response_requires_positive_start_evidence():
    plan = {"role": "agent", "names": {"container": "c"}, "create": "completed", "start": "unknown"}
    obj = {"State": {"StartedAt": "0001-01-01T00:00:00Z"}}
    rows = [{"kind": "container", "role": "agent", "inspect": obj}]
    assert unresolved([plan], rows) == ["agent.start"]
    obj["State"]["StartedAt"] = "2026-11-06T00:00:00Z"
    assert unresolved([plan], rows) == []


def test_restarted_tool_needs_a_new_daemon_start_observation():
    previous = "2026-11-17T01:02:03Z"
    plan = {"role": "tools", "create": "completed", "start": "unknown", "previous_start": previous}
    state = {"StartedAt": previous}
    rows = [{"kind": "container", "role": "tools", "inspect": {"State": state}}]
    assert unresolved([plan], rows) == ["tools.start"]
    state["StartedAt"] = "2026-11-17T01:03:04Z"
    assert unresolved([plan], rows) == []


def test_valid_result_survives_dead_supervisor_and_rejects_mutation(tmp_path):
    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    (tmp_path / "harbor").mkdir()
    (tmp_path / "harbor" / "artifact.txt").write_text("completed")
    result = {"owner": owner.as_dict(), "collection": "complete", "manifest": file_manifest(tmp_path / "harbor")}
    atomic_json(tmp_path / "result.json", {**result, "result_hash": digest(result)})
    before = (tmp_path / "result.json").read_bytes()
    assert recover_result(tmp_path, owner)["collection"] == "complete"
    assert (tmp_path / "result.json").read_bytes() == before
    (tmp_path / "harbor" / "artifact.txt").write_text("changed")
    with pytest.raises(ValueError, match="integrity"):
        recover_result(tmp_path, owner)


def test_missing_result_has_explicit_loss_or_partial(tmp_path):
    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    assert recover_result(tmp_path, owner)["collection"] == "lost"
    (tmp_path / "harbor").mkdir()
    (tmp_path / "harbor" / "partial.log").touch()
    assert recover_result(tmp_path, owner)["collection"] == "partial"


def test_daemon_unreachable_preserves_stop_seal_and_active_state(tmp_path):
    class OfflineDocker:
        def inspect(self, *args):
            raise DockerError("unreachable test daemon")

        def listed(self, *args):
            raise DockerError("unreachable test daemon")

    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    atomic_json(tmp_path / "control" / "supervisor.json", {"role": "supervisor", "names": {"container": "supervisor"}})
    result = cleanup(tmp_path, OfflineDocker(), owner)
    assert result["state"] == "cleanup_required"
    assert (tmp_path / "control" / "stop.json").exists()


def test_cleanup_does_not_release_unknown_creator_on_repeated_empty_scans(tmp_path, monkeypatch):
    import acp_executor.resources as resources

    class EmptyDocker:
        def inspect(self, *args):
            return None

    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    atomic_json(tmp_path / "control" / "supervisor.json", {
        "role": "supervisor", "names": {"container": "supervisor"},
        "create": "unknown", "start": "not_requested"})
    monkeypatch.setattr(resources, "inventory", lambda *args: [])
    for _ in range(2):
        result = cleanup(tmp_path, EmptyDocker(), owner)
        assert result == {"state": "cleanup_required", "unresolved": ["supervisor.create"]}
    assert len(list((tmp_path / "evidence" / "scans").glob("*/cleanup.json"))) == 2


def test_positive_resolution_survives_removal_without_rewriting_intent(tmp_path):
    plan = {"role": "supervisor", "names": {"container": "supervisor"},
            "create": "unknown", "start": "unknown"}
    path = tmp_path / "control" / "supervisor.json"
    atomic_json(path, plan)
    original = path.read_bytes()
    rows = [{"role": "supervisor", "kind": "container", "inspect": {
        "Id": "verified-id", "State": {"StartedAt": "0001-01-01T00:00:00Z"}}}]
    resolve_observed(tmp_path, load_plans(tmp_path), rows)
    assert unresolved(load_plans(tmp_path), []) == ["supervisor.start"]
    rows[0]["inspect"]["State"]["StartedAt"] = "2026-11-06T00:00:00Z"
    resolve_observed(tmp_path, load_plans(tmp_path), rows)
    assert unresolved(load_plans(tmp_path), []) == []
    assert path.read_bytes() == original
    atomic_json(path, {**plan, "names": {"container": "changed"}})
    with pytest.raises(OwnershipError, match="intent changed"):
        load_plans(tmp_path)


@pytest.mark.parametrize("mutation", ["owner", "image", "mount", "limit", "foreign-network"])
def test_resource_validation_before_any_mutation(mutation):
    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    plan = {"role": "agent", "names": {"container": "agent", "network": "net"},
            "image_id": "sha256:" + "d" * 64, "mounts": [],
            "nano_cpus": 500_000_000, "memory_bytes": 268_435_456, "pids_limit": 64}
    obj = {"Name": "/agent", "Image": plan["image_id"], "Mounts": [],
           "Config": {"User": "10001:10001", "Labels": {**owner.labels("agent"),
                      "com.docker.compose.project": owner.project("agent"), "com.docker.compose.service": "main"}},
           "HostConfig": {"Privileged": False, "NanoCpus": 500_000_000, "Memory": 268_435_456,
                          "PidsLimit": 64, "NetworkMode": "net"}, "NetworkSettings": {"Networks": {"net": {}}}}
    check_resource(owner, plan, "container", obj)
    broken = copy.deepcopy(obj)
    if mutation == "owner":
        broken["Config"]["Labels"]["acp.owner_id"] = "e" * 32
    elif mutation == "image":
        broken["Image"] = "another"
    elif mutation == "mount":
        broken["Mounts"] = [{"Type": "bind", "Source": "/var/run/docker.sock", "Destination": "/sock", "RW": True}]
    elif mutation == "limit":
        broken["HostConfig"]["Memory"] = 0
    else:
        broken["NetworkSettings"]["Networks"]["foreign"] = {}
    with pytest.raises(OwnershipError):
        check_resource(owner, plan, "container", broken)

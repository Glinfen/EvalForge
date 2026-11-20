"""Exact-identity inspection and conservative cleanup for the lifecycle probe.

This is not a replacement for the Go reconciler. TASK-06 must use the same
facts under its database control lock before committing any business terminal.
"""

import json
import os
import subprocess
import time
import uuid
from pathlib import Path

from acp_executor.evidence import atomic_json, digest, event, read_json
from acp_executor.identity import Owner


class DockerError(RuntimeError):
    pass


class DockerNotSent(DockerError):
    """The CLI was not invoked, so there can be no late daemon request."""


class InventoryChanged(DockerError):
    """A resource appeared or disappeared between two reads."""


class OwnershipError(RuntimeError):
    resource = None


class Docker:
    def __init__(self, host: str | None = None, *, deadline: float | None = None, credentials=None):
        self.host = host
        self.deadline = deadline
        self.credentials = credentials or {}

    def run(self, *args: str) -> str:
        env = {k: v for k, v in os.environ.items()
               if k in {"PATH", "HOME", "SYSTEMROOT", "TEMP", "TMP"}}
        env.update(self.credentials)
        command = ["docker"]
        if self.host:
            command += ["--host", self.host]
        timeout = 25 if self.deadline is None else min(25, self.deadline - time.monotonic())
        if timeout <= 0:
            raise DockerNotSent("Docker cleanup deadline expired")
        try:
            result = subprocess.run(command + list(args), env=env, text=True,
                                    capture_output=True, timeout=timeout)
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise DockerError("Docker unavailable or response unknown") from exc
        if result.returncode:
            raise DockerError(result.stderr.strip())
        return result.stdout.strip()

    def inspect(self, kind: str, name: str) -> dict | None:
        try:
            result = json.loads(self.run(kind, "inspect", name))[0]
            if kind == "container":
                # Inspect evidence is persisted. No environment values belong
                # in that evidence, even for the trusted supervisor.
                result["Config"]["Env"] = [v.split("=", 1)[0] + "=[redacted]" for v in result["Config"].get("Env", [])]
            return result
        except DockerError as exc:
            message = str(exc).lower()
            if any(s in message for s in ("no such object", "no such container",
                                          "no such network", "no such volume", "no such image")) or (
                    kind == "network" and message == f"error response from daemon: network {name} not found".lower()):
                return None
            raise

    def listed(self, kind: str, labels: dict[str, str]) -> list[str]:
        args = [kind, "ls", "--quiet"]
        if kind == "container":
            args += ["--all", "--no-trunc"]
        elif kind == "network":
            args += ["--no-trunc"]
        for key, value in labels.items():
            args += ["--filter", f"label={key}={value}"]
        return self.run(*args).splitlines()


def resource_name(plan: dict, kind: str) -> str:
    return plan["names"][kind]


def check_resource(owner: Owner, plan: dict, kind: str, resource: dict) -> None:
    labels = (resource.get("Config", {}).get("Labels") if kind == "container"
              else resource.get("Labels")) or {}
    role = plan["role"]
    if any(labels.get(k) != v for k, v in owner.labels(role).items()):
        raise OwnershipError("resource ownership mismatch")
    if resource.get("Name", "").lstrip("/") != resource_name(plan, kind):
        raise OwnershipError("resource name mismatch")
    if role in {"agent", "verifier"}:
        if labels.get("com.docker.compose.project") != owner.project(role):
            raise OwnershipError("compose project mismatch")
        if kind == "container" and labels.get("com.docker.compose.service") != "main":
            raise OwnershipError("unexpected compose service")
    if kind == "container":
        if resource["Image"] != plan["image_id"]:
            raise OwnershipError("resource image mismatch")
        actual = {m["Destination"]: (m["Type"], m.get("Name") if m["Type"] == "volume"
                                     else m["Source"], m["RW"])
                  for m in resource["Mounts"] if m["Type"] in {"bind", "volume"}}
        expected = {m["target"]: (m["type"], m["source"], not m.get("read_only", False))
                    for m in plan["mounts"]}
        if actual != expected:
            raise OwnershipError("resource mounts mismatch")
        config = resource["HostConfig"]
        expected_user = plan.get("user", "10001:10001")
        if (resource["Config"]["User"] != expected_user or config["Privileged"]
                or config["NanoCpus"] != plan["nano_cpus"]
                or config["Memory"] != plan["memory_bytes"]
                or (plan["pids_limit"] is not None and config["PidsLimit"] != plan["pids_limit"])):
            raise OwnershipError("resource user or independent limits mismatch")
        if role == "tools":
            from acp_executor.native_tool_container import ARGUMENTS, ENTRYPOINT
            guest = resource["Config"]
            network = plan.get("task_network", "none")
            attached = set(resource["NetworkSettings"]["Networks"])
            if (config["NetworkMode"] != network or attached - {network} or (resource["State"]["Running"] and not attached)
                    or not config["ReadonlyRootfs"] or config.get("CapDrop") != ["ALL"] or config.get("CapAdd")
                    or config.get("PidMode") or config.get("IpcMode") not in {"private", ""}
                    or config.get("Devices") or config.get("DeviceRequests") or config.get("PortBindings")
                    or config.get("VolumesFrom") or config.get("Binds") or config.get("Tmpfs")
                    or len(actual) != len(resource["Mounts"]) or config.get("MemorySwap") != plan["memory_bytes"]
                    or config.get("RestartPolicy", {}).get("Name") not in {"no", ""}
                    or not config.get("Init") or config.get("SecurityOpt") != ["no-new-privileges:true"]
                    or guest["Entrypoint"] != [ENTRYPOINT] or guest["Cmd"] != ARGUMENTS
                    or guest["WorkingDir"] != plan["mounts"][0]["target"]):
                raise OwnershipError("native command isolation differs")
        if role in {"agent", "verifier"}:
            if config["NetworkMode"] in {"host", "container"}:
                raise OwnershipError("unexpected network mode")
            networks = resource["NetworkSettings"]["Networks"]
            detach = plan.get("verifier_disconnect")
            attached = set(networks) == {plan["names"]["network"]}
            if not ((attached and detach != "confirmed") or (not networks and detach in {"requested", "confirmed"})):
                raise OwnershipError("unexpected child network")
    if kind == "network" and resource.get("Internal") != plan.get("network_internal", True):
        raise OwnershipError("network policy differs from frozen role")
    if kind == "network" and plan.get("subnet"):
        networks = resource.get("IPAM", {}).get("Config") or []
        if [row.get("Subnet") for row in networks] != [plan["subnet"]]:
            raise OwnershipError("network subnet differs from the worker lease")


def inventory(docker: Docker, owner: Owner, plans: list[dict], *, scan_owner: bool = True,
              live: bool = False) -> list[dict]:
    """Scan owner labels AND expected project/name, then validate the entire set."""
    rows = []
    by_role = {p["role"]: p for p in plans}
    for kind in ("container", "network", "volume"):
        observed = set()
        ids = set(docker.listed(kind, {"acp.deployment_id": owner.deployment_id,
                                      "acp.owner_kind": owner.owner_kind,
                                      "acp.owner_id": owner.owner_id})) if scan_owner else set()
        for plan in plans:
            if kind in plan["names"]:
                # A name collision without our labels must also be rejected.
                obj = docker.inspect(kind, resource_name(plan, kind))
                if obj:
                    ids.add(obj.get("Id", obj["Name"]))
            if plan["role"] in {"agent", "verifier"}:
                ids.update(docker.listed(kind, {"com.docker.compose.project":
                                                owner.project(plan["role"])}))
        for resource_id in sorted(ids):
            obj = docker.inspect(kind, resource_id)
            if obj is None:
                raise InventoryChanged("resource changed during inventory; inspect again")
            identity = obj.get("Id", obj["Name"])
            if identity in observed:
                continue
            observed.add(identity)
            labels = obj.get("Config", {}).get("Labels", {}) if kind == "container" else obj.get("Labels", {})
            plan = by_role.get((labels or {}).get("acp.role"))
            try:
                if plan is None or kind not in plan["names"]:
                    raise OwnershipError("unregistered resource")
                check_resource(owner, plan, kind, obj)
            except OwnershipError as exc:
                exc.resource = (kind, identity)
                raise
            rows.append({"kind": kind, "role": plan["role"], "inspect": obj})
    # Do not remove networks that have acquired another owner's endpoint.
    container_ids = {r["inspect"]["Id"] for r in rows if r["kind"] == "container"}
    for row in rows:
        if row["kind"] == "network":
            for endpoint in sorted(set(row["inspect"].get("Containers", {})) - container_ids):
                if live:
                    obj = docker.inspect("container", endpoint)
                    if obj is None:
                        raise InventoryChanged("network endpoint changed during inventory")
                    role = (obj["Config"].get("Labels") or {}).get("acp.role")
                    if role in by_role and obj.get("Id") == endpoint:
                        try:
                            check_resource(owner, by_role[role], "container", obj)
                        except OwnershipError:
                            pass
                        else:
                            raise InventoryChanged("owned container joined during inventory")
                exc = OwnershipError("network contains a foreign endpoint")
                exc.resource = ("network", row["inspect"]["Id"], endpoint)
                raise exc
    return rows


def observed_new_start(obj: dict, previous: str | None) -> bool:
    stamp = obj.get("State", {}).get("StartedAt")
    return isinstance(stamp, str) and bool(stamp) and not stamp.startswith("0001-") and stamp != previous


def unresolved(plans: list[dict], rows: list[dict]) -> list[str]:
    """Only positive observations can resolve a possibly submitted RPC."""
    pending = []
    for plan in plans:
        owned = {r["kind"]: r["inspect"] for r in rows if r["role"] == plan["role"]}
        required = {"volume"} if plan["role"] == "tools" and plan.get("creating_kind") == "volume" else set(plan["names"])
        if plan["create"] == "unknown" and not required.issubset(owned):
            pending.append(plan["role"] + ".create")
        if plan["start"] == "unknown" and not observed_new_start(owned.get("container", {}), plan.get("previous_start")):
            pending.append(plan["role"] + ".start")
    return pending


def stopped(resource: dict) -> bool:
    state = resource["State"]
    return (not state["Running"] and not state["Paused"]
            and state["Status"] in {"created", "exited", "dead"})


def stop_container(docker: Docker, owner: Owner, plan: dict, obj: dict) -> None:
    check_resource(owner, plan, "container", obj)
    if not stopped(obj):
        if obj["State"]["Paused"]:
            docker.run("unpause", obj["Id"])
        try:
            docker.run("stop", "--time", "2", obj["Id"])
        except DockerError:
            pass  # The response may have been lost. Query, never infer.
        current = docker.inspect("container", obj["Id"])
        if current is not None:
            check_resource(owner, plan, "container", current)
            if not stopped(current):
                docker.run("kill", obj["Id"])
                current = docker.inspect("container", obj["Id"])
                if current is not None:
                    check_resource(owner, plan, "container", current)
                    if not stopped(current):
                        raise DockerError("container stop unconfirmed")


def load_plans(root: Path) -> list[dict]:
    plans = [read_json(root / "control" / "supervisor.json")] + [
        read_json(p) for p in sorted((root / "shared" / "intents").glob("*.json"))]
    for plan in plans:
        receipt_path = root / "control" / "resolved" / f"{plan['role']}.json"
        if receipt_path.exists():
            receipt = read_json(receipt_path)
            if receipt["plan_sha256"] != digest(plan):
                exc = OwnershipError("resource intent changed after creator stop")
                exc.resource = ("resolution", digest([plan, receipt]))
                raise exc
            for operation in receipt["operations"]:
                if operation not in {"create", "start"} or plan[operation] != "unknown":
                    exc = OwnershipError("invalid operation resolution")
                    exc.resource = ("resolution", digest([plan, receipt]))
                    raise exc
                plan[operation] = "completed"
    return plans


def resolve_observed(root: Path, plans: list[dict], rows: list[dict]) -> None:
    """Persist positive resolution before removing its evidence at the daemon.

    Called only after the creator has stopped and inventory checked every
    resource. Receipts are controller-owned; supervisor intents stay intact.
    """
    pending = unresolved(plans, rows)
    for plan in plans:
        operations = [op for op in ("create", "start")
                      if plan[op] == "unknown" and f"{plan['role']}.{op}" not in pending]
        if operations:
            intent_path = (root / "control" / "supervisor.json" if plan["role"] == "supervisor"
                           else root / "shared" / "intents" / f"{plan['role']}.json")
            original = read_json(intent_path)
            receipt_path = root / "control" / "resolved" / f"{plan['role']}.json"
            if receipt_path.exists():
                receipt = read_json(receipt_path)
                if receipt["plan_sha256"] != digest(original):
                    raise OwnershipError("resource intent changed during resolution")
                operations = sorted(set(operations) | set(receipt["operations"]))
            atomic_json(receipt_path, {
                "plan_sha256": digest(original), "operations": operations,
                "resources": [r for r in rows if r["role"] == plan["role"]]})


def cleanup(root: Path, docker: Docker, owner: Owner, *, validate_plans=None) -> dict:
    """Stop creator first, then all children; unknown remains active indefinitely."""
    atomic_json(root / "control" / "stop.json", owner.as_dict())
    scan = uuid.uuid4().hex
    evidence = root / "evidence" / "scans" / scan
    event(root, "controller", "stop_sealed", scan=scan)
    try:
        atomic_json(evidence / "requested.json", inventory(docker, owner, load_plans(root)))
    except (DockerError, OwnershipError, OSError, ValueError, KeyError, TypeError) as exc:
        atomic_json(evidence / "requested.json", {"observation_error": str(exc)})
    try:
        supervisor = read_json(root / "control" / "supervisor.json")
        creator = docker.inspect("container", supervisor["names"]["container"])
        if creator:
            stop_container(docker, owner, supervisor, creator)
        event(root, "controller", "creator_stopped")
        # No child intent writer can run after this point. A daemon request may.
        plans = validate_plans() if validate_plans is not None else load_plans(root)
        before = inventory(docker, owner, plans)
        atomic_json(root / "evidence" / "before.json", before)
        atomic_json(evidence / "before.json", before)
        unknown = unresolved(plans, before)
        resolve_observed(root, plans, before)
        for row in before:
            if row["kind"] == "container" and row["role"] != "supervisor":
                plan = next(p for p in plans if p["role"] == row["role"])
                stop_container(docker, owner, plan, row["inspect"])
        after = inventory(docker, owner, plans)
        atomic_json(root / "evidence" / "stopped.json", after)
        atomic_json(evidence / "stopped.json", after)
        # Never release a create/start merely because an empty scan was repeated.
        unknown = sorted(set(unknown) | set(unresolved(plans, after)))
        all_stopped = all(stopped(r["inspect"]) for r in after if r["kind"] == "container")
        result = {"state": "stopped" if all_stopped and not unknown else "cleanup_required",
                  "unresolved": unknown}
    except (DockerError, OwnershipError, OSError, ValueError, KeyError, TypeError) as exc:
        result = {"state": "cleanup_required", "reason": type(exc).__name__, "detail": str(exc)}
    atomic_json(root / "evidence" / "cleanup.json", result)
    atomic_json(evidence / "cleanup.json", result)
    event(root, "controller", "cleanup_observed", scan=scan, **result)
    return result


def remove_stopped(root: Path, docker: Docker, owner: Owner) -> None:
    if read_json(root / "evidence" / "cleanup.json")["state"] != "stopped":
        raise DockerError("cleanup not confirmed; resources retained")
    plans = load_plans(root)
    rows = inventory(docker, owner, plans)
    if unresolved(plans, rows) or any(not stopped(r["inspect"]) for r in rows if r["kind"] == "container"):
        raise DockerError("resources changed before removal")
    for kind in ("container", "network", "volume"):
        for row in rows:
            if row["kind"] == kind:
                obj = row["inspect"]
                docker.run(kind, "rm", obj.get("Id", obj["Name"]))
    atomic_json(root / "evidence" / "removed.json", inventory(docker, owner, plans))

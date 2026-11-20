"""Short Docker operations called under the Go attempt lock.

Business state and admission belong to Go/PostgreSQL. This module reuses the
verified resource inventory and stop algorithm; it never schedules a trial.
Only the trusted worker may call it. The supervisor cannot mount control/.
Only creation receives the selected credential, transiently over stdin.
"""
import argparse
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import shutil
import sys
import uuid

from acp_executor.evidence import atomic_json, claim, digest, read_json
from acp_executor.identity import Owner, fixed_image
from acp_executor.resources import (Docker, DockerError, InventoryChanged, OwnershipError, cleanup, inventory,
                                    load_plans, remove_stopped, stop_container, stopped, unresolved)


def manifest(directory: Path) -> list[dict]:
    result, total = [], 0
    for path in sorted(directory.rglob("*"), key=lambda item: item.relative_to(directory).parts):
        if path.is_symlink() or path.is_junction() or not (path.is_file() or path.is_dir()):
            raise ValueError("unsafe task entry")
        if path.is_file():
            size = path.stat().st_size
            total += size
            if size > 16 * 1024 * 1024 or total > 64 * 1024 * 1024:
                raise ValueError("task input too large")
            result.append({"path": path.relative_to(directory).as_posix(), "size": size,
                           "sha256": hashlib.sha256(path.read_bytes()).hexdigest()})
    if not result:
        raise ValueError("empty task")
    return result


def safe_directory(path: Path, *, create=False) -> None:
    if not path.is_absolute() or path.resolve() != path:
        raise ValueError("absolute symlink-free directory required")
    if create:
        path.mkdir(parents=True, exist_ok=True, mode=0o755)
    if not path.is_dir():
        raise ValueError("directory unavailable")


def identity(request):
    run = request["run"]
    return Owner(request["deployment_id"], run["owner"]["kind"],
                 run["owner"]["id"].replace("-", ""), run["input_sha256"])


def root_for(request):
    base = Path(request["data_root"])
    safe_directory(base)
    owner = identity(request)
    root = base / owner.deployment_id / owner.owner_kind / request["run"]["owner"]["id"]
    safe_directory(root, create=True)
    for part in ("input", "control", "shared", "evidence"):
        safe_directory(root / part, create=True)
    return root, owner


def immutable(path, value):
    if path.exists():
        if read_json(path) != value:
            raise ValueError("immutable control input changed")
    else:
        atomic_json(path, value)
        os.chmod(path, 0o444)


def prepare(request, root, owner, docker):
    run = request["run"]
    immutable(root / "input" / "run.json", run)
    immutable(root / "input" / "owner.json", owner.as_dict())
    path = root / "control" / "supervisor.json"
    if path.exists():
        return
    # A TASK-07 catalog preparation installs an immutable task tree here. No
    # arbitrary host path or script can be supplied by an API caller.
    destination = root / "input" / "task"
    grading = run.get("grading")
    if grading:
        prepare_grade_evidence(request, root)
    if not grading or grading["mode"] == "verifier_replay":
        case = grading["evaluator"]["config"] if grading else run["snapshot"]["case"]
        source = case["source_sha256"] if grading else run["snapshot"]["source_sha256"]
        task = Path(request["data_root"]) / "tasks" / source / case["task_path"]
        safe_directory(task)
        files = manifest(task)
        if digest(files) != case["baseline_sha256"]:
            raise ValueError("prepared task fingerprint mismatch")
        if grading:
            from acp_executor.native import MARKER, dataset_verifier, settings
            direct = (task / MARKER).is_file() and dataset_verifier(settings(task))
            if grading["evaluator"]["network"] != direct:
                raise ValueError("replay network policy differs from the registered task")
        if not destination.exists():
            shutil.copytree(task, destination)
        if manifest(destination) != files:
            raise ValueError("copied task fingerprint mismatch")
        immutable(root / "input" / "task-manifest.json", files)
    image = docker.inspect("image", fixed_image(run["executor_image"]))
    if image is None or image["Config"].get("Volumes"):
        raise ValueError("executor image missing or declares implicit volumes")
    mounts = [{"type": "bind", "source": str(root / "input"), "target": str(root / "input"), "read_only": True},
              {"type": "bind", "source": str(root / "shared"), "target": str(root / "shared")},
              {"type": "bind", "source": "/var/run/docker.sock", "target": "/var/run/docker.sock"}]
    plan = {"owner": owner.as_dict(), "role": "supervisor", "project": owner.project("supervisor"),
            "names": {"container": owner.project("supervisor")}, "image": run["executor_image"],
            "image_id": image["Id"], "mounts": mounts, "nano_cpus": 1_000_000_000,
            "memory_bytes": 1_073_741_824, "pids_limit": 256,
            "create": "not_requested", "start": "not_requested"}
    if os.geteuid() == 0:
        os.chown(root / "shared", 10001, 10001)
    elif os.geteuid() != 10001:
        raise PermissionError("worker must use UID 10001")
    os.chmod(root / "shared", 0o750)
    if destination.exists():
        seal_task_inputs(destination)
    atomic_json(path, plan)


def seal_task_inputs(task):
    from acp_executor.native import MARKER
    marker = task / MARKER
    pinned = read_json(marker).get("executable_inputs") if marker.is_file() else None
    executable = set(pinned) if pinned is not None else None
    for item in task.rglob("*"):
        if item.is_dir():
            os.chmod(item, 0o755)
        else:
            runnable = (item.relative_to(task).as_posix() in executable if executable is not None
                        else item.stat().st_mode & 0o111)
            os.chmod(item, 0o555 if runnable else 0o444)


def prepare_grade_evidence(request, root):
    run = request["run"]
    destination = root / "input/evidence"
    safe_directory(destination, create=True)
    source = Path(request["data_root"]) / request["deployment_id"] / "attempt" / run["attempt_id"]
    safe_directory(source)
    for artifact in run["grading"]["artifacts"]:
        identity = str(uuid.UUID(artifact["artifact_id"]))
        if (artifact["path"] != "published/"+identity or artifact["owner"] != {"kind":"attempt","id":run["attempt_id"]}
                or artifact["state"] != "published" or not 0 <= artifact["size"] <= 256*1024*1024):
            raise ValueError("invalid grade evidence binding")
        path = source / artifact["path"]
        safe_directory(path.parent)
        if path.is_symlink() or not path.is_file() or path.stat().st_size != artifact["size"]:
            raise ValueError("grade evidence missing")
        target = destination / identity
        if not target.exists():
            temporary = destination / (identity+".pending")
            with path.open("rb") as data, temporary.open("wb") as out:
                shutil.copyfileobj(data,out,65536)
            os.chmod(temporary,0o444)
            os.replace(temporary,target)
        if target.is_symlink() or target.stat().st_size != artifact["size"]:
            raise ValueError("grade evidence differs")
        with target.open("rb") as data:
            if hashlib.file_digest(data,"sha256").hexdigest() != artifact["sha256"]:
                raise ValueError("grade evidence hash mismatch")


def validate_plan(request, root, owner, plan):
    role = plan["role"]
    if plan["owner"] != owner.as_dict() or plan["project"] != owner.project(role):
        raise OwnershipError("intent owner mismatch")
    if plan["create"] not in {"not_requested", "unknown", "completed"} or plan["start"] not in {"not_requested", "unknown", "completed"}:
        raise OwnershipError("invalid operation state")
    if role == "supervisor":
        return  # worker-owned plan, never mounted inside the supervisor
    project = owner.project(role)
    if role != "tools" and plan["names"] != {"container": project + "-main", "network": project + "-net", "volume": project + "-scratch"}:
        raise OwnershipError("unexpected child identity")
    real = request["run"]["snapshot"]["source_kind"] == "real"
    limits = (1_000_000_000, 2_147_483_648, 256) if real else (500_000_000, 268_435_456, 64)
    from acp_executor.native import IMAGE_CONTRACT, MARKER, dataset_verifier, settings
    native_task = root / "input" / "task"
    native = settings(native_task) if real and (native_task / MARKER).is_file() else None
    expected_image = request["run"]["snapshot"]["case"]["environment_image"]
    separate = (native or {}).get("verifier_binding") if role=="verifier" else None
    profile = request["run"]["snapshot"]["config"]
    if separate:
        expected_image = separate["image"]
    if native and role=="agent" and profile.get("harbor_agent"):
        key = digest([profile["agent_kind"],profile["versions"]["agent"],profile["harbor_agent"]])
        expected_image = native["agent_images"][key]
    if plan["image"] != expected_image:
        raise OwnershipError("unexpected child image")
    if native:
        pids = None if native.get("image_contract") == IMAGE_CONTRACT and dataset_verifier(native) else 256
        spec = separate or native
        limits = (int(spec["cpus"] * 1_000_000_000), spec["memory_mb"] * 1024 * 1024, pids)
    if (plan["nano_cpus"], plan["memory_bytes"], plan["pids_limit"]) != limits:
        raise OwnershipError("unexpected child limits")
    from acp_executor.task_runtime import MAIN_EVAL_ADAPTER
    cfg = request["run"]["snapshot"].get("config", {})
    adapter = cfg.get("versions", {}).get("adapter")
    legacy_tools = bool(native and native.get("image_contract") == "harbor-verifier-3"
                        and adapter == "acp-patchloop-eval-a8ccc0667471-4")
    isolated = (dataset_verifier(native) and cfg.get("agent_kind") == "patchloop"
                and (legacy_tools or (native.get("image_contract") == IMAGE_CONTRACT and adapter == MAIN_EVAL_ADAPTER)))
    if role == "tools":
        from acp_executor.native_tool_container import tool_plan
        if not isolated or owner.owner_kind != "attempt":
            raise OwnershipError("native command role is not registered")
        main = read_json(root / "shared/intents/agent.json")
        if main.get("role") != "agent":
            raise OwnershipError("native command checkout identity differs")
        validate_plan(request, root, owner, main)
        expected = tool_plan(owner, main["image"], main["image_id"], native["workspace"],
                             dict(zip(("nano_cpus", "memory_bytes", "pids_limit"), limits)),
                             native.get("agent_user", native["default_user"]), main["network_internal"])
        if legacy_tools:
            del expected["user"]
            del expected["task_network"]
            expected["network_internal"] = True
        if "previous_start" in plan:
            stamp = plan["previous_start"]
            if not isinstance(stamp, str) or len(stamp) > 40:
                raise OwnershipError("invalid native command start observation")
            expected["previous_start"] = stamp
        if "creating_kind" in plan:
            if plan["creating_kind"] not in {"volume","container"} or (plan["creating_kind"]=="volume" and plan["start"]!="not_requested"):
                raise OwnershipError("invalid tool creation intent")
            expected["creating_kind"] = plan["creating_kind"]
        if plan != {**expected, "start": plan["start"], "create": plan["create"]}:
            raise OwnershipError("native command plan differs from its frozen task")
        return
    from acp_executor.network_pool import assigned_subnet
    if plan.get("subnet") != assigned_subnet(root, role):
        raise OwnershipError("unexpected child subnet")
    internal = not (real and (role == "agent" or dataset_verifier(native)) and request["run"]["snapshot"]["config"]["network"])
    if plan.get("network_internal", True) != internal:
        raise OwnershipError("unexpected child network policy")
    if "verifier_disconnect" in plan and (not native or dataset_verifier(native) or native["verifier_mode"] != "shared" or internal
            or role != "agent" or plan["verifier_disconnect"] not in {"requested", "confirmed"}):
        raise OwnershipError("unexpected verifier network transition")
    for mount in plan["mounts"]:
        if mount["type"] == "volume":
            if (mount["source"], mount["target"]) != (project + "-scratch", native["workspace"] if isolated and role == "agent" else "/scratch"):
                raise OwnershipError("unexpected child volume")
        elif mount["type"] == "bind":
            source = Path(mount["source"])
            safe_directory(source)
            if not source.is_relative_to(root / "shared" / "harbor") or mount["target"] not in {"/logs/agent", "/logs/verifier", "/logs/artifacts"}:
                raise OwnershipError("unexpected child bind")
        else:
            raise OwnershipError("unexpected child mount type")


def validated_plans(request, root, owner):
    plans = load_plans(root)
    for plan in plans:
        try:
            validate_plan(request, root, owner, plan)
        except OwnershipError as exc:
            exc.resource = ("intent", digest(plan))
            raise
    return plans


def stop_children(request, root, owner, docker):
    """Watchdog-only stop after the trial process group has exited.

    The supervisor can read shared intents but cannot access control/. Do not
    remove resources, resolve intents or publish a whole-owner stop proof here.
    """
    pending, errors, observations = [], [], []
    for role in ("tools", "agent", "verifier"):
        path = root / "shared" / "intents" / f"{role}.json"
        if not path.exists():
            continue
        try:
            plan = read_json(path)
            if plan["role"] != role:
                raise OwnershipError("child intent role mismatch")
            validate_plan(request, root, owner, plan)
            # The supervisor is still alive, so inspect the child's exact names
            # and project without treating our own container as an orphan.
            before = inventory(docker, owner, [plan], scan_owner=False)
            pending.extend(unresolved([plan], before))
            for row in before:
                if row["kind"] == "container":
                    stop_container(docker, owner, plan, row["inspect"])
            after = inventory(docker, owner, [plan], scan_owner=False)
            pending.extend(unresolved([plan], after))
            if any(not stopped(r["inspect"]) for r in after if r["kind"] == "container"):
                raise DockerError("child stop unconfirmed")
            observations.extend(after)
        except (DockerError, OwnershipError, OSError, ValueError, KeyError, TypeError) as exc:
            # One broken role must not prevent stopping the other valid role.
            errors.append({"role": role, "reason": type(exc).__name__})
    return {"state": "cleanup_required" if pending or errors else "children_stopped",
            "unresolved": sorted(set(pending)), "errors": errors, "resources": observations}


def observe(request, root, owner, docker):
    def read_plans():
        return validated_plans(request, root, owner) if (root / "control/supervisor.json").exists() else []

    previous_conflict = None
    state, reason, phase = "inspection_pending", "inventory_changed", "docker_inventory"
    for _ in range(2):
        phase = "intent_read"
        try:
            plans = read_plans()
            phase = "docker_inventory"
            rows = inventory(docker, owner, plans, live=True)
            phase = "intent_recheck"
            if plans != read_plans():
                previous_conflict = None
                continue
        except OwnershipError as exc:
            stamp = None
            if phase == "docker_inventory":
                try:
                    stable = plans == read_plans()
                except OwnershipError:
                    stable = False
                if not stable:
                    previous_conflict = None
                    continue
                stamp = digest(plans)
            # Invalid intent content carries its own digest; daemon conflicts
            # additionally require a stable intent digest bracketing both passes.
            conflict = (str(exc), exc.resource, stamp)
            if conflict == previous_conflict:
                state, reason = "cleanup_required", str(exc).replace(" ", "_")
                break
            previous_conflict = conflict
            continue
        except InventoryChanged:
            previous_conflict = None
            continue
        except DockerError:
            reason = "docker_inspection_unavailable"
            break
        if not plans:
            return {"state": "absent", "resources": [], "unresolved": []}
        return observed_state(owner, plans, rows)
    # Store only fixed diagnostic codes. A pass never persists a partial inventory.
    result = {"state": state, "resources": [], "unresolved": [reason]}
    diagnostic = {**result, "phase": phase, "at": datetime.now(timezone.utc).isoformat()}
    if previous_conflict and state == "cleanup_required":
        diagnostic["resource_fingerprint"] = digest(previous_conflict[1])
    atomic_json(root / "evidence/last-inspection-error.json", diagnostic)
    return result


def observed_state(owner, plans, rows):
    pending = unresolved(plans, rows)
    resources = []
    for row in rows:
        obj, role, kind = row["inspect"], row["role"], row["kind"]
        resources.append({"key": obj["Name"].lstrip("/"), "kind": kind, "role": role,
                          "project": owner.project(role), "labels": owner.labels(role),
                          "id": obj.get("Id", obj["Name"]),
                          "state": "stopped" if kind != "container" or stopped(obj) else "created"})
    creator = next((r["inspect"] for r in rows if r["role"] == "supervisor" and r["kind"] == "container"), None)
    state = "running" if creator and not stopped(creator) else "stopped"
    if creator is None and all(p["create"] == "not_requested" for p in plans):
        state = "prepared"
    if creator and creator["State"]["Status"] == "created":
        state = "created"
    # Intent is necessarily unknown while a live creator awaits its RPC. That
    # transient state is not a reason to kill a healthy trial. On cancellation,
    # deadline or creator exit, cleanup still requires positive resolution.
    if pending and state != "running":
        state = "cleanup_required"
    return {"state": state, "resources": resources, "unresolved": pending}


def operate(request, docker=None):
    credentials = request.get("credentials", {})
    if request["action"] == "create" and request["run"]["owner"]["kind"] == "attempt" and request["run"]["snapshot"]["source_kind"] == "real":
        name = request["run"]["snapshot"]["config"]["credential_ref"]
        if (set(credentials) != {name} or not isinstance(credentials[name], str)
                or not 0 < len(credentials[name]) <= 8192 or "\x00" in credentials[name]):
            raise ValueError("exact registered credential is required")
    elif credentials:
        raise ValueError("credentials are only accepted at real supervisor creation")
    docker = docker or Docker(credentials=credentials)
    if request["action"] == "inventory":
        owners = set()
        for kind in ("container", "network", "volume"):
            for resource_id in docker.listed(kind, {"acp.deployment_id": request["deployment_id"]}):
                obj = docker.inspect(kind, resource_id)
                if obj is None:
                    raise ValueError("inventory changed")
                labels = obj["Config"].get("Labels", {}) if kind == "container" else obj.get("Labels", {})
                owner_id = labels.get("acp.owner_id", labels.get("acp.attempt_id", ""))
                owner_kind = labels.get("acp.owner_kind", "attempt")
                try:
                    owner_id = str(uuid.UUID(owner_id))
                    if owner_kind not in {"attempt", "grade"}:
                        raise ValueError("unknown owner kind")
                except ValueError:
                    owner_id, owner_kind = resource_id, "unknown"
                owners.add(owner_kind + ":" + owner_id)
        return {"owners": sorted(owners)}
    root, owner = root_for(request)
    action = request["action"]
    if action in {"prepare", "create", "start"}:
        if (root / "control" / "stop.json").exists():
            raise ValueError("owner sealed")
    if action == "prepare":
        prepare(request, root, owner, docker)
    if action in {"create", "start"}:
        launch = request["launch"]
        if datetime.fromisoformat(launch["deadline"].replace("Z", "+00:00")) <= datetime.now(timezone.utc):
            raise ValueError("fixed deadline expired")
        immutable(root / "input" / "launch.json", launch)
        immutable(root / "control" / "launch.json", launch)
        path = root / "control" / "supervisor.json"
        plan = read_json(path)
        # An interrupted request never authorizes another request of the same
        # kind. A positive observation may be adopted by Go; no restart here.
        if plan[action] == "not_requested":
            if action == "create" and (root / "input/task/.acp-native.json").is_file():
                from acp_executor.native import IMAGE_CONTRACT, settings
                from acp_executor.network_pool import reserve
                if settings(root / "input/task").get("image_contract") == IMAGE_CONTRACT:
                    reserve(root, owner)
            plan[action] = "unknown"
            atomic_json(path, plan)
            if action == "create":
                args = ["create", "--pull", "never", "--name", plan["names"]["container"],
                        "--user", "10001:10001", "--group-add", str(Path(plan["mounts"][2]["source"]).stat().st_gid),
                        "--cpus", "1", "--memory", "1g", "--memory-swap", "1g", "--pids-limit", "256",
                        "--network", "none", "--init", "--read-only", "--cap-drop", "ALL",
                        "--security-opt", "no-new-privileges", "--tmpfs", "/tmp:rw,nosuid,nodev,size=256m,mode=1777",
                        "--log-driver", "local", "--log-opt", "max-size=5m", "--log-opt", "max-file=2",
                        "--entrypoint", "python"]
                for key, value in owner.labels("supervisor").items():
                    args += ["--label", f"{key}={value}"]
                for name in credentials:
                    args += ["--env", name]  # Value comes from the short helper's private environment.
                for mount in plan["mounts"]:
                    args += ["--mount", f"type=bind,src={mount['source']},dst={mount['target']}" + (",readonly" if mount.get("read_only") else "")]
                docker.run(*args, plan["image"], "-m", "acp_executor.main", "--root", str(root))
            else:
                rows = inventory(docker, owner, validated_plans(request, root, owner))
                creator = next(r["inspect"] for r in rows if r["role"] == "supervisor")
                if creator["State"]["Status"] != "created":
                    raise ValueError("supervisor cannot restart")
                docker.run("start", creator["Id"])
            plan[action] = "completed"
            atomic_json(path, plan)
    if action == "stop":
        atomic_json(root / "control" / "stop.json", owner.as_dict())
        if (root / "control" / "supervisor.json").exists():
            validated_plans(request, root, owner)
            result = cleanup(root, docker, owner, validate_plans=lambda: validated_plans(request, root, owner))
            if result["state"] != "stopped":
                return {"state": "cleanup_required", "resources": [], "unresolved": result.get("unresolved", ["inspection"])}
        else:
            inventory(docker, owner, [])
            if request.get("launch"):
                return {"state": "cleanup_required", "resources": [], "unresolved": ["lost_launch_intent"]}
            return {"state": "stopped", "resources": [], "unresolved": []}
    if action == "remove":
        if (root / "control" / "supervisor.json").exists():
            validated_plans(request, root, owner)
            remove_stopped(root, docker, owner)
            from acp_executor.network_pool import release
            release(root, owner)
        return {"state": "removed", "resources": [], "unresolved": []}
    result = observe(request, root, owner, docker)
    if action == "stop" and result["state"] not in {"inspection_pending", "cleanup_required"} and not result["unresolved"]:
        result["state"] = "stopped"
    return result


def main():
    argparse.ArgumentParser(description=__doc__).parse_args()
    try:
        raw = sys.stdin.buffer.read(1024 * 1024 + 1)
        if len(raw) > 1024 * 1024:
            raise ValueError("request too large")
        print(json.dumps(operate(json.loads(raw))))
    except Exception:
        # Docker stderr can contain host paths. Do not forward it into API/logs.
        print('{"state":"cleanup_required","resources":[],"unresolved":["control_error"]}')
        sys.exit(1)


if __name__ == "__main__":
    main()

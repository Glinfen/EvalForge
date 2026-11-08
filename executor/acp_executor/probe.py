"""Isolated TASK-01 controller, with no database or production API integration."""

import argparse
from contextlib import contextmanager
import os
from pathlib import Path
import shutil
import sys
import uuid

from acp_executor.evidence import atomic_json, claim, digest, event, read_json
from acp_executor.identity import Owner, fixed_image
from acp_executor.resources import Docker, cleanup, inventory, load_plans, remove_stopped
from acp_executor.supervisor import file_manifest, recover_result


@contextmanager
def control_lock(root: Path):
    # File lock only for this DB-free feasibility probe, not a second production
    # scheduler. TASK-06 uses the existing Go/PostgreSQL attempt guard instead.
    import fcntl
    with (root / "control" / "lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(lock, fcntl.LOCK_UN)


def prepare(parent: Path, fixture: Path, image: str, *, point: str | None = None,
            docker_socket: Path = Path("/var/run/docker.sock"),
            regrade_source: Path | None = None, replay: dict | None = None) -> Path:
    if sys.platform != "linux" or os.environ.get("ACP_HARBOR_TESTS") != "1":
        raise RuntimeError("requires explicit isolated Linux/server verification")
    fixed_image(image)
    if not parent.is_absolute() or parent.resolve() != parent or not parent.is_dir():
        raise ValueError("existing absolute evidence directory required")
    run_id = uuid.uuid4().hex
    root = parent / run_id
    root.mkdir()
    for part in ("input", "control", "shared", "evidence"):
        (root / part).mkdir()
    shutil.copytree(fixture, root / "input" / "task")
    spec = {"schema": "acp-lifecycle-probe/1", "trial_name": "trial-" + run_id,
            "barrier": point, "task_manifest": file_manifest(root / "input" / "task")}
    if regrade_source is not None:
        from acp_executor.regrade import validate_replay
        validate_replay(regrade_source, fixture, replay or {})
        shutil.copytree(regrade_source, root / "input" / "source")
        spec["replay"] = replay
    elif replay is not None:
        raise ValueError("replay manifest requires source")
    owner = Owner("lifecycle", "grade" if regrade_source is not None else "attempt", run_id, digest(spec))
    atomic_json(root / "input" / "probe.json", {**spec, "owner": owner.as_dict()})
    docker = Docker()
    image_info = docker.inspect("image", image)
    if image_info is None or image_info["Config"].get("Volumes"):
        raise ValueError("executor image missing or declares implicit volumes")
    mounts = [{"type": "bind", "source": str(root / "input"), "target": str(root / "input"), "read_only": True},
              {"type": "bind", "source": str(root / "shared"), "target": str(root / "shared")},
              {"type": "bind", "source": str(docker_socket), "target": "/var/run/docker.sock"}]
    plan = {"owner": owner.as_dict(), "role": "supervisor", "project": owner.project("supervisor"),
            "names": {"container": owner.project("supervisor")}, "image": image,
            "image_id": image_info["Id"], "mounts": mounts,
            "nano_cpus": 1_000_000_000, "memory_bytes": 1_073_741_824, "pids_limit": 256,
            "create": "not_requested", "start": "not_requested"}
    atomic_json(root / "control" / "supervisor.json", plan)
    # Only newly created fixture paths. No chmod/chown outside this run.
    for directory, dirs, files in os.walk(root / "input"):
        os.chmod(directory, 0o755)
        for name in files:
            os.chmod(Path(directory) / name, 0o644)
    os.chmod(root, 0o755)
    if os.geteuid() == 0:
        os.chown(root / "shared", 10001, 10001)
    elif os.geteuid() != 10001:
        raise PermissionError("run probe as UID 10001 or root to prepare isolated bind ownership")
    os.chmod(root / "shared", 0o750)
    return root


def launch(root: Path, docker: Docker) -> str:
    owner = Owner(**read_json(root / "input" / "probe.json")["owner"])
    with control_lock(root):
        if (root / "control" / "stop.json").exists():
            raise RuntimeError("launch is sealed")
        if (root / "control" / "launch.json").exists():
            # Re-delivery may inspect/adopt; it cannot recreate or start anything.
            inventory(docker, owner, load_plans(root))
            return "adopt"
        claim(root / "control" / "launch.json", {"owner": owner.as_dict()})
        atomic_json(root / "input" / "launch.json", {"owner": owner.as_dict()})
        os.chmod(root / "input" / "launch.json", 0o644)
        plan_path = root / "control" / "supervisor.json"
        plan = read_json(plan_path)
        plan["create"] = "unknown"
        atomic_json(plan_path, plan)
        event(root, "controller", "supervisor_create_submitted")
        args = ["create", "--pull", "never", "--name", plan["names"]["container"],
                "--user", "10001:10001", "--group-add", str(Path(plan["mounts"][2]["source"]).stat().st_gid),
                "--cpus", "1", "--memory", "1g", "--memory-swap", "1g", "--pids-limit", "256",
                "--network", "none", "--init", "--read-only", "--cap-drop", "ALL",
                "--security-opt", "no-new-privileges", "--tmpfs", "/tmp:rw,nosuid,nodev,size=256m,mode=1777",
                "--log-driver", "local", "--log-opt", "max-size=5m", "--log-opt", "max-file=2"]
        for key, value in owner.labels("supervisor").items():
            args += ["--label", f"{key}={value}"]
        for mount in plan["mounts"]:
            args += ["--mount", f"type=bind,src={mount['source']},dst={mount['target']}" +
                     (",readonly" if mount.get("read_only") else "")]
        args += [plan["image"], "--root", str(root)]
        docker.run(*args)
        plan["create"] = "completed"
        plan["start"] = "unknown"
        atomic_json(plan_path, plan)
        docker.run("start", plan["names"]["container"])
        plan["start"] = "completed"
        atomic_json(plan_path, plan)
        event(root, "controller", "supervisor_started")
        return "started"


def finish(root: Path, docker: Docker, *, remove: bool = False) -> dict:
    owner = Owner(**read_json(root / "input" / "probe.json")["owner"])
    with control_lock(root):
        outcome = cleanup(root, docker, owner)
        if outcome["state"] == "stopped":
            outcome["result"] = recover_result(root / "shared", owner)
            atomic_json(root / "evidence" / "outcome.json", outcome)
            if remove:
                remove_stopped(root, docker, owner)
        return outcome


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["launch", "finish"])
    parser.add_argument("--root", type=Path, required=True)
    parser.add_argument("--remove", action="store_true")
    args = parser.parse_args()
    if sys.platform != "linux" or os.environ.get("ACP_HARBOR_TESTS") != "1":
        parser.error("requires explicit isolated Linux/server verification")
    result = launch(args.root, Docker()) if args.action == "launch" else finish(args.root, Docker(), remove=args.remove)
    print(result)


if __name__ == "__main__":
    main()

"""TASK-03: isolated PostgreSQL + Go regression; no model or live service use."""
import json
import os
import re
import subprocess
import sys
import time
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
POSTGRES = "postgres:18.0-bookworm@sha256:3f55f8895c4ed50603e2fbdfc72fffeeaba3173321fee5cb825bbbeb30d9d854"
GO_IMAGE = "acp-verification:mvp"
PYTHON_IMAGE = "acp-executor-verify:vnext-task02-bcf1"


def docker(*args, check=True):
    return subprocess.run(["docker", *args], check=check, capture_output=True, text=True, timeout=60)


def save_record(evidence, record):
    pending = evidence / "verification.pending.json"
    with pending.open("w", encoding="utf-8") as output:
        json.dump(record, output, indent=2)
        output.write("\n")
        output.flush()
        os.fsync(output.fileno())
    pending.replace(evidence / "verification.json")


def submit(evidence, record, kind, name, command):
    # Persist intent before a request that can succeed without a reply. Never
    # retry creation; an absent resource cannot resolve an unknown submission.
    resource = {"kind": kind, "name": name, "submission": "unknown"}
    record["resources"].append(resource)
    save_record(evidence, record)
    result = command()
    resource["submission"] = "completed"
    save_record(evidence, record)
    return result


def inspect_owned(kind, name, owner):
    result = docker(kind, "inspect", name, check=False)
    if result.returncode:
        missing = {f"Error: No such object: {name}",
                   f"Error: No such {kind}: {name}",
                   f"Error response from daemon: No such {kind}: {name}"}
        if kind == "network":
            missing.add(f"Error response from daemon: network {name} not found")
        if result.stderr.strip().lower() in {message.lower() for message in missing}:
            return None
        raise RuntimeError(f"cannot inspect {kind} {name}: {result.stderr.strip()}")
    info = json.loads(result.stdout)[0]
    labels = info["Config"].get("Labels") if kind == "container" else info.get("Labels")
    if ((labels or {}).get("acp.verification") != owner
            or info.get("Name", "").lstrip("/") != name
            or not re.fullmatch(r"[0-9a-f]{64}", info.get("Id", ""))):
        raise RuntimeError(f"cleanup ownership/identity mismatch: {kind} {name}")
    return info


def cleanup(record):
    errors, unresolved = [], []
    record.update(cleanup_state="cleanup_required", cleanup_errors=errors,
                  unresolved_resources=unresolved)
    for resource in reversed(record["resources"]):
        kind, name = resource["kind"], resource["name"]
        try:
            info = inspect_owned(kind, name, record["run"])
            if info is None:
                if resource["submission"] == "unknown":
                    unresolved.append({"kind": kind, "name": name})
                continue
            resource["observed_id"] = info["Id"]
            # Delete the verified ID, not a name that can be replaced meanwhile.
            if kind == "container":
                docker("rm", "-f", "-v", info["Id"])
            else:
                docker("network", "rm", info["Id"])
        except Exception as exc:
            errors.append({"kind": kind, "name": name, "type": type(exc).__name__, "message": str(exc)})
            # One cleanup failure must not prevent other checks or the report.
    label = "label=acp.verification=" + record["run"]
    for key, args in (("remaining_containers", ("ps", "-aq")),
                      ("remaining_networks", ("network", "ls", "-q"))):
        record[key] = None  # unavailable is not an empty inventory
        try:
            record[key] = docker(*args, "--filter", label).stdout.strip()
        except Exception as exc:
            errors.append({"inventory": key, "type": type(exc).__name__, "message": str(exc)})
    if not errors and not unresolved and record["remaining_containers"] == record["remaining_networks"] == "":
        record["cleanup_state"] = "cleaned"


def main():
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith("vnext-task03-"):
        raise SystemExit("requires dedicated TASK-03 server checkout")
    evidence = ROOT / "build/evidence"
    evidence.mkdir(parents=True, exist_ok=True)
    name = "acp-task03-" + uuid.uuid4().hex[:10]
    label = "acp.verification=" + name
    record = {"run": name, "postgres": POSTGRES, "source_sha256": os.environ["ACP_SOURCE_SHA256"], "resources": []}
    failed = False
    try:
        for image in (GO_IMAGE, PYTHON_IMAGE):
            record[image] = json.loads(docker("image", "inspect", image).stdout)[0]["Id"]
        submit(evidence, record, "network", name,
               lambda: docker("network", "create", "--internal", "--label", label, name))
        submit(evidence, record, "container", name+"-db",
               lambda: docker("run", "-d", "--name", name+"-db", "--label", label, "--network", name, "--network-alias", "postgres",
                              "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=acp_test", POSTGRES))
        for _ in range(60):
            if docker("exec", name+"-db", "pg_isready", "-h", "127.0.0.1", "-U", "postgres", check=False).returncode == 0:
                break
            time.sleep(0.25)
        else:
            raise RuntimeError("isolated PostgreSQL not ready")
        for directory in ("go-mod/cache", "go-build"):
            (ROOT / "build" / directory).mkdir(parents=True, exist_ok=True)
        commands = {
            "go": ["docker", "run", "--rm", "--name", name+"-go", "--label", label, "--network", name,
                   "-v", f"{ROOT}:/src", "-w", "/src", "-e", "GOMODCACHE=/src/build/go-mod", "-e", "GOCACHE=/src/build/go-build",
                   "-e", "GOPROXY=off", "-e", "ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable",
                   GO_IMAGE, "go", "test", "-json", "-race", "-tags", "integration", "-count=1",
                   "./internal/domain", "./internal/runner", "./internal/store", "./internal/service", "./internal/api"],
            "python": ["docker", "run", "--rm", "--name", name+"-python", "--label", label, "--network", "none",
                       "-v", f"{ROOT}:/src", "-w", "/src", "-e", "PYTHONPATH=/src/executor", "--entrypoint", "python", PYTHON_IMAGE,
                       "-m", "pytest", "executor/tests/test_protocol.py", "-q", "-p", "no:cacheprovider", "--junitxml=build/evidence/python.xml"],
        }
        for key, command in commands.items():
            print(f"starting {key}", flush=True)
            with (evidence / f"{key}.log").open("w") as output:
                process = submit(evidence, record, "container", name+"-"+key,
                                 lambda: subprocess.run(command, stdout=output, stderr=subprocess.STDOUT, timeout=1200))
            record[key+"_exit_code"] = process.returncode
            print(f"{key} exit={process.returncode}", flush=True)
        if any(record[k+"_exit_code"] for k in commands):
            raise RuntimeError("verification failed; inspect evidence logs")
    except BaseException as exc:
        failed = True
        record["verification_error"] = {"type": type(exc).__name__, "message": str(exc)}
        raise
    finally:
        try:
            cleanup(record)
        finally:
            save_record(evidence, record)
        if record["cleanup_state"] == "cleaned":
            print("isolated resources cleaned", flush=True)
        else:
            print("cleanup unconfirmed; inspect build/evidence/verification.json", file=sys.stderr, flush=True)
            if not failed:
                raise RuntimeError("verification resources require cleanup")


if __name__ == "__main__":
    main()

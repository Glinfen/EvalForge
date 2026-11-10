"""Isolated evidence ingestion acceptance; synthetic files only, no model calls."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import time
import uuid

from verify_vnext_protocol import POSTGRES, cleanup, docker, save_record, submit

ROOT = Path(__file__).resolve().parents[1]
GO_IMAGE = "sha256:70d99c0d7bba1979cabc99398d165e593b2858ab81e4e199d2f467d0e3365d9a"
GO_TESTS = "TestTrace|TestPublish|TestPublished|TestHTTPArtifactAuthorizationAndPersistence|TestV2ReconcileControllerInterruption|TestV2TerminalReservationReconciliation|TestV2RecoveryIgnoresRevokedLaunchReadiness|TestV2StoppedScanSettlesMissingResources"


def main(args):
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith("vnext-task08-"):
        raise ValueError("dedicated TASK-08 checkout required")
    evidence = args.evidence.resolve()
    evidence.relative_to(ROOT / "build")
    evidence.mkdir(parents=True, exist_ok=False)
    owners = evidence / "owners"
    owners.mkdir(mode=0o777)
    owners.chmod(0o777)
    record = {"run": "acp-task08-" + uuid.uuid4().hex[:10], "real_model": False,
              "state": "running", "resources": [], "stages": {}, "image": args.image}
    source = json.loads((ROOT / "source-manifest.json").read_text())
    files = []
    for entry in source["files"]:
        path = ROOT / entry["path"]
        path.resolve().relative_to(ROOT)
        if path.is_symlink() or not path.is_file():
            raise ValueError("source path unavailable")
        data = path.read_bytes()
        files.append({"path": entry["path"], "size": len(data), "sha256": hashlib.sha256(data).hexdigest()})
    (evidence / "source-manifest.json").write_text(json.dumps({"files": files}, indent=2) + "\n")
    label = "acp.verification=" + record["run"]
    base = ["docker", "run", "--rm", "--label", label, "-v", f"{ROOT}:{ROOT}", "-w", str(ROOT)]
    def stage(name, command):
        print("starting " + name, flush=True)
        with (evidence / (name + ".log")).open("w") as output:
            result = submit(evidence, record, "container", record["run"] + "-" + name,
                lambda: subprocess.run(base + ["--name", record["run"] + "-" + name] + command,
                    stdout=output, stderr=subprocess.STDOUT, timeout=1200))
        record["stages"][name] = result.returncode
        save_record(evidence, record)
        print(name + " exit=" + str(result.returncode), flush=True)
        if result.returncode:
            raise RuntimeError(name + " failed")
    try:
        python_path = ":".join(str(ROOT / name) for name in ("executor", "runner", "scripts", "executor/tests"))
        if "python" in args.stages:
            stage("python", ["--network", "none", "-e", "PYTHONPATH=" + python_path, "--entrypoint", "python", args.image,
                "-m", "pytest", *args.python_files, "-q", "--tb=short",
                "--basetemp=" + str(owners / "python"), "--junitxml=" + str(owners / "python.xml")])
        if {"go", "docker"} & set(args.stages):
            network = record["run"]
            submit(evidence, record, "network", network, lambda: docker("network", "create", "--internal", "--label", label, network))
            submit(evidence, record, "container", network + "-db", lambda: docker("run", "-d", "--name", network + "-db", "--label", label,
                "--network", network, "--network-alias", "postgres", "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=acp_test", POSTGRES))
            for _ in range(60):
                if docker("exec", network + "-db", "pg_isready", "-U", "postgres", check=False).returncode == 0:
                    break
                time.sleep(.25)
            else:
                raise RuntimeError("PostgreSQL unavailable")
            env = ["--network", network, "-v", f"{args.module_cache.resolve()}:/gomod:ro", "-e", "GOMODCACHE=/gomod",
                   "-e", f"GOCACHE={ROOT}/build/go-build", "-e", "GOPROXY=off",
                   "-e", "ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable"]
            if "go" in args.stages:
                stage("go", env + [GO_IMAGE, "go", "test", "-json", "-race", "-tags=integration", "-count=1", "-run", args.go_run,
                                  "./internal/trace", "./internal/artifacts", "./internal/api", "./internal/service"])
            if "docker" in args.stages:
                stage("docker", env + ["--user", "0:0", "-v", "/var/run/docker.sock:/var/run/docker.sock",
                    "-e", "PYTHONPATH=" + python_path, "-e", "ACP_EXECUTOR_MODULE_ROOT=" + str(ROOT / "executor"),
                    "-e", "ACP_HARBOR_TESTS=1", "-e", "ACP_TRACE_TESTS=1", "-e", "ACP_HARBOR_EVIDENCE_ROOT=" + str(owners),
                    "-e", "ACP_TEST_EXECUTOR_IMAGE=" + args.image, "--entrypoint", "go", GO_IMAGE,
                    "test", "-json", "-race", "-tags=integration", "-count=1", "-run", args.docker_run, "./internal/service"])
        record["state"] = "passed"
    finally:
        if record["state"] == "running":
            record["state"] = "failed"
        cleanup(record)
        remaining = []
        for owner_file in owners.glob("owner-*/*/attempt/*/input/owner.json"):
            owner = json.loads(owner_file.read_text())
            for kind in ("container", "network", "volume"):
                ids = docker(kind, "ls", "-q", *(["--all"] if kind == "container" else []),
                    "--filter", "label=acp.deployment_id=" + owner["deployment_id"],
                    "--filter", "label=acp.owner_id=" + owner["owner_id"]).stdout.split()
                if ids:
                    remaining.append({"kind": kind, "ids": ids})
        record["remaining_execution_resources"] = remaining
        save_record(evidence, record)
        if record["cleanup_state"] != "cleaned" or remaining:
            raise RuntimeError("isolated resources require cleanup")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True)
    parser.add_argument("--evidence", required=True, type=Path)
    parser.add_argument("--module-cache", required=True, type=Path)
    parser.add_argument("--stages", nargs="+", choices=("python", "go", "docker"), default=["python", "go", "docker"])
    parser.add_argument("--go-run", default=GO_TESTS)
    parser.add_argument("--docker-run", default="TestHarborProductionCommitRollbackReimports|TestHarborCancelPreservesPublishedResult|TestHarborTrialCrashIndependentCleanup")
    parser.add_argument("--python-files", nargs="+", choices=("executor/tests/test_collect.py", "executor/tests/test_agent_contracts.py", "executor/tests/test_production_control.py", "executor/tests/test_lifecycle_evidence.py"), default=["executor/tests/test_collect.py", "executor/tests/test_agent_contracts.py", "executor/tests/test_production_control.py", "executor/tests/test_lifecycle_evidence.py"])
    main(parser.parse_args())

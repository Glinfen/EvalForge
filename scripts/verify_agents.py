"""Explicit isolated TASK-07 no-model Docker/PostgreSQL verification."""
import argparse
import copy
import hashlib
import json
import os
from pathlib import Path
import subprocess
import time
import uuid

from prepare_harbor_tasks import ROOT, catalog, install, json_bytes, write
from acp_executor.catalog import AGENTS
from acp_executor.evidence import digest
from prepare_patchloop import vnext_source_path
from verify_vnext_protocol import POSTGRES, cleanup, docker, save_record, submit

GO_IMAGE = "sha256:70d99c0d7bba1979cabc99398d165e593b2858ab81e4e199d2f467d0e3365d9a"
GO_TESTS = "TestHarborCredentials|TestV2SharedProtocol|TestExperimentPreparedAndRealGates|TestHTTPExperimentAtomicityAndReplay|TestPreflight"


def main(args):
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith("vnext-task07-"):
        raise ValueError("dedicated TASK-07 server checkout required")
    images = json.loads(args.images.read_text())
    prepared = Path(images["prepared_root"])
    evidence = args.evidence.resolve()
    evidence.relative_to(ROOT / "build")
    evidence.mkdir(parents=True, exist_ok=False)
    owners = evidence / "owners"
    owners.mkdir(mode=0o777)
    owners.chmod(0o777)  # New isolated test output, writable by container UID 10001.
    record = {"run": "acp-task07-" + uuid.uuid4().hex[:10], "real_model": False,
        "partial": set(args.stages) != {"docker", "python", "go"} or bool(args.docker_k or args.python_k) or args.go_run != GO_TESTS,
        "docker_selection": args.docker_k or "all",
        "python_selection": args.python_k or "all",
        "go_selection": args.go_run,
        "state": "running", "images": images, "resources": [], "stages": {}}
    # Preserve the actual reviewed file bytes after any acceptance fixes, while
    # retaining the initial upload manifest as a separate historical record.
    if args.source_manifest:
        source = json.loads(args.source_manifest.read_text("utf-8"))
        files = []
        for entry in source["files"]:
            path = ROOT / entry["path"]
            path.resolve().relative_to(ROOT)
            if path.is_symlink() or not path.is_file():
                raise ValueError("source manifest must contain regular files")
            raw = path.read_bytes()
            files.append({"path": entry["path"], "size": len(raw), "sha256": hashlib.sha256(raw).hexdigest()})
        record["source_sha256"] = digest(files)
        write(evidence / "source-manifest.json", json_bytes({"files": files, "source_sha256": record["source_sha256"]}))
    label = "acp.verification=" + record["run"]
    base = ["docker", "run", "--rm", "--label", label, "-v", f"{ROOT}:{ROOT}", "-w", str(ROOT)]
    def stage(name, command, timeout=1200):
        print("starting " + name, flush=True)
        with (evidence / (name + ".log")).open("w") as log:
            result = submit(evidence, record, "container", record["run"] + "-" + name,
                lambda: subprocess.run(base + ["--name", record["run"] + "-" + name] + command,
                    stdout=log, stderr=subprocess.STDOUT, timeout=timeout))
        record["stages"][name] = result.returncode
        save_record(evidence, record)
        if result.returncode:
            raise RuntimeError(name + " failed; inspect its log")
    try:
        python_path = os.pathsep.join([*(str(ROOT / name) for name in ("executor", "executor/tests", "runner", "scripts")),
            str(Path(images.get("patchloop_source", vnext_source_path())) / "src")])
        if "docker" in args.stages:
            stage("docker", ["--network", "none", "--user", "10001:10001", "--group-add", str(Path("/var/run/docker.sock").stat().st_gid),
                "-v", "/var/run/docker.sock:/var/run/docker.sock", "-e", "ACP_TASK07_DOCKER=1", "-e", "ACP_TASK07_PREPARED=" + str(prepared),
                "-e", "PYTHONPATH=" + python_path, "--entrypoint", "python", images["verification_image"], "-m", "pytest",
                "executor/tests/test_task_agents_docker.py", "-q", "--tb=short", "--maxfail=1", "-p", "no:cacheprovider",
                "--basetemp=" + str(owners / "docker"), "--junitxml=" + str(owners / "docker.xml")]
                + (["-k", args.docker_k] if args.docker_k else []))
        if "python" in args.stages:
            stage("python", ["--network", "none", "-e", "PYTHONPATH=" + python_path,
                "--entrypoint", "python", images["verification_image"], "-m", "pytest", "-q", "--tb=short",
                "executor/tests/test_registered_agents.py", "executor/tests/test_task_conversion.py",
                "executor/tests/test_patchloop_policy_source.py",
                "executor/tests/test_production_control.py", "executor/tests/test_harbor_environment.py",
                "executor/tests/test_lifecycle_evidence.py", "executor/tests/test_watchdog_cleanup.py",
                "--basetemp=" + str(owners / "python"), "--junitxml=" + str(owners / "python.xml")]
                + (["-k", args.python_k] if args.python_k else []))
        if "go" in args.stages:
            network = record["run"]
            submit(evidence, record, "network", network, lambda: docker("network", "create", "--internal", "--label", label, network))
            submit(evidence, record, "container", network + "-db", lambda: docker("run", "-d", "--name", network + "-db", "--label", label,
                "--network", network, "--network-alias", "postgres", "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=acp_test", POSTGRES))
            for _ in range(60):
                if docker("exec", network + "-db", "pg_isready", "-U", "postgres", check=False).returncode == 0:
                    break
                time.sleep(.25)
            else:
                raise RuntimeError("isolated database unavailable")
            go = ["--network", network, "-v", f"{args.module_cache.resolve()}:/gomod:ro", "-e", "GOMODCACHE=/gomod", "-e", f"GOCACHE={ROOT}/build/go-build",
                "-e", "GOPROXY=off", "-e", "ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable"]
            stage("go", go + [GO_IMAGE, "go", "test", "-json", "-race", "-tags", "integration", "-count=1", "-run",
                args.go_run,
                "./internal/runner", "./internal/api", "./internal/service", "./internal/domain"])
            # A partial rerun does not certify a newly prepared catalog.
            if record["partial"]:
                record["state"] = "passed"
                return
            # Seed a generated catalog into a separate, otherwise empty schema.
            proof = evidence / "preparation-proof.json"
            write(proof, json_bytes({"state": "passed", "real_model": False, "stages": record["stages"], "images": images}))
            profile_base = json.loads((ROOT / "testdata/vnext/protocol/profile.json").read_text())
            profiles = []
            for kind, (version, adapter) in AGENTS.items():
                config = copy.deepcopy(profile_base)
                config.update(agent_kind=kind, provider="fixture", model="fixture-model", credential_ref="ACP_FIXTURE_API_KEY", executor_image=images["executor_image"])
                config["network"] = True  # The bundled native SWE-rebench verifier declares public access.
                config["versions"].update(agent=version, adapter=adapter)
                config["model_parameters"]["reasoning_effort"] = "high"
                config["budget"].update(agent_ms=60000, verifier_ms=180000, hard_ms=300000, max_cost_usd="1.00")
                profiles.append({"name": kind + "-loopback-preparation", "revision": images["executor_image"][7:19], "config": config})
            catalog_path = evidence / "catalog.json"
            catalog([prepared / "mvp", prepared / "real"], profiles, proof, catalog_path)
            for folder in (prepared / "mvp", prepared / "real"):
                install(folder, evidence / "data")
            seed_env = ["-e", "ACP_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable"]
            stage("migrate", go + seed_env + [GO_IMAGE, "go", "run", "./cmd/migrate"])
            stage("seed", go + seed_env + [GO_IMAGE, "go", "run", "./cmd/seed", "--catalog-v2", str(catalog_path)])
        record["state"] = "passed"
    except BaseException as exc:
        record["state"] = "failed"
        record["error"] = {"type": type(exc).__name__, "message": str(exc)}
        raise
    finally:
        cleanup(record)
        remaining = []
        try:
            for path in owners.glob("docker/test*/owner-*/owner.json"):
                owner = json.loads(path.read_text("utf-8"))
                for kind in ("container", "network", "volume"):
                    listing = docker(kind, "ls", "-q", *(["--all"] if kind == "container" else []),
                        "--filter", "label=acp.deployment_id=" + owner["deployment_id"],
                        "--filter", "label=acp.owner_id=" + owner["owner_id"]).stdout.strip()
                    if listing:
                        remaining.append({"owner": owner, "kind": kind, "resources": listing.splitlines()})
            record["remaining_execution_resources"] = remaining
            if remaining:
                record["cleanup_state"] = "cleanup_required"
        except Exception as exc:
            record["cleanup_state"] = "cleanup_required"
            record["inventory_error"] = type(exc).__name__
        save_record(evidence, record)
        if record["cleanup_state"] != "cleaned":
            raise RuntimeError("cleanup unconfirmed; inspect evidence")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--images", type=Path, required=True)
    parser.add_argument("--evidence", type=Path, required=True)
    parser.add_argument("--module-cache", type=Path, required=True)
    parser.add_argument("--source-manifest", type=Path, help="reviewed source file allowlist; records current bytes")
    parser.add_argument("--docker-k", default="", help="targeted pytest selection; cannot certify a full preparation")
    parser.add_argument("--python-k", default="", help="targeted pytest selection; cannot certify a full preparation")
    parser.add_argument("--go-run", default=GO_TESTS, help="targeted Go test regex; a custom selection cannot certify full preparation")
    parser.add_argument("--stages", nargs="+", choices=("docker", "python", "go"), default=["docker", "python", "go"])
    main(parser.parse_args())

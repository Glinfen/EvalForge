"""TASK-04: isolated PostgreSQL and read-only Docker image probes; no models."""
import json
import os
import subprocess
import sys
import time
import uuid
from pathlib import Path

from verify_vnext_protocol import GO_IMAGE, POSTGRES, cleanup, docker, save_record, submit

ROOT = Path(__file__).resolve().parents[1]


def main(task="04", packages=None, required_tests=None):
    if task not in {"04", "05"} or ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith(f"vnext-task{task}-"):
        raise SystemExit(f"requires dedicated TASK-{task} server checkout")
    evidence = ROOT / "build/evidence"
    evidence.mkdir(parents=True, exist_ok=True)
    name = f"acp-task{task}-" + uuid.uuid4().hex[:10]
    label = "acp.verification=" + name
    record = {"run": name, "postgres": POSTGRES, "source_sha256": os.environ["ACP_SOURCE_SHA256"], "resources": []}
    failed = False
    try:
        go_image = json.loads(docker("image", "inspect", GO_IMAGE).stdout)[0]["Id"]
        record["go_image"] = go_image
        submit(evidence, record, "network", name,
               lambda: docker("network", "create", "--internal", "--label", label, name))
        submit(evidence, record, "container", name+"-db",
               lambda: docker("run", "-d", "--name", name+"-db", "--label", label, "--network", name,
                              "--network-alias", "postgres", "-e", "POSTGRES_HOST_AUTH_METHOD=trust",
                              "-e", "POSTGRES_DB=acp_test", POSTGRES))
        for _ in range(60):
            if docker("exec", name+"-db", "pg_isready", "-h", "127.0.0.1", "-U", "postgres", check=False).returncode == 0:
                break
            time.sleep(0.25)
        else:
            raise RuntimeError("isolated PostgreSQL not ready")
        for directory in ("go-mod/cache", "go-build"):
            (ROOT / "build" / directory).mkdir(parents=True, exist_ok=True)
        selected_packages = packages or ["./cmd/api", "./cmd/worker", "./cmd/seed", "./internal/config", "./internal/domain", "./internal/store", "./internal/service", "./internal/api"]
        command = ["docker", "run", "--rm", "--name", name+"-go", "--label", label, "--network", name,
                   "-v", f"{ROOT}:/src", "-v", "/var/run/docker.sock:/var/run/docker.sock", "-w", "/src",
                   "-e", "GOMODCACHE=/src/build/go-mod", "-e", "GOCACHE=/src/build/go-build", "-e", "GOPROXY=off",
                   "-e", "GIN_MODE=release", "-e", f"ACP_READINESS_TEST_IMAGE={go_image}",
                   "-e", "ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable",
                   go_image, "go", "test", "-json", "-race", "-tags", "integration", "-count=1", *selected_packages]
        print(f"starting TASK-{task} database/API/worker verification", flush=True)
        with (evidence / "go.log").open("w") as output:
            process = submit(evidence, record, "container", name+"-go",
                             lambda: subprocess.run(command, stdout=output, stderr=subprocess.STDOUT, timeout=1200))
        record["go_exit_code"] = process.returncode
        events = [json.loads(line) for line in (evidence / "go.log").read_text().splitlines() if line.startswith("{")]
        required = required_tests or {"TestCatalogRegistrationAtomicity", "TestCatalogWorkerPreflightHTTP", "TestSeedCatalogMode", "TestReadinessLinuxResources"}
        passed = {e.get("Test") for e in events if e.get("Action") == "pass"}
        record["required_tests_passed"] = sorted(required & passed)
        record["skipped_tests"] = [e["Package"]+":"+e["Test"] for e in events if e.get("Action") == "skip" and e.get("Test")]
        if process.returncode or not required <= passed:
            raise RuntimeError("catalog verification failed; inspect go.log")
        print("catalog verification passed", flush=True)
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
            print("cleanup unconfirmed; inspect verification.json", file=sys.stderr, flush=True)
            if not failed:
                raise RuntimeError("verification resources require cleanup")


if __name__ == "__main__":
    main()

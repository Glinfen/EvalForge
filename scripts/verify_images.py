"""No-model smoke check of built images, startup errors, and Go -> Python input."""
from __future__ import annotations

import argparse
import json
import subprocess
import tempfile
import time
from pathlib import Path
from uuid import uuid4

ROOT = Path(__file__).resolve().parents[1]


def docker(*args, check=True):
    result = subprocess.run(["docker", *args], capture_output=True, text=True, check=False)
    if check and result.returncode:
        message = (result.stdout + result.stderr).replace("verification-only-nonsecret-token", "[REDACTED]")
        raise RuntimeError(f"docker {args[0]} failed ({result.returncode}): {message[-2000:]}")
    return result


def verify_services(api, worker, runner, runner_id, data):
    db = ["--network", "acp-task0103", "-e", "ACP_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable"]
    # Explicit commands only: API and Worker never migrate implicitly.
    for _ in range(2):
        docker("run", "--rm", *db, "--entrypoint", "migrate", api)
        docker("run", "--rm", *db, "-e", f"ACP_RUNNER_IMAGE={runner_id}", "--entrypoint", "seed", api)
    token = "verification-only-nonsecret-token"
    service = [*db, "-e", "ACP_ENV=production", "-e", f"ACP_API_TOKEN={token}",
               "-e", "ACP_DATA_ROOT=/data", "-v", f"{data}:/data"]
    for env, expected in (("ACP_API_TOKEN=", "ACP_API_TOKEN"), ("ACP_DATA_ROOT=/missing", "ACP_DATA_ROOT")):
        bad = docker("run", "--rm", *service, "-e", env, api, check=False)
        assert bad.returncode != 0 and expected in bad.stdout + bad.stderr
        assert token not in bad.stdout + bad.stderr
    # Empty database must fail before listening; there is no implicit migration.
    unmigrated = "acp_unmigrated_" + uuid4().hex
    docker("exec", "acp-task0103-db", "psql", "-U", "postgres", "-d", "postgres", "-c", f"CREATE DATABASE {unmigrated}")
    bad = docker("run", "--rm", *service, "-e", f"ACP_DATABASE_URL=postgres://postgres@postgres/{unmigrated}?sslmode=disable", api, check=False)
    assert bad.returncode != 0 and "run migrate" in bad.stdout
    docker("exec", "acp-task0103-db", "psql", "-U", "postgres", "-d", "postgres", "-c", f"DROP DATABASE {unmigrated}")
    sock_gid = str(Path("/var/run/docker.sock").stat().st_gid)
    worker_args = [*service, "--group-add", sock_gid, "-v", "/var/run/docker.sock:/var/run/docker.sock"]
    missing = docker("run", "--rm", *worker_args, "-e", "ACP_RUNNER_IMAGE=sha256:"+"0"*64, worker, check=False)
    assert missing.returncode != 0 and "ACP_RUNNER_IMAGE" in missing.stdout
    created = []
    try:
        for name, args, image in (
            ("acp-task0103-api", [*service, "-e", "ACP_LISTEN_ADDR=0.0.0.0:8080"], api),
            ("acp-task0103-worker", [*worker_args, "-e", f"ACP_RUNNER_IMAGE={runner_id}"], worker),
        ):
            docker("run", "-d", "--name", name, "--label", "acp.verification=task0103", *args, image)
            created.append(name)
        for name in created:
            for _ in range(30):
                log = docker("logs", name).stdout
                if "listening" in log or "skeleton ready" in log:
                    break
                time.sleep(0.2)
            else:
                raise AssertionError(f"{name} did not become ready")
            assert token not in log
        # No host ports are exposed; the probe lives only on the test network.
        probe = "import urllib.request,json; assert json.load(urllib.request.urlopen('http://acp-task0103-api:8080/readyz'))['status']=='ready'"
        docker("run", "--rm", "--network", "acp-task0103", "--entrypoint", "python", runner, "-c", probe)
    finally:
        for name in created:
            docker("rm", "-f", name)
    print("service images passed: explicit migration/seed twice, startup validation, API readiness and Worker Docker CLI")


def verify_runner_image(runner, data):
    output, work = data / "output", data / "workspace"
    for path in (output, work):
        path.mkdir()
        path.chmod(0o777)
    docker("run", "--rm", "--network", "none", "--user", "0", "--entrypoint", "python",
           "-v", f"{data}:/data", runner, "-c",
           "import os; os.chown('/data/output',10001,10001); os.chown('/data/workspace',10001,10001)")
    request = ROOT / "build/go-run-input.json"
    assert request.is_file(), "run verify_go.sh first to export the actual Go snapshot"
    run_args = ["run", "--rm", "--init", "--network", "none", "--read-only", "--cap-drop", "ALL",
                "--security-opt", "no-new-privileges", "--tmpfs", "/tmp:rw,nosuid,size=64m",
                "-v", f"{request}:/input/run.json:ro", "-v", f"{output}:/output", "-v", f"{work}:/workspace",
                runner, "--input", "/input/run.json", "--output", "/output"]
    completed = docker(*run_args)
    result = json.loads(completed.stdout)
    assert (result["state"], result["verdict"], result["source_kind"]) == ("succeeded", "passed", "fake"), result
    def output_hashes():
        probe = "from pathlib import Path; import hashlib,json; print(json.dumps({p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in Path('/output').iterdir()}))"
        return json.loads(docker("run", "--rm", "--network", "none", "--read-only", "--entrypoint", "python",
                                 "-v", f"{output}:/output:ro", runner, "-c", probe).stdout)
    before = output_hashes()
    docker(*run_args)
    after = output_hashes()
    assert before == after
    assert (work / ".patchloop/fake-starts.log").read_text().splitlines() == ["started"]
    assert result["cost_usd"] is None
    print("runner image passed: Go snapshot, read-only fake runner, one Agent start, result reuse and unknown cost")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runner-only", action="store_true")
    args = parser.parse_args()
    if not str(ROOT).startswith("/data/agent-control-plane/"):
        raise SystemExit("run only in the authorized server directory")
    api, worker, runner = "acp-api:task0103", "acp-worker:task0103", "acp-runner:task0103"
    runner_id = docker("image", "inspect", "--format", "{{.Id}}", runner).stdout.strip()
    data = Path(tempfile.mkdtemp(prefix="image-smoke-", dir=ROOT / "build"))
    data.chmod(0o777)
    if not args.runner_only:
        verify_services(api, worker, runner, runner_id, data)
    verify_runner_image(runner, data)


if __name__ == "__main__":
    main()

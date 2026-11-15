"""Provision and clean only an isolated offline suite's PostgreSQL/network."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import time
import uuid
import sys

ROOT = Path(__file__).resolve().parents[1]
POSTGRES = "postgres:18.0-bookworm@sha256:3f55f8895c4ed50603e2fbdfc72fffeeaba3173321fee5cb825bbbeb30d9d854"


def docker(*args, check=True):
    p = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=40)
    if check and p.returncode:
        raise RuntimeError(f"Docker {args[0]} failed")
    return p


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mode", choices=("all", "go", "docker", "recovery", "python", "vnext"), default="all")
    parser.add_argument("--suite", choices=("db", "lifecycle", "browser", "deployment", "performance", "fault"), default="db")
    parser.add_argument("--plan", type=Path)
    parser.add_argument("--case", action="append")
    parser.add_argument("--module-cache", type=Path)
    args = parser.parse_args()
    if args.mode == "vnext":
        command = [sys.executable, str(ROOT / "scripts/verify_vnext.py"), "--suite", args.suite]
        if args.module_cache: command += ["--module-cache", str(args.module_cache)]
        if args.plan: command += ["--plan", str(args.plan)]
        for case in args.case or []: command += ["--case", case]
        raise SystemExit(subprocess.run(command, cwd=ROOT).returncode)
    if args.case or args.module_cache or args.plan or args.suite != "db":
        parser.error("suite/case/plan/module-cache require --mode vnext")
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith(("task-08-09-", "ci-")):
        raise SystemExit("run only in the dedicated server/CI directory")
    name = "acp-offline-" + uuid.uuid4().hex[:8]
    label = "acp.verification=" + name
    created = []
    try:
        docker("network", "create", "--internal", "--label", label, name)
        created.append(("network", name))
        docker("run", "-d", "--name", name + "-db", "--label", label, "--network", name, "--network-alias", "postgres",
               "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=acp_test", POSTGRES)
        created.append(("container", name + "-db"))
        for _ in range(40):
            if docker("exec", name + "-db", "pg_isready", "-h", "127.0.0.1", "-U", "postgres", check=False).returncode == 0:
                break
            time.sleep(0.25)
        else:
            raise RuntimeError("test database not ready")
        temp = ROOT / "build/test-tmp"
        if not temp.exists():
            temp.mkdir(parents=True)
            temp.chmod(0o777)  # this test-only directory is used by service UID 10001
        env = {**os.environ, "ACP_TEST_DOCKER_NETWORK": name, "ACP_TEST_RUN_NAME": name}
        subprocess.run(["sh", "scripts/verify_offline.sh", args.mode], cwd=ROOT, env=env, check=True)
    finally:
        for kind, resource in reversed(created):
            info = json.loads(docker(kind, "inspect", resource).stdout)[0]
            labels = info["Config"]["Labels"] if kind == "container" else info["Labels"]
            if labels.get("acp.verification") != name:
                raise RuntimeError("test cleanup ownership mismatch")
            docker("rm", "-f", "-v", resource) if kind == "container" else docker("network", "rm", resource)


if __name__ == "__main__":
    main()

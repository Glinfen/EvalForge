"""Fresh, isolated Compose acceptance. Runs no models and never prunes globally."""
from __future__ import annotations
import argparse
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import socket
import subprocess
import time
import uuid
from demo import APIError, Client

ROOT = Path(__file__).resolve().parents[1]
STATE = ROOT / "build/acceptance-state.json"
ENV_FILE = ROOT / ".env.acceptance"
WORKER_ENV = ROOT / ".env.acceptance.worker"
DIAGNOSTIC_SECRETS = []


def redact(text):
    for secret in DIAGNOSTIC_SECRETS:
        text = text.replace(secret, "[redacted]")
    return text


def run(args, env=None, timeout=90, check=True):
    p = subprocess.run(args, cwd=ROOT, env=env, capture_output=True, text=True, timeout=timeout)
    if check and p.returncode:
        raise RuntimeError(f"{args[0]} {args[1]} failed with exit {p.returncode}: " + redact(p.stderr[-4000:]))
    return p


def controlled_environment():
    # Shell variables take precedence over --env-file. Never let the caller
    # select another project, override file, data root, or deployment identity.
    return {k: v for k, v in os.environ.items() if not k.startswith(("ACP_", "COMPOSE_"))}


def docker(*args, **kw):
    return run(["docker", *args], env=controlled_environment(), **kw)


def validate_state(state):
    project = state["project"]
    if (not re.fullmatch(r"acp-acceptance-[a-z0-9-]+", project)
            or project != "acp-" + state["deployment_id"]
            or Path(state["env_file"]) != ENV_FILE):
        raise RuntimeError("invalid acceptance ownership state")


def compose(state, *args, **kw):
    validate_state(state)
    return docker("compose", "--project-name", state["project"], "--project-directory", str(ROOT),
                  "--file", str(ROOT / "compose.yaml"), "--env-file", str(ENV_FILE), *args, **kw)


def checked_config(state):
    config = json.loads(compose(state, "config", "--format", "json").stdout)
    if config["name"] != state["project"]:
        raise RuntimeError("Compose project mismatch")
    resources = {}
    for kind in ("volumes", "networks"):
        resources[kind] = set()
        for key, resource in config.get(kind, {}).items():
            name = resource.get("name")
            if (resource.get("external") or name != state["project"] + "_" + key
                    or resource.get("labels", {}).get("acp.stack_id") != state["deployment_id"]):
                raise RuntimeError("Compose resource ownership mismatch")
            resources[kind].add(name)
    for service in config["services"].values():
        # The runner-image profile is build-only and is never started here.
        if service.get("profiles") == ["build"]:
            continue
        if service.get("labels", {}).get("acp.stack_id") != state["deployment_id"]:
            raise RuntimeError("Compose service ownership mismatch")
    for service in ("api", "worker"):
        mounts = config["services"][service].get("volumes", [])
        if not any(m.get("type") == "bind" and m["source"] == m["target"] == state["data_root"] for m in mounts):
            raise RuntimeError("Compose data root mismatch")
    return resources


def cleanup(state):
    resources = checked_config(state)
    project = state["project"]

    def check_labels(labels):
        if (not labels or labels.get("com.docker.compose.project") != project
                or labels.get("acp.stack_id") != state["deployment_id"]):
            raise RuntimeError("Compose cleanup ownership mismatch")

    ids = docker("ps", "-aq", "--filter", "label=com.docker.compose.project=" + project).stdout.split()
    mounted_volumes = set()
    for cid in ids:
        info = json.loads(docker("inspect", cid).stdout)[0]
        check_labels(info["Config"].get("Labels"))
        mounted_volumes.update(m["Name"] for m in info.get("Mounts", []) if m["Type"] == "volume")
    # A previous down may have removed every container but left its DB volume.
    # Check both configured names and labelled leftovers before any deletion.
    checked_volumes = set()
    for kind, names in resources.items():
        command = kind[:-1]
        existing = set(docker(command, "ls", "--format", "{{.Name}}").stdout.split())
        owned = set(docker(command, "ls", "--format", "{{.Name}}", "--filter",
                           "label=com.docker.compose.project=" + project).stdout.split())
        targets = (names & existing) | owned
        for name in targets:
            info = json.loads(docker(command, "inspect", name).stdout)[0]
            check_labels(info.get("Labels"))
        if kind == "volumes":
            checked_volumes = targets
    if not mounted_volumes <= checked_volumes:
        raise RuntimeError("Compose container has an unowned volume")
    # Quiesce producers before taking the runner snapshot. Detached runners
    # survive Compose teardown, including launches during graceful shutdown.
    # Keep PostgreSQL and the ownership/config files until this barrier passes.
    compose(state, "stop", "api", "worker", timeout=90)
    controllers = compose(state, "ps", "--all", "--quiet", "api", "worker").stdout.split()
    for cid in controllers:
        info = json.loads(docker("inspect", cid).stdout)[0]
        check_labels(info["Config"].get("Labels"))
        status = info["State"]
        if (status["Running"] or status["Restarting"]
                or status["Status"] not in {"created", "exited", "dead"}):
            raise RuntimeError("API/Worker shutdown not confirmed; acceptance resources retained")
    # All attempts must have reached a confirmed terminal state first.
    runners = docker("ps", "-aq", "--filter", "label=acp.deployment_id=" + state["deployment_id"]).stdout.split()
    if runners:
        raise RuntimeError("runner containers remain; API/Worker are stopped; restart this owned deployment "
                           "to finish/cancel its attempts, then retry cleanup")
    compose(state, "down", "--volumes", "--remove-orphans", timeout=90)
    ENV_FILE.unlink()
    WORKER_ENV.unlink()
    STATE.unlink()


def check_history(client, evidence):
    attempt = client.request("GET", "/api/v1/attempts/" + evidence["attempt_id"])
    assert attempt["state"] == "succeeded"
    for name, expected in evidence["artifact_sha256"].items():
        data = client.request("GET", f"/api/v1/attempts/{evidence['attempt_id']}/artifacts/{name}", raw=True)
        assert hashlib.sha256(data).hexdigest() == expected
    assert client.request("GET", "/api/v1/evaluation-batches/" + evidence["batch_ids"][0])["state"] == "completed"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--keep", action="store_true", help="retain only for an in-session Swagger UI check; then --cleanup")
    parser.add_argument("--cleanup", action="store_true")
    parser.add_argument("--api-image", default="acp-api:mvp")
    parser.add_argument("--worker-image", default="acp-worker:mvp")
    parser.add_argument("--runner-image", default="acp-runner:mvp")
    args = parser.parse_args()
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith(("task-08-09-", "ci-")):
        raise SystemExit("run only in the dedicated Linux server/CI directory")
    if args.cleanup:
        cleanup(json.loads(STATE.read_text()))
        print("Owned Compose containers, database volume, network and temporary credential files removed")
        return
    if STATE.exists() or ENV_FILE.exists() or WORKER_ENV.exists():
        raise SystemExit("previous acceptance state/config exists; inspect or clean it explicitly")
    suffix = uuid.uuid4().hex[:8]
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        api_port = listener.getsockname()[1]
    project = "acp-acceptance-" + suffix
    deployment = "acceptance-" + suffix
    runner = docker("image", "inspect", "--format", "{{.Id}}", args.runner_image).stdout.strip()
    api_image = docker("image", "inspect", "--format", "{{.Id}}", args.api_image).stdout.strip()
    worker_image = docker("image", "inspect", "--format", "{{.Id}}", args.worker_image).stdout.strip()
    data = ROOT / "build" / ("deployment-data-" + suffix)
    data.mkdir(parents=True)
    docker("run", "--rm", "--network", "none", "--user", "0", "--entrypoint", "python", "-v", f"{data}:/data", runner,
           "-c", "import os;os.chown('/data',10001,10001);os.chmod('/data',0o750)")
    token, password, dummy_provider = [secrets.token_hex(24) for _ in range(3)]
    DIAGNOSTIC_SECRETS.extend((token, password, dummy_provider))
    values = {"ACP_COMPOSE_PROJECT": project, "ACP_DEPLOYMENT_ID": deployment, "ACP_ENV": "production", "ACP_DATA_ROOT": str(data),
              "ACP_POSTGRES_PASSWORD": password, "ACP_DATABASE_URL": "postgres://acp:" + password + "@postgres:5432/acp?sslmode=disable",
              "ACP_API_TOKEN": token, "ACP_API_PORT": str(api_port), "ACP_DOCKER_GID": str(Path("/var/run/docker.sock").stat().st_gid),
              "ACP_RUNNER_IMAGE": runner, "ACP_REAL_RUNS_ENABLED": "false", "ACP_WORKER_CONCURRENCY": "2", "ACP_RUNNER_CREDENTIAL_ENVS": "",
              "ACP_API_IMAGE": api_image, "ACP_WORKER_IMAGE": worker_image, "ACP_WORKER_ENV_FILE": str(WORKER_ENV)}
    values.update(ACP_API_METRICS_ADDR="0.0.0.0:9090", ACP_WORKER_METRICS_ADDR="0.0.0.0:9091", ACP_V2_SUBMISSIONS_ENABLED="false", ACP_EXECUTION_CAPACITY="2", ACP_GRADE_CAPACITY="1")
    for path, content in ((ENV_FILE, "".join(k + "=" + v + "\n" for k, v in values.items())), (WORKER_ENV, "TEST_PROVIDER_API_KEY=" + dummy_provider + "\n")):
        with path.open("x") as file:
            file.write(content)
        path.chmod(0o600)
    state = {"project": project, "deployment_id": deployment, "data_root": str(data), "env_file": str(ENV_FILE)}
    STATE.write_text(json.dumps(state))
    env = {**controlled_environment(), **values, "ACP_API_URL": "http://127.0.0.1:" + str(api_port)}
    evidence_dir = ROOT / "build/acceptance" / suffix
    evidence_dir.mkdir(parents=True)
    success = False
    try:
        preflight = run(["sh", "scripts/preflight.sh"], env=env).stdout
        (evidence_dir / "preflight.json").write_text(preflight)
        checked_config(state)
        compose(state, "up", "-d", "--wait", "postgres")
        for _ in range(2):
            compose(state, "run", "--rm", "migrate")
            compose(state, "run", "--rm", "seed")
        compose(state, "up", "-d", "--wait", "api", "worker")
        services = {}
        for service in ("api", "worker", "postgres"):
            cid = compose(state, "ps", "-q", service).stdout.strip()
            info = json.loads(docker("inspect", cid).stdout)[0]
            services[service] = cid
            if service in {"api", "worker"}:
                mount = next(m for m in info["Mounts"] if m["Destination"] == str(data))
                assert mount["Source"] == str(data) and mount["RW"] == (service == "worker")
                has_socket = any(m["Destination"] == "/var/run/docker.sock" for m in info["Mounts"])
                assert has_socket == (service == "worker")
            if service != "worker":
                assert not any(v.startswith("TEST_PROVIDER_API_KEY=") for v in info["Config"]["Env"])
            if service == "api":
                expected_port = [{"HostIp": "127.0.0.1", "HostPort": str(api_port)}]
                assert info["HostConfig"]["PortBindings"]["8080/tcp"] == expected_port
                assert set(info["HostConfig"]["PortBindings"]) == {"8080/tcp"}, "metrics must remain internal"
                assert info["NetworkSettings"]["Ports"].get("8080/tcp") == expected_port, "host port was not actually published"
            else:
                assert not info["HostConfig"]["PortBindings"]
        smoke_dir = evidence_dir / "smoke"
        run(["python3", "scripts/smoke.py", "--mode", "fake", "--output-dir", str(smoke_dir)], env=env, timeout=120)
        evidence = json.loads((smoke_dir / "evidence.json").read_text())
        client = Client(env["ACP_API_URL"], token)
        for path in ("/", "/experiments", "/attempts/fixture"):
            assert b'<div id="root">' in client.request("GET", path, raw=True, auth=False)
        page = client.request("GET", "/experiments", raw=True, auth=False).decode()
        assets = re.findall(r'(?:src|href)="(/assets/[^\"]+)"', page)
        assert assets and all(client.request("GET", asset, raw=True, auth=False) for asset in assets)
        for service, port in (("api", 9090), ("worker", 9091)):
            metrics = compose(state, "exec", "-T", "api", "healthcheck", "--metrics", f"http://{service}:{port}/metrics").stdout
            assert "acp_execution_active_owners" in metrics and "acp_trace_query_seconds" in metrics
            assert all(secret not in metrics for secret in (token, password, dummy_provider))
            (evidence_dir / (service + "-metrics.prom")).write_text(metrics)
        for name in evidence["artifact_sha256"]:
            artifact = client.request("GET", f"/api/v1/attempts/{evidence['attempt_id']}/artifacts/{name}", raw=True)
            assert all(secret.encode() not in artifact for secret in (token, password, dummy_provider))
        for path in ("/api/v1/tasks", f"/api/v1/attempts/{evidence['attempt_id']}/artifacts/agent.json"):
            try:
                client.request("GET", path, auth=False)
                raise AssertionError("unauthenticated business route accepted")
            except APIError as error:
                assert str(error).startswith("HTTP 401")
        docs = client.request("GET", "/docs", raw=True, auth=False)
        spec = client.request("GET", "/openapi.json", auth=False)
        assert b"swagger-ui-dist@5.34.0" in docs and token.encode() not in docs
        assert spec["components"]["securitySchemes"]["bearer"]["scheme"] == "bearer"
        assert "/api/v1/attempts/{id}/artifacts/{name}" in spec["paths"]
        (evidence_dir / "openapi.json").write_text(json.dumps(spec, indent=2))
        # All three processes restart against the same named DB volume/data root.
        compose(state, "stop", "worker", "api", "postgres", timeout=90)
        compose(state, "up", "-d", "--wait", "postgres", "api", "worker")
        check_history(client, evidence)
        # Deleting retained River jobs must not delete business results/artifacts.
        compose(state, "exec", "-T", "postgres", "psql", "-U", "acp", "-d", "acp", "-c", "DELETE FROM river_job WHERE state IN ('completed','cancelled','discarded')")
        check_history(client, evidence)
        ids = [evidence["attempt_id"], evidence["retry_attempt_id"], *evidence["batch_attempt_ids"]]
        count_script = "import json,sys;from pathlib import Path;ids=json.loads(sys.argv[1]);assert all((Path(sys.argv[2])/i/'workspace/.patchloop/fake-starts.log').read_text().splitlines()==['started'] for i in ids);print(len(ids))"
        count = docker("run", "--rm", "--network", "none", "--read-only", "-v", f"{data}:{data}:ro", "--entrypoint", "python", runner, "-c", count_script, json.dumps(ids), str(data)).stdout.strip()
        assert int(count) == 14
        for service in ("api", "worker"):
            log = compose(state, "logs", "--no-color", service).stdout
            assert all(secret not in log for secret in (token, password, dummy_provider))
            (evidence_dir / (service + ".log")).write_text(log)
        record = {"verified_at": datetime.now(timezone.utc).isoformat(), "deployment": state, "source_kind": "fake", "model_calls": 0,
                  "checks": ["fresh_compose", "repeat_migrate_seed", "loopback_binding", "mount_isolation", "http_smoke", "artifact_auth_hash", "spa_deep_links_assets", "internal_authenticated_metrics",
                             "restart_api_worker_postgres", "queue_history_independent", "secret_redaction", "fourteen_single_agent_starts"], "http_evidence": evidence}
        (evidence_dir / "deployment.json").write_text(json.dumps(record, indent=2))
        success = True
        print("Compose acceptance passed: HTTP, artifacts, batches, restart persistence and isolation; zero model calls")
    except Exception:
        log = redact(compose(state, "logs", "--no-color", check=False).stdout)
        (evidence_dir / "failure.log").write_text(log)
        print(log[-6000:])
        raise
    finally:
        if not args.keep or not success:
            cleanup(state)
    if args.keep:
        print("Retained only for in-session Swagger UI verification; run --cleanup afterwards")


if __name__ == "__main__":
    main()

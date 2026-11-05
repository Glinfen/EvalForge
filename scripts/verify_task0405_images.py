"""Server-only smoke check of API -> PostgreSQL/River -> fake Worker images."""
from __future__ import annotations

import hashlib
import json
import subprocess
import tempfile
import time
from datetime import datetime, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
NETWORK = "acp-task0405"
TOKEN = "verification-only-nonsecret-token"


def docker(*args: str, check: bool = True, input: str | None = None):
    result = subprocess.run(["docker", *args], capture_output=True, text=True,
                            input=input, timeout=90, check=False)
    if check and result.returncode:
        detail = (result.stdout + result.stderr).replace(TOKEN, "[REDACTED]")
        raise RuntimeError(f"docker {args[0]} failed: {detail[-2000:]}")
    return result


COMMON = '''
import json, os, time, urllib.request, urllib.error, uuid
base = "http://acp-task0405-api:8080"
token = os.environ["ACP_API_TOKEN"]
prefix = uuid.uuid4().hex
def call(method, path, body=None, key=None, status=200, auth=True):
    headers = {"Content-Type":"application/json"}
    if auth: headers["Authorization"] = "Bearer " + token
    if key: headers["Idempotency-Key"] = prefix + key
    request = urllib.request.Request(base + path, data=None if body is None else json.dumps(body).encode(), headers=headers, method=method)
    try: response = urllib.request.urlopen(request, timeout=10)
    except urllib.error.HTTPError as error: response = error
    data = json.load(response)
    assert response.status == status, (method, path, response.status, data)
    return data
assert call("GET", "/readyz")["status"] == "ready"
cancel_responses = call("GET", "/openapi.json")["paths"]["/api/v1/attempts/{id}/cancel"]["post"]["responses"]
assert all(cancel_responses[status]["content"] for status in ("200", "202"))
assert call("GET", "/api/v1/tasks", status=401, auth=False)["code"] == "unauthorized"
dataset = call("GET", "/api/v1/datasets")[0]
profile = next(p for p in call("GET", "/api/v1/profiles") if p["name"] == "fake_baseline")
body = {"dataset_version_id":dataset["id"], "case_id":dataset["cases"][0]["id"], "profile_id":profile["id"]}
def submit(key): return call("POST", "/api/v1/tasks", body, key, 202)
def done(attempt_id):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        result = call("GET", "/api/v1/attempts/" + attempt_id)
        if result["state"] in ("succeeded", "failed", "cancelled", "timed_out"): return result
        time.sleep(0.05)
    raise AssertionError("worker did not finalize attempt")
'''

QUEUED = '''
created = submit("queued")
cancel_path = "/api/v1/attempts/" + created["attempt_id"] + "/cancel"
cancelled = call("POST", cancel_path, status=202)
assert cancelled["state"] == "cancelled" and cancelled["cancel_requested_at"]
assert call("POST", cancel_path)["state"] == "cancelled"
assert submit("queued") == created
print(json.dumps({"queued_cancel":"passed", "task_id":created["task_id"]}))
'''

FLOW = '''
created = submit("flow")
first = done(created["attempt_id"])
assert (first["state"], first["verdict"], first["source_kind"]) == ("succeeded", "passed", "fake")
assert first["result"]["cost_usd"] is None and first["result"]["cost_status"] == "unknown"
assert len(first["artifacts"]) == 4
assert submit("flow") == created
retry_path = "/api/v1/tasks/" + created["task_id"] + "/retry"
retry = call("POST", retry_path, key="retry", status=202)
assert retry["attempt_id"] != created["attempt_id"]
second = done(retry["attempt_id"])
assert second["state"] == "succeeded" and second["ordinal"] == 2
assert second["input_sha256"] == first["input_sha256"]
assert call("POST", retry_path, {}, "retry", 202) == retry
task = call("GET", "/api/v1/tasks/" + created["task_id"])
assert len(task["attempts"]) == 2 and task["latest_attempt"]["id"] == retry["attempt_id"]
assert call("POST", "/api/v1/attempts/" + retry["attempt_id"] + "/cancel")["state"] == "succeeded"
page = call("GET", "/api/v1/tasks?state=succeeded&limit=1")
assert len(page["items"]) == 1
print(json.dumps({"task_id":created["task_id"], "attempt_ids":[created["attempt_id"], retry["attempt_id"]], "state":"succeeded", "source_kind":"fake", "idempotency":"passed", "retry":"passed", "history":"passed"}))
'''


def main(stage="task0405", extra_probe=None):
    prefixes = {"task0405": "task-04-05-", "task06": "task-06-", "task07": "task-07-"}
    if stage not in prefixes or ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith(prefixes[stage]):
        raise SystemExit("run only in the matching isolated server directory")
    network_name = f"acp-{stage}"
    api_name, worker_name = f"acp-{stage}-api", f"acp-{stage}-worker"
    images = {}
    for name in (f"acp-api:{stage}", f"acp-worker:{stage}", "acp-runner:task0103"):
        info = json.loads(docker("image", "inspect", name).stdout)[0]
        images[name] = {"id": info["Id"], "repo_digests": info.get("RepoDigests", []),
                        "os": info["Os"], "architecture": info["Architecture"]}
    api, worker, runner = [images[name]["id"] for name in images]
    for name in (api_name, worker_name):
        if docker("container", "inspect", name, check=False).returncode == 0:
            raise SystemExit(f"refusing to replace existing container: {name}")
    # The only database used here is on the isolated verification network.
    network = json.loads(docker("network", "inspect", network_name).stdout)[0]
    if not network["Internal"] or network["Labels"].get("acp.verification") != stage:
        raise SystemExit("unexpected verification network")
    db = ["--network", network_name, "-e", "ACP_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable"]
    docker("run", "--rm", *db, "--entrypoint", "migrate", api)
    docker("run", "--rm", *db, "-e", f"ACP_RUNNER_IMAGE={runner}", "--entrypoint", "seed", api)
    data = Path(tempfile.mkdtemp(prefix="image-smoke-", dir=ROOT / "build"))
    # Change ownership only of this run's newly created data root.
    docker("run", "--rm", "--network", "none", "--user", "0", "--entrypoint", "python",
           "-v", f"{data}:/data", runner, "-c", "import os; os.chown('/data',10001,10001); os.chmod('/data',0o750)")
    service = [*db, "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
               "-e", "ACP_ENV=production", "-e", f"ACP_API_TOKEN={TOKEN}", "-e", "ACP_DATA_ROOT=/data",
               "-e", "ACP_REAL_RUNS_ENABLED=false", "-e", f"ACP_DEPLOYMENT_ID={stage}"]
    created = []
    evidence = []

    def start(name, image, args, ready):
        docker("run", "-d", "--name", name, "--label", f"acp.verification={stage}", *service, *args, image)
        created.append(name)
        for _ in range(50):
            info = json.loads(docker("inspect", name).stdout)[0]
            assert not info["HostConfig"]["PortBindings"], "verification must not publish host ports"
            log = docker("logs", name)
            output = log.stdout + log.stderr
            assert TOKEN not in output
            if ready in output:
                return
            assert info["State"]["Running"], f"{name} stopped before readiness"
            time.sleep(0.2)
        raise AssertionError(f"{name} did not become ready")

    def probe(source):
        result = docker("run", "--rm", "-i", "--network", network_name, "--read-only", "--cap-drop", "ALL",
                        "-e", f"ACP_API_TOKEN={TOKEN}", "--entrypoint", "python", runner, "-", input=COMMON.replace("acp-task0405-api", api_name) + source)
        return json.loads(result.stdout)

    try:
        start(api_name, api, ["-v", f"{data}:/data:ro", "-e", "ACP_LISTEN_ADDR=0.0.0.0:8080"], "API listening")
        evidence.append(probe(QUEUED))
        gid = str(Path("/var/run/docker.sock").stat().st_gid)
        start(worker_name, worker,
              ["-v", f"{data}:/data", "--group-add", gid, "-v", "/var/run/docker.sock:/var/run/docker.sock",
               "-e", f"ACP_RUNNER_IMAGE={runner}", "-e", f"ACP_DOCKER_DATA_ROOT={data}"], "Worker ready")
        evidence.append(probe(FLOW))
        if extra_probe is not None:
            evidence.append(probe(extra_probe))
        if stage in {"task06", "task07"}:
            # Inspect Python runner's real workspace, not the Go fake output.
            inspection = '''import json,sys
from pathlib import Path
ids=json.loads(sys.argv[1])
for attempt in ids:
    assert (Path('/data')/attempt/'workspace/.patchloop/fake-starts.log').read_text().splitlines()==['started']
print(json.dumps({'python_agent_start_counts':[1 for _ in ids]}))
'''
            attempt_ids = [attempt for entry in evidence for attempt in entry.get("attempt_ids", [])]
            counts = docker("run", "--rm", "--network", "none", "--read-only", "-v", f"{data}:/data:ro",
                            "--entrypoint", "python", runner, "-c", inspection, json.dumps(attempt_ids))
            evidence.append(json.loads(counts.stdout))
        for name in created:
            docker("stop", "--time", "45", name)
            info = json.loads(docker("inspect", name).stdout)[0]
            assert info["State"]["ExitCode"] == 0, f"{name} did not shut down cleanly"
            log = docker("logs", name)
            assert TOKEN not in log.stdout + log.stderr
            (ROOT / "build" / f"{name}.log").write_text(log.stdout + log.stderr)
    finally:
        for name in reversed(created):
            docker("rm", "-f", name)
    files = sorted([ROOT / "go.mod", ROOT / "go.sum", ROOT / "docker/api.Dockerfile", ROOT / "docker/worker.Dockerfile", ROOT / "docker/runner.Dockerfile"] +
                   [p for folder in ("cmd", "internal", "migrations", "datasets") for p in (ROOT / folder).rglob("*") if p.is_file()])
    digests = {p.relative_to(ROOT).as_posix(): hashlib.sha256(p.read_bytes()).hexdigest() for p in files}
    record = {"schema_version": 1, "verified_at": datetime.now(timezone.utc).isoformat(), "images": images,
              "file_sha256": digests, "checks": evidence, "model_calls": 0, "runner": "Docker/Python fake" if stage in {"task06", "task07"} else "Go deterministic fake"}
    (ROOT / f"docker/{stage}-build.lock.json").write_text(json.dumps(record, indent=2) + "\n")
    print("API and Worker images passed: queued cancel, fake execution, replay, retry, history, read-only API mount and graceful shutdown")
    if extra_probe is not None:
        print("Batch images passed: two six-case batches, aligned comparison, planned denominator, unknown cost counts and raw CSV")


if __name__ == "__main__":
    main()

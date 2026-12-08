"""Submit and inspect EvalForge tasks and batches over HTTP. Reads ACP_API_TOKEN from the environment."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

TERMINAL = {"succeeded", "failed", "cancelled", "timed_out"}


class APIError(RuntimeError):
    def __init__(self, message, *, status=None, code=None):
        super().__init__(message)
        self.status = status
        self.code = code


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None  # never forward Authorization to another endpoint


class Client:
    def __init__(self, base=None, token=None):
        self.base = (base or os.environ.get("ACP_API_URL", "http://127.0.0.1:18080")).rstrip("/")
        url = urllib.parse.urlsplit(self.base)
        if url.scheme not in {"http", "https"} or not url.hostname or url.username or url.password or url.query or url.fragment or url.path:
            raise APIError("ACP_API_URL must be a plain HTTP(S) origin without credentials/query")
        self.token = token if token is not None else os.environ.get("ACP_API_TOKEN", "")
        if not self.token or self.token == "CHANGE_ME":
            raise APIError("ACP_API_TOKEN must be set in the environment")
        self.opener = urllib.request.build_opener(NoRedirect)

    def request(self, method, path, body=None, key=None, raw=False, auth=True):
        if not path.startswith("/") or path.startswith("//"):
            raise APIError("invalid relative API path")
        headers = {"Accept": "*/*" if raw else "application/json"}
        if auth:
            headers["Authorization"] = "Bearer " + self.token
        data = None if body is None else json.dumps(body).encode()
        if data is not None:
            headers["Content-Type"] = "application/json"
        if key:
            headers["Idempotency-Key"] = key
        request = urllib.request.Request(self.base + path, data=data, headers=headers, method=method)
        try:
            with self.opener.open(request, timeout=15) as response:
                payload = response.read(16 * 1024 * 1024 + 1)
                if len(payload) > 16 * 1024 * 1024:
                    raise APIError("API response exceeds the client limit")
        except urllib.error.HTTPError as error:
            # Keep the stable application code for callers. Never log the
            # response body, which can include server-echoed input.
            code = None
            with error:
                try:
                    payload = error.read(8193)
                    problem = json.loads(payload) if len(payload) <= 8192 else None
                    if isinstance(problem, dict) and isinstance(problem.get("code"), str):
                        code = problem["code"]
                except (ValueError, OSError):
                    pass
            raise APIError(f"HTTP {error.code}: request rejected", status=error.code, code=code) from None
        except (urllib.error.URLError, TimeoutError, OSError):
            raise APIError("API connection failed") from None
        if raw:
            return payload
        try:
            return json.loads(payload)
        except ValueError:
            raise APIError("API returned invalid JSON") from None

    def catalog(self, profile_name="fake_baseline", dataset_id=None, allow_real=False):
        datasets = self.request("GET", "/api/v1/datasets")
        profiles = self.request("GET", "/api/v1/profiles")
        dataset = next((d for d in datasets if dataset_id is None or d["id"] == dataset_id), None)
        profile = next((p for p in profiles if p["name"] == profile_name and p["enabled"]), None)
        if dataset is None or profile is None:
            raise APIError("registered dataset/profile not found")
        if profile["source_kind"] != "fake" and not allow_real:
            raise APIError("real profile requires an explicit --allow-real choice")
        return dataset, profile

    def poll(self, path, timeout=120):
        deadline = time.monotonic() + timeout
        while True:
            item = self.request("GET", path)
            if item["state"] in TERMINAL | {"completed"}:
                return item
            if time.monotonic() >= deadline:
                raise APIError("poll timed out; execution remains owned by the server")
            time.sleep(0.2)


def write_new(path, data):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("xb") as stream:
        stream.write(data)


def run_flow(client, output_dir):
    """Exercise public contracts; all scheduling and scoring stays on the server."""
    output = Path(output_dir)
    output.mkdir(parents=True, exist_ok=False)
    dataset, profile = client.catalog()
    prefix = uuid.uuid4().hex
    body = {"dataset_version_id": dataset["id"], "profile_id": profile["id"], "case_id": dataset["cases"][0]["id"]}
    created = client.request("POST", "/api/v1/tasks", body, prefix + "-task")
    first = client.poll("/api/v1/attempts/" + created["attempt_id"])
    assert first["source_kind"] == "fake" and first["state"] == "succeeded"
    assert client.request("POST", "/api/v1/tasks", body, prefix + "-task") == created
    artifact_hashes = {}
    for artifact in first["artifacts"]:
        payload = client.request("GET", f"/api/v1/attempts/{created['attempt_id']}/artifacts/{artifact['name']}", raw=True)
        digest = hashlib.sha256(payload).hexdigest()
        assert digest == artifact["sha256"] and len(payload) == artifact["size"]
        assert client.token.encode() not in payload
        artifact_hashes[artifact["name"]] = digest
        write_new(output / artifact["name"], payload)
    retry = client.request("POST", f"/api/v1/tasks/{created['task_id']}/retry", key=prefix + "-retry")
    retried = client.poll("/api/v1/attempts/" + retry["attempt_id"])
    assert retried["ordinal"] == 2 and retried["input_sha256"] == first["input_sha256"]
    cancel = client.request("POST", "/api/v1/tasks", body, prefix + "-cancel")
    client.request("POST", f"/api/v1/attempts/{cancel['attempt_id']}/cancel")
    cancelled = client.poll("/api/v1/attempts/" + cancel["attempt_id"])
    # A fast task may have committed before cancellation; the API must preserve it.
    assert cancelled["state"] in {"cancelled", "succeeded"}
    batches = []
    for name in ("fake_baseline", "fake_candidate"):
        _, selected = client.catalog(name, dataset["id"])
        batch = client.request("POST", "/api/v1/evaluation-batches", {"dataset_version_id": dataset["id"], "profile_id": selected["id"]}, prefix + "-" + name)
        batches.append(client.poll("/api/v1/evaluation-batches/" + batch["batch_id"]))
    comparison = client.request("GET", f"/api/v1/evaluation-batches/{batches[1]['id']}/compare?baseline_id={batches[0]['id']}")
    assert comparison["complete"] and comparison["source_kind"] == "fake"
    assert comparison["baseline"]["total"] == comparison["candidate"]["total"] == 6
    assert comparison["baseline"]["passed"] == 2 and comparison["candidate"]["passed"] == 5
    csv = client.request("GET", f"/api/v1/evaluation-batches/{batches[0]['id']}/results.csv", raw=True)
    write_new(output / "results.csv", csv)
    write_new(output / "comparison.json", json.dumps(comparison, indent=2).encode())
    write_new(output / "attempt.json", json.dumps(first, indent=2).encode())
    result = {"source_kind": "fake", "model_calls": 0, "task_id": created["task_id"], "attempt_id": created["attempt_id"],
              "retry_attempt_id": retry["attempt_id"], "cancel_state": cancelled["state"], "batch_ids": [b["id"] for b in batches],
              "batch_attempt_ids": [i["attempt_id"] for b in batches for i in b["items"]], "artifact_sha256": artifact_hashes,
              "checks": ["idempotency", "poll", "retry", "cancel", "batch", "compare", "csv", "artifacts"]}
    write_new(output / "evidence.json", json.dumps(result, indent=2).encode())
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="action", required=True)
    sub.add_parser("catalog")
    for action in ("submit", "batch"):
        p = sub.add_parser(action)
        p.add_argument("--profile", default="fake_baseline")
        p.add_argument("--dataset-id")
        p.add_argument("--case-id", action="append")
        p.add_argument("--key", default=None)
        p.add_argument("--allow-real", action="store_true")
    for action in ("poll", "cancel", "retry"):
        p = sub.add_parser(action)
        p.add_argument("id", type=lambda value: str(uuid.UUID(value)))
    p = sub.add_parser("compare")
    p.add_argument("--candidate", required=True, type=lambda value: str(uuid.UUID(value)))
    p.add_argument("--baseline", required=True, type=lambda value: str(uuid.UUID(value)))
    p = sub.add_parser("export")
    p.add_argument("--batch", required=True, type=lambda value: str(uuid.UUID(value)))
    p.add_argument("--output", required=True)
    p = sub.add_parser("artifact")
    p.add_argument("--attempt", required=True, type=lambda value: str(uuid.UUID(value)))
    p.add_argument("--name", required=True, choices=("agent.json", "agent.stderr.log", "diff.patch", "verifier.log"))
    p.add_argument("--output", required=True)
    p = sub.add_parser("flow")
    p.add_argument("--output-dir", default="build/demo-" + uuid.uuid4().hex[:8])
    args = parser.parse_args()
    client = Client()
    if args.action == "catalog":
        result = {"datasets": client.request("GET", "/api/v1/datasets"), "profiles": client.request("GET", "/api/v1/profiles")}
    elif args.action in {"submit", "batch"}:
        dataset, profile = client.catalog(args.profile, args.dataset_id, args.allow_real)
        body = {"dataset_version_id": dataset["id"], "profile_id": profile["id"]}
        if args.action == "submit":
            if args.case_id and len(args.case_id) != 1:
                raise APIError("submit takes exactly one --case-id")
            body["case_id"] = args.case_id[0] if args.case_id else dataset["cases"][0]["id"]
        elif args.case_id:
            body["case_ids"] = args.case_id
        result = client.request("POST", "/api/v1/" + ("tasks" if args.action == "submit" else "evaluation-batches"), body, args.key or uuid.uuid4().hex)
    elif args.action == "poll":
        result = client.poll("/api/v1/attempts/" + args.id)
    elif args.action == "cancel":
        result = client.request("POST", f"/api/v1/attempts/{args.id}/cancel")
    elif args.action == "retry":
        result = client.request("POST", f"/api/v1/tasks/{args.id}/retry", key=uuid.uuid4().hex)
    elif args.action == "compare":
        result = client.request("GET", f"/api/v1/evaluation-batches/{args.candidate}/compare?baseline_id={args.baseline}")
    elif args.action in {"export", "artifact"}:
        path = f"/api/v1/evaluation-batches/{args.batch}/results.csv" if args.action == "export" else f"/api/v1/attempts/{args.attempt}/artifacts/{args.name}"
        write_new(args.output, client.request("GET", path, raw=True))
        result = {"saved": str(Path(args.output))}
    else:
        result = run_flow(client, args.output_dir)
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    try:
        main()
    except (APIError, OSError, AssertionError) as error:
        raise SystemExit(str(error) if isinstance(error, APIError) else "client validation/output failed; no credentials were logged")

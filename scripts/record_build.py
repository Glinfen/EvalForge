"""Record resolved image identities after builds on the authorized Docker host."""
import hashlib
import json
import subprocess
from pathlib import Path

root = Path(__file__).resolve().parents[1]
if not str(root).startswith("/data/agent-control-plane/"):
    raise SystemExit("run only in the dedicated server verification directory")
images = {}
for name in ("golang:1.26.6-bookworm", "python:3.12.12-slim-bookworm", "postgres:18.0-bookworm",
             "docker:29.1.3-cli", "acp-api:task0103", "acp-worker:task0103", "acp-runner:task0103"):
    info = json.loads(subprocess.check_output(["docker", "image", "inspect", name]))[0]
    images[name] = {"id": info["Id"], "repo_digests": info["RepoDigests"], "os": info["Os"], "architecture": info["Architecture"]}
source = json.loads((root / "build/runner-source.lock.json").read_text())
lock = {"schema_version": 1, "verified_on": "2026-11-04", "platform": "linux/amd64", "images": images,
        "patchloop_source_sha256": source["source_sha256"], "manifest_sha256": source["manifest_sha256"],
        "file_sha256": {name: hashlib.sha256((root / name).read_bytes()).hexdigest()
                        for name in ("go.mod", "go.sum", "runner/pyproject.toml", "runner/uv.lock")}}
(root / "docker/build.lock.json").write_text(json.dumps(lock, indent=2)+"\n")
print("recorded fixed base and built image identities in docker/build.lock.json")
